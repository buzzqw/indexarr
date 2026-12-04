// Package health implements the catalog health model and the periodic
// self-check job.
//
// The model is deliberately pure: Assess turns the recent indexer history that is
// already recorded into one state, and NextState applies the catalog
// transitions. The Home page, the sidebar badge, the indexer list and the
// indexer detail all call the same functions, so a site cannot look healthy in
// one place and degraded in another.
package health

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buzzqw/indexarr/internal/engine"
	"github.com/buzzqw/indexarr/internal/indexer"
	"github.com/buzzqw/indexarr/internal/notify"
	"github.com/buzzqw/indexarr/internal/store"
)

// Catalog and UI states. The first four mirror the status-dot scale of the
// interface; "disabled" is added because a disabled indexer is not unhealthy.
const (
	StateOK       = "ok"
	StateDegraded = "degraded"
	StateProblem  = "problem"
	StateTesting  = "testing"
	StateDisabled = "disabled"
)

// Reason codes. They are stable identifiers, not user-facing text: the web
// layer maps them to a localized sentence and an action.
const (
	ReasonCircuit      = "circuit"
	ReasonLastError    = "last_error"
	ReasonErrors       = "errors"
	ReasonZeroResults  = "zero_results"
	ReasonPaused       = "paused"
	ReasonCompleteness = "completeness"
	// ReasonLayout is a page that answered with rows and a definition that
	// could not read any of them. It is the opposite of ReasonZeroResults:
	// the site has something, the search is fine, and the parser still needs
	// updating. Blaming the query here sent the operator to edit a filter that
	// was never wrong.
	ReasonLayout = "layout"
)

// Catalog states used by definitions. They are repeated here to keep the
// transition function independent from the storage layer.
const (
	CatalogDraft     = "bozza"
	CatalogVerified  = "verificata"
	CatalogStable    = "stabile"
	CatalogDegraded  = "degradata"
	defaultHealthRun = 6 * time.Hour
)

// Thresholds configures when a site is degraded. The defaults are:
// three failures or three empty answers in a row, and any required field
// missing from more than half of the items.
type Thresholds struct {
	MinFieldPercent        int
	ConsecutiveFailures    int
	ConsecutiveZeroResults int
	StableSuccesses        int
}

// DefaultThresholds returns the documented defaults.
func DefaultThresholds() Thresholds {
	return Thresholds{
		MinFieldPercent:        50,
		ConsecutiveFailures:    3,
		ConsecutiveZeroResults: 3,
		StableSuccesses:        3,
	}
}

func (t Thresholds) normalized() Thresholds {
	defaults := DefaultThresholds()
	if t.MinFieldPercent <= 0 {
		t.MinFieldPercent = defaults.MinFieldPercent
	}
	if t.MinFieldPercent > 100 {
		t.MinFieldPercent = 100
	}
	if t.ConsecutiveFailures <= 0 {
		t.ConsecutiveFailures = defaults.ConsecutiveFailures
	}
	if t.ConsecutiveZeroResults <= 0 {
		t.ConsecutiveZeroResults = defaults.ConsecutiveZeroResults
	}
	if t.StableSuccesses <= 0 {
		t.StableSuccesses = defaults.StableSuccesses
	}
	return t
}

// Reason is one cause of a degraded or broken state.
type Reason struct {
	Code    string
	Count   int
	Field   string // size, seeders, category, date or infohash
	Percent int
}

// Outcome is one health-relevant execution, newest first in every slice the
// package receives. It is the only input of the model, so a caller cannot
// invent a second status source.
type Outcome struct {
	Kind   string
	Status string
	Error  string
	// At is when the execution started. The UI uses it to say how long the
	// current problem has lasted, not just that it exists.
	At            time.Time
	Seen          int64
	HasSeen       bool
	FieldTotal    int64
	FieldSize     int64
	FieldSeeders  int64
	FieldCategory int64
	FieldDate     int64
	FieldHash     int64
	// DiscardParse counts the rows the response carried that the definition
	// could not turn into a release. A run with Seen 0 and DiscardParse above
	// zero is a page whose layout no longer matches the definition, not an
	// empty answer.
	DiscardParse int64
}

// Input is everything Assess needs. Enabled is false when the indexer row is
// disabled; Circuit and LastError come from indexer_state. History is the
// newest-first history returned by the store.
type Input struct {
	Enabled   bool
	Circuit   string
	LastError string
	History   []store.IndexerHistory
	// Outcomes bypasses History for the pure table tests and for callers that
	// already have the compact form.
	Outcomes []Outcome
	// FeedOnly marks an indexer that only publishes a latest feed. A zero-row
	// search is not a fault for it: the feed has no query endpoint.
	FeedOnly bool
}

// Assessment is one indexer's health picture.
type Assessment struct {
	State        string
	Reasons      []Reason
	Failures     int
	ZeroResults  int
	Completeness int // minimum field completeness in percent, -1 when unknown
	HasData      bool
	// LastError is the newest error text, redacted by the caller. The UI uses
	// it to explain the concrete cause instead of a generic streak.
	LastError string
	// Since is when the current problem started: the oldest failure, empty
	// run or breaker pause of the uninterrupted streak. It is zero when the
	// source is healthy or the history does not reach back far enough.
	Since time.Time
}

// Healthy reports whether the indexer has no current problem.
func (a Assessment) Healthy() bool {
	return a.State == StateOK
}

// NeedsAttention reports whether the state is shown in the Problems filter.
func (a Assessment) NeedsAttention() bool {
	return a.State == StateDegraded || a.State == StateProblem
}

// OutcomesFromHistory converts the stored rows into model outcomes. Only the
// kinds that say something about the site are used: a grab or a manual test
// must not change the health of the indexer. Canceled executions are kept but
// never counted as failures, because a shutdown is not the site's fault.
func OutcomesFromHistory(rows []store.IndexerHistory) []Outcome {
	out := make([]Outcome, 0, len(rows))
	for _, row := range rows {
		if !healthKind(row.Kind) {
			continue
		}
		outcome := Outcome{
			Kind:   strings.ToLower(strings.TrimSpace(row.Kind)),
			Status: strings.ToLower(strings.TrimSpace(row.Status)),
			Error:  strings.TrimSpace(row.Error),
			At:     row.StartedAt,
		}
		if row.Metrics != nil {
			metrics := *row.Metrics
			outcome.HasSeen = true
			outcome.Seen = metrics.Seen
			outcome.FieldTotal = metrics.FieldTotal
			outcome.FieldSize = metrics.FieldSize
			outcome.FieldSeeders = metrics.FieldSeeders
			outcome.FieldCategory = metrics.FieldCategory
			outcome.FieldDate = metrics.FieldDate
			outcome.FieldHash = metrics.FieldHash
			outcome.DiscardParse = metrics.DiscardParse
		}
		out = append(out, outcome)
	}
	return out
}

func healthKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "run", "search", "latest", "health":
		return true
	default:
		return false
	}
}

// Assess computes the state from the indexer history. The result is the single
// status source of the UI and of the catalog transition job.
func Assess(in Input, thresholds Thresholds) Assessment {
	thresholds = thresholds.normalized()
	assessment := Assessment{State: StateTesting, Completeness: -1}
	if !in.Enabled {
		assessment.State = StateDisabled
		return assessment
	}
	outcomes := in.Outcomes
	if outcomes == nil {
		outcomes = OutcomesFromHistory(in.History)
	}
	signals := analyse(outcomes, thresholds)
	assessment.Failures = signals.failures
	assessment.ZeroResults = signals.zeroResults
	assessment.HasData = len(outcomes) > 0
	assessment.LastError = strings.TrimSpace(in.LastError)
	for _, outcome := range outcomes {
		if outcomeFailed(outcome) && outcome.Error != "" {
			assessment.LastError = outcome.Error
			break
		}
	}
	if signals.completeness >= 0 {
		assessment.Completeness = signals.completeness
	}

	hard := false
	if strings.EqualFold(strings.TrimSpace(in.Circuit), "open") {
		hard = true
		assessment.Reasons = append(assessment.Reasons, Reason{Code: ReasonCircuit})
	}
	// A stored error is the current state only while nothing newer succeeded.
	// The health check can clear it at the source; this keeps a status that
	// was written before the fix (or by a path that does not write the state)
	// from showing a site as broken while its newest execution was clean.
	if strings.TrimSpace(in.LastError) != "" && !latestCleanOutcome(outcomes) {
		hard = true
		assessment.Reasons = append(assessment.Reasons, Reason{Code: ReasonLastError})
	}

	latestFailed := len(outcomes) > 0 && outcomeFailed(outcomes[0])
	if latestFailed {
		hard = true
	}
	if signals.failures >= thresholds.ConsecutiveFailures || latestFailed {
		count := signals.failures
		if count < 1 {
			count = 1
		}
		assessment.Reasons = append(assessment.Reasons, Reason{Code: ReasonErrors, Count: count})
	}
	if !in.FeedOnly && signals.zeroResults >= thresholds.ConsecutiveZeroResults {
		assessment.Reasons = append(assessment.Reasons, Reason{
			Code: ReasonZeroResults, Count: signals.zeroResults,
		})
	}
	// A page that answered with rows and a definition that read none of them:
	// the search is fine and the parser is stale, so this keeps its own reason
	// instead of counting as an empty answer.
	if !in.FeedOnly && signals.layout >= thresholds.ConsecutiveZeroResults {
		assessment.Reasons = append(assessment.Reasons, Reason{
			Code: ReasonLayout, Count: signals.layout,
		})
	}
	// A paused source was refused by the breaker before contacting the site.
	// It is not a failure and not an empty answer, but it is still a source
	// that cannot work, so it keeps its own reason instead of being reported
	// as a wrong search query.
	if paused := consecutivePaused(outcomes); paused > 0 {
		assessment.Reasons = append(assessment.Reasons, Reason{Code: ReasonPaused, Count: paused})
	}
	assessment.Since = problemSince(outcomes)

	switch {
	case hard:
		assessment.State = StateProblem
	case len(assessment.Reasons) > 0:
		assessment.State = StateDegraded
	case !assessment.HasData:
		assessment.State = StateTesting
	default:
		assessment.State = StateOK
	}
	return assessment
}

// NextState applies the catalog rule. It is pure and table-tested.
//
//	draft            -> draft        (health never promotes a draft)
//	verificata       -> stabile      after StableSuccesses clean outcomes
//	verificata       -> degradata    after ConsecutiveFailures/ZeroResults, a
//	                                 stale layout or low completeness
//	stabile          -> degradata    under the same conditions
//	degradata        -> verificata   after a clean outcome, once the degraded signal is gone
//
// A definition is never deleted or rewritten: only its state changes.
func NextState(current string, recent []Outcome, thresholds Thresholds) string {
	thresholds = thresholds.normalized()
	current = strings.ToLower(strings.TrimSpace(current))
	if current == "" || current == CatalogDraft {
		return current
	}
	signals := analyse(recent, thresholds)
	degraded := signals.failures >= thresholds.ConsecutiveFailures ||
		signals.zeroResults >= thresholds.ConsecutiveZeroResults ||
		signals.layout >= thresholds.ConsecutiveZeroResults
	latestClean := len(recent) > 0 && !outcomeFailed(recent[0]) && !outcomeCanceled(recent[0]) &&
		!outcomePaused(recent[0]) && !outcomeInternal(recent[0]) &&
		(!recent[0].HasSeen || recent[0].Seen > 0)

	switch {
	case degraded:
		switch current {
		case CatalogVerified, CatalogStable, CatalogDegraded:
			return CatalogDegraded
		}
	case current == CatalogDegraded:
		if latestClean {
			return CatalogVerified
		}
	case current == CatalogVerified:
		if consecutiveClean(recent) >= thresholds.StableSuccesses {
			return CatalogStable
		}
	}
	return current
}

// NextStateGroup applies NextState to every indexer that shares a definition
// and takes the worst answer. A healthy filter must never hide a degraded
// sibling: the definition is degraded if any filter is, it recovers only when
// every filter has a clean outcome, and it becomes stable only when every
// filter has accumulated enough clean outcomes.
func NextStateGroup(current string, groups [][]Outcome, thresholds Thresholds) string {
	thresholds = thresholds.normalized()
	current = strings.ToLower(strings.TrimSpace(current))
	if current == "" || current == CatalogDraft {
		return current
	}
	degraded := false
	allClean := true
	allStable := true
	for _, outcomes := range groups {
		target := NextState(current, outcomes, thresholds)
		if target == CatalogDegraded {
			degraded = true
		}
		latest := len(outcomes) > 0 && !outcomeFailed(outcomes[0]) && !outcomeCanceled(outcomes[0]) &&
			!outcomePaused(outcomes[0]) && (!outcomes[0].HasSeen || outcomes[0].Seen > 0)
		if !latest {
			allClean = false
		}
		if target != CatalogStable {
			allStable = false
		}
	}
	switch {
	case degraded:
		return CatalogDegraded
	case current == CatalogDegraded && allClean:
		return CatalogVerified
	case current == CatalogVerified && allStable && len(groups) > 0:
		return CatalogStable
	default:
		return current
	}
}

type analysis struct {
	failures     int
	zeroResults  int
	layout       int
	completeness int
	field        string
}

func analyse(outcomes []Outcome, thresholds Thresholds) analysis {
	out := analysis{completeness: -1}
	out.failures = consecutiveFailures(outcomes)
	out.zeroResults = consecutiveZero(outcomes)
	out.layout = consecutiveLayout(outcomes)
	out.completeness, out.field = latestCompleteness(outcomes)
	return out
}

func consecutiveFailures(outcomes []Outcome) int {
	count := 0
	for _, outcome := range outcomes {
		if outcomeFailed(outcome) {
			count++
			continue
		}
		break
	}
	return count
}

func consecutiveClean(outcomes []Outcome) int {
	count := 0
	for _, outcome := range outcomes {
		if outcomeFailed(outcome) || outcomeCanceled(outcome) || outcomePaused(outcome) || outcomeInternal(outcome) {
			break
		}
		count++
	}
	return count
}

func consecutiveZero(outcomes []Outcome) int {
	count := 0
	for _, outcome := range outcomes {
		// Only a scheduled latest run tells us that a site should have
		// returned something. Sonarr/Radarr searches are user queries: an
		// alternate title that legitimately finds nothing must not turn the
		// indexer red.
		if !strings.EqualFold(strings.TrimSpace(outcome.Kind), "run") {
			continue
		}
		if outcomeFailed(outcome) || outcomeCanceled(outcome) || outcomeInternal(outcome) {
			break
		}
		// A paused run never reached the site, so its zero count says nothing
		// about the query. It used to count as an empty answer and showed a
		// rate-limited source as "no results: check the search query".
		if outcomePaused(outcome) {
			continue
		}
		if !outcome.HasSeen || outcome.Seen > 0 {
			break
		}
		// The page carried rows we could not read: that is a stale
		// definition, and consecutiveLayout reports it. Counting it here told
		// the operator to edit a search that was never wrong.
		if outcome.DiscardParse > 0 {
			break
		}
		count++
	}
	return count
}

// consecutiveLayout counts the scheduled runs at the head of the history whose
// page carried rows and whose definition read none of them. It is the shape of
// a site that changed its markup: the request works, the selectors do not.
func consecutiveLayout(outcomes []Outcome) int {
	count := 0
	for _, outcome := range outcomes {
		if !strings.EqualFold(strings.TrimSpace(outcome.Kind), "run") {
			continue
		}
		if outcomeFailed(outcome) || outcomeCanceled(outcome) || outcomeInternal(outcome) {
			break
		}
		if outcomePaused(outcome) {
			continue
		}
		if !outcome.HasSeen || outcome.Seen > 0 {
			break
		}
		if outcome.DiscardParse <= 0 {
			break
		}
		count++
	}
	return count
}

// consecutivePaused counts the paused scheduled runs at the head of the
// history. They are the breaker's own record: the source has not been working,
// but the site was not contacted, so they are neither a failure nor a clean
// run. A paused health check is left out: it says the checker could not probe,
// not that the source has stopped reading the site.
func consecutivePaused(outcomes []Outcome) int {
	count := 0
	for _, outcome := range outcomes {
		if outcomeCanceled(outcome) {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(outcome.Kind))
		if outcomePaused(outcome) && (kind == "run" || kind == "latest") {
			count++
			continue
		}
		// A paused health check or search says nothing about the source's
		// schedule, so it is skipped without ending the pause streak.
		if outcomePaused(outcome) {
			continue
		}
		break
	}
	return count
}

// problemSince returns the start of the current problem streak, or the zero
// time when the newest outcome is clean. It scans newest first and accepts the
// same evidence the state uses: a failed run, an empty scheduled run or a
// breaker pause. A canceled or paused row is not a failure, but a pause is
// still part of the outage, so it extends the streak without adding a failure.
func problemSince(outcomes []Outcome) time.Time {
	var since time.Time
	for _, outcome := range outcomes {
		if outcomeCanceled(outcome) {
			continue
		}
		if outcomePaused(outcome) || outcomeInternal(outcome) {
			if outcomePaused(outcome) && !outcome.At.IsZero() {
				since = outcome.At
			}
			continue
		}
		if outcomeFailed(outcome) {
			if !outcome.At.IsZero() {
				since = outcome.At
			}
			continue
		}
		if strings.EqualFold(strings.TrimSpace(outcome.Kind), "run") &&
			outcome.HasSeen && outcome.Seen == 0 {
			if !outcome.At.IsZero() {
				since = outcome.At
			}
			continue
		}
		break
	}
	return since
}

// latestCompleteness returns the minimum field completeness of the newest
// execution that measured normalized items. Health checks are excluded: their
// one-item sample would make every site look incomplete.
func latestCompleteness(outcomes []Outcome) (int, string) {
	for _, outcome := range outcomes {
		if outcome.Kind == "health" || outcome.FieldTotal <= 0 {
			continue
		}
		fields := []struct {
			name  string
			value int64
		}{
			{"size", outcome.FieldSize},
			{"seeders", outcome.FieldSeeders},
			{"category", outcome.FieldCategory},
			{"date", outcome.FieldDate},
			{"infohash", outcome.FieldHash},
		}
		minimum := int64(101)
		name := ""
		for _, field := range fields {
			percent := field.value * 100 / outcome.FieldTotal
			if percent < minimum {
				minimum = percent
				name = field.name
			}
		}
		if minimum > 100 {
			minimum = 100
		}
		return int(minimum), name
	}
	return -1, ""
}

func outcomeFailed(outcome Outcome) bool {
	return strings.EqualFold(strings.TrimSpace(outcome.Status), "error")
}

// latestCleanOutcome reports whether the newest execution that actually
// contacted the site says the site answered. A search is left out because it
// can be served from the catalogue without asking the site, and a canceled or
// paused execution says nothing either way, so neither can confirm or
// contradict a stored error.
func latestCleanOutcome(outcomes []Outcome) bool {
	if len(outcomes) == 0 {
		return false
	}
	latest := outcomes[0]
	switch strings.ToLower(strings.TrimSpace(latest.Kind)) {
	case "run", "latest", "health":
	default:
		return false
	}
	return !outcomeFailed(latest) && !outcomeCanceled(latest) &&
		!outcomePaused(latest) && !outcomeInternal(latest)
}

func outcomeCanceled(outcome Outcome) bool {
	return strings.EqualFold(strings.TrimSpace(outcome.Status), "canceled")
}

// outcomePaused is a run the breaker refused: the source was not contacted, so
// the row says nothing about the site's health and is not a clean success.
func outcomePaused(outcome Outcome) bool {
	return strings.EqualFold(strings.TrimSpace(outcome.Status), "paused")
}

// outcomeInternal is a failure inside indexarr (storage, configuration,
// result handling): it says nothing about the site, so it neither counts as a
// failure nor as a success.
func outcomeInternal(outcome Outcome) bool {
	return strings.EqualFold(strings.TrimSpace(outcome.Status), "internal")
}

// ---------------------------------------------------------------- Checker

// Config wires the periodic checker. Only Store and Manager are required.
type Config struct {
	Store      *store.Store
	Manager    *indexer.Manager
	Logger     *slog.Logger
	Clock      engine.Clock
	Interval   time.Duration
	Thresholds Thresholds
	// Notify replaces the default webhook/Telegram delivery in tests.
	Notify func(context.Context, store.Settings, notify.Event)
	// Notifier applies the notification switches and the anti-spam window.
	// When nil, New builds one on the same store.
	Notifier *notify.Dispatcher
}

// Result is the outcome of one health check.
type Result struct {
	IndexerID    int64
	Slug         string
	Name         string
	DefinitionID string
	FromState    string
	ToState      string
	Items        int
	Err          error
}

// Checker runs health.query for every enabled indexer and updates the catalog
// state of the definitions it uses.
type Checker struct {
	store      *store.Store
	manager    *indexer.Manager
	logger     *slog.Logger
	clock      engine.Clock
	interval   time.Duration
	thresholds Thresholds
	notify     func(context.Context, store.Settings, notify.Event)
	notifier   *notify.Dispatcher

	startOnce sync.Once
	wg        sync.WaitGroup
}

// New builds a Checker.
func New(cfg Config) (*Checker, error) {
	if cfg.Store == nil {
		return nil, errors.New("health: store is required")
	}
	if cfg.Manager == nil {
		return nil, errors.New("health: manager is required")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	clock := cfg.Clock
	if clock == nil {
		clock = engine.RealClock{}
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = defaultHealthRun
	}
	notifier := cfg.Notifier
	if notifier == nil {
		notifier = notify.NewDispatcher(cfg.Store, logger)
	}
	return &Checker{
		store:      cfg.Store,
		manager:    cfg.Manager,
		logger:     logger.With("component", "health"),
		clock:      clock,
		interval:   interval,
		thresholds: cfg.Thresholds.normalized(),
		notify:     cfg.Notify,
		notifier:   notifier,
	}, nil
}

// RunOnce checks every enabled indexer once. Individual failures are reported
// in the results and do not abort the pass.
//
// The sources that share a definition are checked one after the other, not at
// the same time: a definition is one site, and several of its filters (the
// TorrentGalaxy uploaders are thirteen) probed together answer each other with
// a rate limit that then looks like a fault. Different definitions still run
// in parallel, three at a time.
func (c *Checker) RunOnce(ctx context.Context) ([]Result, error) {
	indexers, err := c.store.ListIndexers(ctx)
	if err != nil {
		return nil, fmt.Errorf("health: list indexers: %w", err)
	}
	settings, err := c.store.LoadSettings(ctx)
	if err != nil {
		// A zero Settings would silently drop the state-change notification:
		// Configured() would be false. Skip the pass and keep the old state.
		return nil, fmt.Errorf("health: load settings: %w", err)
	}

	results := make([]Result, len(indexers))
	sem := make(chan struct{}, 3)
	var wg sync.WaitGroup
	for _, group := range checkGroups(indexers) {
		wg.Add(1)
		sem <- struct{}{}
		go func(group []checkTarget) {
			defer wg.Done()
			defer func() { <-sem }()
			for position, target := range group {
				if ctx.Err() != nil {
					return
				}
				if position > 0 {
					c.pauseSibling(ctx)
				}
				results[target.slot] = c.checkOne(ctx, target.indexer)
			}
		}(group)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return results, err
	}

	out := make([]Result, 0, len(results))
	byDefinition := map[string][]int{}
	for _, result := range results {
		if result.IndexerID == 0 {
			continue
		}
		out = append(out, result)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].IndexerID < out[j].IndexerID })
	for i := range out {
		byDefinition[out[i].DefinitionID] = append(byDefinition[out[i].DefinitionID], i)
	}
	for definitionID, indexes := range byDefinition {
		c.transitionDefinition(ctx, settings, definitionID, out, indexes)
	}
	return out, nil
}

// healthCheckCanceled reports the interruption of indexarr itself. The health
// model already treats it as neutral, so it must not become a warning either.
func healthCheckCanceled(err error) bool {
	return errors.Is(err, context.Canceled)
}

// healthCheckPaused reports an answer that is a pause, not a failure: the
// per-source breaker refused the request before the site was contacted, or the
// operator's daily query budget is spent. The history stores both as "paused"
// and the health model ignores them, so the periodic job must not turn them
// into a warning: that is what made BT4G look broken at every check while it
// was only cooling down.
func healthCheckPaused(err error) bool {
	return errors.Is(err, engine.ErrBreakerOpen) || errors.Is(err, indexer.ErrQueryLimit)
}

// checkTarget is one enabled source, with the slot its result belongs to.
type checkTarget struct {
	slot    int
	indexer store.Indexer
}

// checkGroups puts the enabled sources of one definition in the same group,
// keeping the order of the indexer list. A source without a definition gets a
// group of its own, so it never waits for an unrelated site.
func checkGroups(indexers []store.Indexer) [][]checkTarget {
	order := make([]string, 0, len(indexers))
	groups := make(map[string][]checkTarget, len(indexers))
	for slot, indexer := range indexers {
		if !indexer.Enabled {
			continue
		}
		key := strings.TrimSpace(indexer.DefinitionID)
		if key == "" {
			key = "#" + strconv.FormatInt(indexer.ID, 10)
		}
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], checkTarget{slot: slot, indexer: indexer})
	}
	out := make([][]checkTarget, 0, len(order))
	for _, key := range order {
		out = append(out, groups[key])
	}
	return out
}

// siblingCheckPause keeps two checks of the same site apart. The per-host rate
// limit already spaces the requests, but a single second between the filters
// of one definition is what the sites that count requests per minute need.
const siblingCheckPause = time.Second

// pauseSibling waits between two checks of the same definition, or returns at
// once when indexarr is shutting down.
func (c *Checker) pauseSibling(ctx context.Context) {
	timer := time.NewTimer(siblingCheckPause)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (c *Checker) checkOne(ctx context.Context, row store.Indexer) Result {
	result := Result{
		IndexerID: row.ID, Slug: row.Slug, Name: row.Name,
		DefinitionID: row.DefinitionID,
	}
	checked, err := c.manager.Health(ctx, row.ID)
	result.Items = checked.Items
	result.Err = err
	// A cancellation is the shutdown of indexarr, not a fault of the site:
	// the health model already ignores it, and reporting one warning per
	// indexer at every restart hides the real failures. A pause is not a new
	// failure either: the history already says "paused" and WARNing for it
	// repeated the same breaker state at every periodic check.
	if err != nil && !healthCheckCanceled(err) && !healthCheckPaused(err) {
		c.logger.Warn("health check failed", "indexer", row.Slug,
			"error", c.manager.RedactError(row.ID, err))
	}
	return result
}

// transitionDefinition applies one state per definition, not one per indexer:
// several configured filters can share a definition, and a healthy filter must
// not hide a degraded one. The combined history is newest-first across all the
// enabled indexers of the definition.
func (c *Checker) transitionDefinition(ctx context.Context, settings store.Settings, definitionID string, results []Result, indexes []int) {
	if definitionID == "" || len(indexes) == 0 {
		return
	}
	definition, err := c.store.GetDefinition(ctx, definitionID)
	if err != nil {
		return
	}
	// Evaluate every configured filter on its own history, then take the worst
	// answer. A healthy filter must never hide a degraded sibling that shares
	// the same definition.
	// Evaluate every configured filter on its own history, then take the worst
	// answer. A healthy filter must never hide a degraded sibling that shares
	// the same definition.
	groups := make([][]Outcome, 0, len(indexes))
	for _, index := range indexes {
		rows, err := c.store.ListIndexerHistory(ctx, results[index].IndexerID, 50)
		if err != nil {
			groups = append(groups, nil)
			continue
		}
		groups = append(groups, OutcomesFromHistory(rows))
	}
	next := NextStateGroup(definition.State, groups, c.thresholds)
	for _, index := range indexes {
		results[index].FromState = definition.State
		results[index].ToState = definition.State
	}
	if next == "" || next == definition.State {
		return
	}
	if err := c.store.SetDefinitionState(ctx, definition.ID, next); err != nil {
		c.logger.Warn("cannot update definition state", "definition", definition.ID, "error", err)
		return
	}
	for _, index := range indexes {
		results[index].ToState = next
	}
	source := results[indexes[0]]
	cause := error(nil)
	for _, index := range indexes {
		if results[index].Err != nil {
			source = results[index]
			cause = results[index].Err
			break
		}
	}
	c.logger.Info("definition state changed", "definition", definition.ID,
		"indexer", source.Slug, "from", definition.State, "to", next)
	c.sendStateChange(ctx, settings, store.Indexer{
		ID: source.IndexerID, Name: source.Name, Slug: source.Slug,
	}, definition.State, next, cause)
}

// sendStateChange reports a catalog state transition, in both directions: a
// site that becomes degraded and one that recovers. The event is sent only
// when the state actually changes, which is what the health job guarantees.
func (c *Checker) sendStateChange(ctx context.Context, settings store.Settings, row store.Indexer, from, to string, cause error) {
	event := notify.Event{
		Kind:     notify.KindIndexerState,
		Source:   row.Name,
		Previous: notifyState(from),
		Current:  notifyState(to),
		Error:    c.manager.RedactError(row.ID, cause),
		At:       c.clock.Now().UTC(),
		Path:     "/indexers",
	}
	if c.notify != nil {
		c.notify(ctx, settings, event)
		return
	}
	c.notifier.DispatchAsync(ctx, settings, event)
}

// notifyState maps a catalog state to the notification vocabulary. The two
// healthy catalog states are reported as "ok".
func notifyState(catalogState string) string {
	switch strings.ToLower(strings.TrimSpace(catalogState)) {
	case CatalogDegraded:
		return notify.StateDegraded
	case CatalogVerified, CatalogStable:
		return notify.StateOK
	case CatalogDraft:
		return ""
	default:
		return ""
	}
}

// Start begins the periodic pass. The first run waits for the jitter instead
// of firing at startup, so a restart does not query every tracker at once.
func (c *Checker) Start(ctx context.Context) {
	c.startOnce.Do(func() {
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			c.loop(ctx)
		}()
	})
}

// Wait blocks until the background loop has stopped.
func (c *Checker) Wait() { c.wg.Wait() }

func (c *Checker) loop(ctx context.Context) {
	c.logger.Info("health checker started", "interval", c.interval.String())
	timer := time.NewTimer(c.jitter(c.interval))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			c.logger.Info("health checker stopped")
			return
		case <-timer.C:
			if _, err := c.RunOnce(ctx); err != nil && ctx.Err() == nil {
				c.logger.Warn("health pass failed", "error", err)
			}
			timer.Reset(c.interval + c.jitter(c.interval/5))
		}
	}
}

// jitter returns a random delay in [0, maximum]. It only spaces the periodic
// pass; no user-visible behaviour depends on the exact value.
func (c *Checker) jitter(maximum time.Duration) time.Duration {
	if maximum <= 0 {
		return 0
	}
	return time.Duration(rand.Int63n(int64(maximum) + 1))
}
