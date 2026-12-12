package indexer

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buzzqw/indexarr/internal/engine"
	"github.com/buzzqw/indexarr/internal/feed"
	"github.com/buzzqw/indexarr/internal/store"
	"github.com/buzzqw/indexarr/internal/textutil"
)

var liveSeasonEpisode = regexp.MustCompile(`(?i)s\d{1,2}[ ._-]?e\d{1,3}`)

const (
	// liveGlobalConcurrency bounds the fan-out of every Torznab request. Sixteen
	// matches the number of real search endpoints left after uploader lists are
	// excluded, so each can have one request in flight; the per-host limiter of
	// the shared transport still serialises two calls to the same host. With the
	// uploaders removed the measured timeout average on the 16-query bench fell
	// from 26.3 to 1.25 per search, so 16 is sufficient and is not raised.
	liveGlobalConcurrency = 16

	// liveBackgroundTimeout is the safety limit for an indexer that missed the
	// request deadline. It keeps working in the background so its result is
	// already cached on the next request, but it cannot run forever.
	liveBackgroundTimeout = 3 * time.Minute

	// livePartialTTL is deliberately short: it absorbs immediate repeats but
	// lets the next request after that read the rows stored by the workers.
	livePartialTTL = 30 * time.Second

	// liveQueueLimit bounds workers waiting for the global semaphore. A larger
	// burst is shed instead of growing an unbounded goroutine queue.
	liveQueueLimit = 32
)

// LiveQuery is one app-facing Torznab search. It is independent of the store
// filter because it also carries the year and the IDs the live fan-out needs.
type LiveQuery struct {
	Mode    string
	Query   string
	Season  int
	Episode int
	Year    int
	IMDbID  string
	TMDbID  string
	TVDbID  string
	// Artist, Album, Author and Title are the music and book parameters the
	// engine already accepts. They let a manual search reach a site that
	// indexes by author or album instead of a free-text query.
	Artist     string
	Album      string
	Author     string
	Title      string
	Categories []int
	Limit      int
	// IndexerIDs restricts the fan-out to the indexers selected by the
	// request (an aggregate filter or the single-indexer endpoint). Empty
	// means every enabled indexer.
	IndexerIDs []int64
	// App names the downstream application (sonarr, radarr, ...). Servarr
	// sends several title variants for the same episode; the manager uses
	// this to share one wait budget between them. Other clients send one
	// query and keep the full window.
	App string
	// FreeleechOnly overrides the source's saved "freeleech only" for this
	// request: nil keeps it, false ignores it, true asks for free releases.
	FreeleechOnly *bool
	// ForceLive is set by the manual search page: a forum that normally
	// answers only from its topic history may reach the site on a miss.
	ForceLive bool
}

// LiveIndexerResult is what one indexer did during a live search. Mode is the
// effective mode: it differs from the requested one when the fan-out fell back
// to a text search, and Fallback says so explicitly.
type LiveIndexerResult struct {
	IndexerID int64
	Name      string
	Mode      string
	Fallback  bool
	Query     string
	Results   int
	Duration  time.Duration
	TimedOut  bool
	Skipped   bool
	Err       string
}

// LiveResult is the partial response of the fan-out. Indexers that were still
// running when the request deadline expired are reported with TimedOut true;
// they keep working in the background and cache their result.
type LiveResult struct {
	Stored   int
	Indexers []LiveIndexerResult
}

// SearchLive queries every enabled indexer that can answer the requested mode,
// stores what it returns and reports one outcome per indexer. The call returns
// when every indexer answered or when ctx expires; the remaining indexers are
// detached and continue in the background.
func (m *Manager) SearchLive(ctx context.Context, req LiveQuery) (result LiveResult, err error) {
	result = LiveResult{}
	if !liveQueryPresent(req) {
		return result, nil
	}
	indexers, err := m.store.ListIndexers(ctx)
	if err != nil {
		return result, err
	}
	rules, err := m.store.ListBlocklist(ctx)
	if err != nil {
		m.logger.Warn("live search: cannot load blocklist", "error", err)
	}
	matcher := store.NewBlocklistMatcher(rules)

	selected := make(map[int64]struct{}, len(req.IndexerIDs))
	for _, id := range req.IndexerIDs {
		if id > 0 {
			selected[id] = struct{}{}
		}
	}

	// A background context without the request deadline: an indexer that is
	// late keeps running, bounded by liveBackgroundTimeout.
	workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), liveBackgroundTimeout)
	var done chan struct{}
	defer func() {
		// The wait group closes done when every worker has finished. Only then
		// the timeout and its context are released.
		if done != nil {
			go func() {
				<-done
				cancel()
			}()
			return
		}
		cancel()
	}()

	var targets []store.Indexer
	for _, indexer := range indexers {
		if !indexer.Enabled || LiveExcluded(indexer) {
			continue
		}
		if len(selected) > 0 {
			if _, ok := selected[indexer.ID]; !ok {
				continue
			}
		}
		targets = append(targets, indexer)
	}
	if len(targets) == 0 {
		return result, nil
	}
	// A short-lived response cache absorbs Sonarr/Radarr repetitions and the
	// offset pages that follow the first one. It is keyed by the effective
	// query and the selected indexers, so a different request never reuses it.
	cacheTTL := 5 * time.Minute
	if settings, settingsErr := m.store.LoadSettings(ctx); settingsErr == nil {
		if settings.TorznabLiveCache <= 0 {
			cacheTTL = 0
		} else {
			cacheTTL = time.Duration(settings.TorznabLiveCache) * time.Second
		}
	}
	cacheKey := liveCacheKey(req, targets)
	if cacheTTL > 0 {
		if cached, ok := m.cachedLive(cacheKey); ok {
			return cached, nil
		}
	}

	// Identical live queries already in flight share one fan-out. This is
	// especially useful when Sonarr fires the same title from two requests.
	flight, leader := m.joinLiveFlight(cacheKey)
	if !leader {
		select {
		case <-flight.done:
			return flight.result, flight.err
		case <-ctx.Done():
			return LiveResult{}, ctx.Err()
		}
	}
	defer func() { m.finishLiveFlight(cacheKey, flight, result, err) }()

	// Sonarr sends several title variants for one episode. The first one pays
	// the full window and stores the late rows; the following ones share one
	// budget for the whole episode and answer as soon as the fast sites are
	// done. Their own slow searches keep running for the next request.
	earlyAllowed := false
	if reused, remaining := m.beginEpisodeVariant(req); reused {
		earlyAllowed = true
		var cancelBudget context.CancelFunc
		ctx, cancelBudget = withEpisodeBudget(ctx, remaining)
		defer cancelBudget()
	}

	results := make(chan LiveIndexerResult, len(targets))
	var wg sync.WaitGroup
	done = make(chan struct{})
	runKey := liveQueryKey(req)
	run := m.registerLiveRun(runKey, done)
	var startMu sync.Mutex
	startAt := make(map[int64]time.Time, len(targets))
	for _, target := range targets {
		wg.Add(1)
		go func(indexer store.Indexer) {
			defer wg.Done()
			onStart := func() {
				startMu.Lock()
				startAt[indexer.ID] = time.Now()
				startMu.Unlock()
			}
			outcome := m.liveOne(ctx, workCtx, indexer, req, matcher, onStart)
			m.observeLiveStat(outcome)
			// The response cache is updated as detached workers finish, so a
			// repeated request within the partial TTL sees the late rows
			// instead of the first partial answer.
			m.refreshLiveCache(cacheKey, outcome)
			results <- outcome
		}(target)
	}
	go func() {
		wg.Wait()
		m.unregisterLiveRun(runKey, run)
		close(done)
	}()

	pending := make(map[int64]store.Indexer, len(targets))
	for _, target := range targets {
		pending[target.ID] = target
	}
	finishPartial := func() LiveResult {
		// Drain whatever completed in the same instant, then report the rest
		// as timed out. Workers continue under workCtx and cache their result
		// for the next request.
		for {
			select {
			case outcome := <-results:
				delete(pending, outcome.IndexerID)
				result.Indexers = append(result.Indexers, outcome)
				result.Stored += outcome.Results
			default:
				goto drained
			}
		}
	drained:
		for id, indexer := range pending {
			result.Indexers = append(result.Indexers, LiveIndexerResult{
				IndexerID: id,
				Name:      indexer.Name,
				Mode:      requestedMode(req),
				TimedOut:  true,
			})
		}
		// A short partial cache absorbs immediate repeats. When it expires the
		// next request re-reads the DB, where the detached workers have stored
		// their rows; a long TTL would hide those rows for too long.
		m.cacheLive(cacheKey, livePartialTTL, result)
		return result
	}

	var earlyTimer *time.Timer
	var early <-chan time.Time
	answeredLive := 0
	// A slow site has no reason to send an outcome before its timeout, so the
	// overdue check needs a heartbeat of its own.
	check := time.NewTicker(100 * time.Millisecond)
	defer check.Stop()
	for len(pending) > 0 {
		// Once every site that is not known to be late has answered, and the
		// remaining ones have either a history of timeouts or have already
		// passed their own p90, grant a short grace instead of the full wait.
		// Their workers keep running and store what they find for the next
		// variant or request.
		if earlyAllowed && early == nil && answeredLive > 0 {
			startMu.Lock()
			stoppable := m.allPendingStoppable(pending, answeredLive, startAt)
			startMu.Unlock()
			if stoppable {
				earlyTimer = time.NewTimer(liveEarlyGrace)
				early = earlyTimer.C
			}
		}
		select {
		case outcome := <-results:
			delete(pending, outcome.IndexerID)
			result.Indexers = append(result.Indexers, outcome)
			result.Stored += outcome.Results
			if !outcome.Skipped {
				answeredLive++
			}
		case <-check.C:
			// Re-evaluate the early-finish condition.
		case <-early:
			if earlyTimer != nil {
				earlyTimer.Stop()
			}
			return finishPartial(), nil
		case <-ctx.Done():
			if earlyTimer != nil {
				earlyTimer.Stop()
			}
			return finishPartial(), nil
		}
	}
	if earlyTimer != nil {
		earlyTimer.Stop()
	}
	m.cacheLive(cacheKey, cacheTTL, result)
	return result, nil
}

// LiveExcluded reports sources whose remote request is a per-uploader or
// filtered listing, not a query search. Their latest list keeps populating the
// cache, and the general site search covers the same rows. Keeping them out of
// the fan-out leaves the sixteen global slots for real search endpoints.
func LiveExcluded(indexer store.Indexer) bool {
	switch strings.ToLower(strings.TrimSpace(indexer.DefinitionID)) {
	case "torrentgalaxy", "corsaro-user":
		return true
	case "extto":
		config, err := decodeConfig(indexer.ConfigJSON)
		if err != nil {
			return false
		}
		filter := settingString(config["filter"])
		return strings.Contains(filter, "u=") ||
			strings.Contains(filter, "tg=") ||
			settingString(config["filter-extra"]) != "" ||
			settingString(config["query"]) != ""
	default:
		return false
	}
}

// liveFirstPageOnly reports an uploader list. Those pages do not depend on
// the query: opening three pages only multiplies the wait without changing
// the answer. A normal search keeps its definition pagination.
func isUploaderList(indexer store.Indexer, config map[string]any) bool {
	if settingString(config["uploader"]) != "" {
		return true
	}
	if strings.Contains(settingString(config["filter"]), "u=") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(indexer.DefinitionID), "corsaro-user")
}

func liveFirstPageOnly(configJSON string) bool {
	config, err := decodeConfig(configJSON)
	if err != nil {
		return false
	}
	if settingString(config["uploader"]) != "" {
		return true
	}
	return strings.Contains(settingString(config["filter"]), "u=")
}

func (m *Manager) joinLiveFlight(key string) (*liveFlight, bool) {
	m.liveFlightMu.Lock()
	defer m.liveFlightMu.Unlock()
	if flight, ok := m.liveFlights[key]; ok {
		return flight, false
	}
	flight := &liveFlight{done: make(chan struct{})}
	m.liveFlights[key] = flight
	return flight, true
}

// registerLiveRun keeps the workers of a query reachable after the first page
// was answered. The offset pages of the same client search wait for them.
func (m *Manager) registerLiveRun(key string, done chan struct{}) *liveRun {
	run := &liveRun{done: done, started: time.Now()}
	m.liveRunsMu.Lock()
	m.liveRuns[key] = run
	m.liveRunsMu.Unlock()
	return run
}

func (m *Manager) unregisterLiveRun(key string, run *liveRun) {
	m.liveRunsMu.Lock()
	if m.liveRuns[key] == run {
		delete(m.liveRuns, key)
	}
	m.liveRunsMu.Unlock()
}

// WaitLive blocks until the live workers of the same query finish, or the
// overall budget of that client search expires. It returns immediately when no
// worker is running. The budget is measured from the first page, so a long
// tail cannot add a new wait to every offset page.
func (m *Manager) WaitLive(ctx context.Context, req LiveQuery, budget time.Duration) {
	key := liveQueryKey(req)
	m.liveRunsMu.Lock()
	run := m.liveRuns[key]
	m.liveRunsMu.Unlock()
	if run == nil {
		return
	}
	if budget <= 0 {
		budget = 5 * time.Second
	}
	remaining := budget - time.Since(run.started)
	if remaining <= 0 {
		return
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-run.done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

func (m *Manager) finishLiveFlight(key string, flight *liveFlight, result LiveResult, err error) {
	m.liveFlightMu.Lock()
	flight.result = result
	flight.err = err
	close(flight.done)
	delete(m.liveFlights, key)
	m.liveFlightMu.Unlock()
}

// liveCacheKey normalizes the fields that change a fan-out response.
func liveCacheKey(req LiveQuery, targets []store.Indexer) string {
	ids := make([]int64, 0, len(targets))
	for _, target := range targets {
		ids = append(ids, target.ID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return liveKeyFields(req, ids)
}

// liveQueryKey identifies a fan-out by the query alone. Offset pages of the
// same client search use it to find the workers started by the first page.
func liveQueryKey(req LiveQuery) string {
	ids := append([]int64(nil), req.IndexerIDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return liveKeyFields(req, ids)
}

// freeleechKeyPart encodes the tri-state freeleech override for cache and
// worker keys: unset, forced on and forced off are three different searches.
func freeleechKeyPart(freeleechOnly *bool) string {
	switch {
	case freeleechOnly == nil:
		return ""
	case *freeleechOnly:
		return "true"
	default:
		return "false"
	}
}

func liveKeyFields(req LiveQuery, ids []int64) string {
	categories := append([]int(nil), req.Categories...)
	sort.Ints(categories)
	return strings.Join([]string{
		strings.ToLower(strings.TrimSpace(req.Mode)),
		textutil.NormalizeTitle(req.Query),
		strconv.Itoa(req.Season),
		strconv.Itoa(req.Episode),
		strconv.Itoa(req.Year),
		strings.ToLower(strings.TrimSpace(req.IMDbID)),
		strings.ToLower(strings.TrimSpace(req.TMDbID)),
		strings.ToLower(strings.TrimSpace(req.TVDbID)),
		textutil.NormalizeTitle(req.Artist),
		textutil.NormalizeTitle(req.Album),
		textutil.NormalizeTitle(req.Author),
		textutil.NormalizeTitle(req.Title),
		fmt.Sprint(ids),
		fmt.Sprint(categories),
		strconv.Itoa(req.Limit),
		freeleechKeyPart(req.FreeleechOnly),
		strconv.FormatBool(req.ForceLive),
	}, "|")
}

func (m *Manager) cachedLive(key string) (LiveResult, bool) {
	m.liveCacheMu.Lock()
	defer m.liveCacheMu.Unlock()
	entry, ok := m.liveCache[key]
	if !ok {
		return LiveResult{}, false
	}
	if time.Now().After(entry.expires) {
		delete(m.liveCache, key)
		return LiveResult{}, false
	}
	out := entry.result
	out.Indexers = append([]LiveIndexerResult(nil), entry.result.Indexers...)
	return out, true
}

func (m *Manager) cacheLive(key string, ttl time.Duration, result LiveResult) {
	if ttl <= 0 || key == "" {
		return
	}
	m.liveCacheMu.Lock()
	defer m.liveCacheMu.Unlock()
	now := time.Now()
	for storedKey, entry := range m.liveCache {
		if now.After(entry.expires) {
			delete(m.liveCache, storedKey)
		}
	}
	if len(m.liveCache) >= liveCacheMaxEntries {
		var oldestKey string
		var oldest time.Time
		for storedKey, entry := range m.liveCache {
			if oldestKey == "" || entry.created.Before(oldest) {
				oldestKey, oldest = storedKey, entry.created
			}
		}
		if oldestKey != "" {
			delete(m.liveCache, oldestKey)
		}
	}
	m.liveCache[key] = liveCacheEntry{
		result:  result,
		expires: now.Add(ttl),
		created: now,
	}
}

// refreshLiveCache replaces the placeholder of one indexer in a cached
// partial answer when its detached worker finally finishes. A repeated request
// inside the partial TTL then sees the late rows instead of the first snapshot.
func (m *Manager) refreshLiveCache(key string, outcome LiveIndexerResult) {
	if key == "" || outcome.IndexerID <= 0 {
		return
	}
	m.liveCacheMu.Lock()
	defer m.liveCacheMu.Unlock()
	entry, ok := m.liveCache[key]
	if !ok || time.Now().After(entry.expires) {
		return
	}
	replaced := false
	for i := range entry.result.Indexers {
		if entry.result.Indexers[i].IndexerID != outcome.IndexerID {
			continue
		}
		if entry.result.Indexers[i].TimedOut || entry.result.Indexers[i].Skipped {
			entry.result.Indexers[i] = outcome
			replaced = true
		}
		break
	}
	if !replaced {
		return
	}
	stored := 0
	for _, item := range entry.result.Indexers {
		stored += item.Results
	}
	entry.result.Stored = stored
	m.liveCache[key] = entry
}

// liveOne runs one indexer. It is deliberately independent of the request
// context so a late indexer still stores its result after the fan-out returned.
// Request context is used only while waiting for a slot or for an identical
// worker; once the slot is owned the background context keeps the request
// alive.
func (m *Manager) liveOne(reqCtx, workCtx context.Context, indexer store.Indexer, req LiveQuery, matcher *store.BlocklistMatcher, onStart func()) LiveIndexerResult {
	started := time.Now()
	outcome := LiveIndexerResult{IndexerID: indexer.ID, Name: indexer.Name, Mode: requestedMode(req)}

	// Build the plan before touching the semaphore. Feed-only sources, mode
	// fallbacks and unsupported queries must not occupy or wait for a slot.
	connector, _, err := m.Connector(workCtx, indexer.ID)
	if err != nil {
		outcome.Err = m.redact(indexer.ID, errorText(err))
		outcome.Duration = time.Since(started)
		return outcome
	}
	plan, ok, reason := planLiveSearch(connector.Capabilities(), req)
	if !ok {
		outcome.Skipped = true
		outcome.Err = reason
		outcome.Duration = time.Since(started)
		return outcome
	}
	if IsNonLatinQuery(req.Query) && m.skipsNonLatin(workCtx, indexer, req.Query) {
		outcome.Skipped = true
		outcome.Err = NonLatinSkipReason
		outcome.Duration = time.Since(started)
		return outcome
	}
	outcome.Mode = string(plan.mode)
	outcome.Fallback = plan.fallback
	outcome.Query = plan.request.Query
	plan.request.ForceLive = req.ForceLive
	if liveFirstPageOnly(indexer.ConfigJSON) {
		plan.request.FirstPageOnly = true
	}
	if m.breakerOpen(indexer.ID, indexer.Slug) {
		outcome.Skipped = true
		outcome.Err = "circuit breaker open"
		outcome.Duration = time.Since(started)
		return outcome
	}

	key := liveWorkerKey(indexer.ID, plan)
	worker, leader := m.joinLiveWorker(key)
	defer m.detachLiveWorker(worker)
	if !leader {
		select {
		case <-worker.done:
			return worker.result
		case <-reqCtx.Done():
			outcome.TimedOut = true
			outcome.Duration = time.Since(started)
			return outcome
		}
	}
	// From here on every return must publish the result and remove the worker
	// entry, otherwise a later request would wait forever for a ghost.
	finish := func(result LiveIndexerResult) LiveIndexerResult {
		m.finishLiveWorker(key, worker, result)
		return result
	}

	if !m.reserveLiveWaiter() {
		m.liveQueueDrop.Add(1)
		m.logger.Debug("live search: queue full", "indexer", indexer.Slug)
		outcome.Skipped = true
		outcome.Err = "live queue full"
		outcome.Duration = time.Since(started)
		return finish(outcome)
	}
	select {
	case m.liveSem <- struct{}{}:
		m.liveWaiters.Add(-1)
		worker.mu.Lock()
		worker.running = true
		worker.mu.Unlock()
		if onStart != nil {
			onStart()
		}
		defer func() { <-m.liveSem }()
	case <-reqCtx.Done():
		m.liveWaiters.Add(-1)
		outcome.TimedOut = true
		outcome.Err = "live search canceled while waiting for a slot"
		outcome.Duration = time.Since(started)
		return finish(outcome)
	case <-worker.abandoned:
		m.liveWaiters.Add(-1)
		outcome.Skipped = true
		outcome.Err = "no request is waiting for this live worker"
		outcome.Duration = time.Since(started)
		return finish(outcome)
	}

	items, err := m.Search(workCtx, indexer.ID, plan.request)
	if err != nil {
		outcome.Err = m.redact(indexer.ID, errorText(err))
		outcome.Duration = time.Since(started)
		return finish(outcome)
	}
	count, err := m.storeLiveItems(workCtx, indexer, items, matcher)
	if err != nil {
		outcome.Err = m.redact(indexer.ID, errorText(err))
	}
	outcome.Results = count
	outcome.Duration = time.Since(started)
	return finish(outcome)
}

func (m *Manager) reserveLiveWaiter() bool {
	waiters := m.liveWaiters.Add(1)
	if waiters > liveQueueLimit {
		m.liveWaiters.Add(-1)
		return false
	}
	for {
		max := m.liveWaitersMax.Load()
		if waiters <= max || m.liveWaitersMax.CompareAndSwap(max, waiters) {
			break
		}
	}
	return true
}

func (m *Manager) joinLiveWorker(key string) (*liveWorker, bool) {
	m.liveWorkersMu.Lock()
	defer m.liveWorkersMu.Unlock()
	if worker, ok := m.liveWorkers[key]; ok {
		worker.mu.Lock()
		worker.refs++
		worker.mu.Unlock()
		return worker, false
	}
	worker := &liveWorker{done: make(chan struct{}), abandoned: make(chan struct{}), refs: 1}
	m.liveWorkers[key] = worker
	return worker, true
}

func (m *Manager) detachLiveWorker(worker *liveWorker) {
	worker.mu.Lock()
	if worker.refs > 0 {
		worker.refs--
	}
	abandon := worker.refs == 0 && !worker.running
	worker.mu.Unlock()
	if abandon {
		worker.abandon.Do(func() { close(worker.abandoned) })
	}
}

func (m *Manager) finishLiveWorker(key string, worker *liveWorker, result LiveIndexerResult) {
	m.liveWorkersMu.Lock()
	worker.result = result
	close(worker.done)
	delete(m.liveWorkers, key)
	m.liveWorkersMu.Unlock()
}

// liveWorkerKey identifies one indexer and one effective query. Plan fallbacks
// are included, so two app spellings that produce the same request share one
// worker.
func liveWorkerKey(indexerID int64, plan livePlan) string {
	ids := append([]int(nil), plan.request.Categories...)
	sort.Ints(ids)
	return strings.Join([]string{
		strconv.FormatInt(indexerID, 10),
		string(plan.mode),
		textutil.NormalizeTitle(plan.request.Query),
		strconv.Itoa(plan.request.Season),
		strconv.Itoa(plan.request.Episode),
		strconv.Itoa(plan.request.Year),
		strings.ToLower(strings.TrimSpace(plan.request.IMDbID)),
		strings.ToLower(strings.TrimSpace(plan.request.TMDbID)),
		strings.ToLower(strings.TrimSpace(plan.request.TVDbID)),
		fmt.Sprint(ids),
		strconv.Itoa(plan.request.Limit),
		freeleechKeyPart(plan.request.FreeleechOnly),
		strconv.FormatBool(plan.request.ForceLive),
	}, "|")
}

// LiveQueueStats exposes the bounded waiter queue for tests and diagnostics.
func (m *Manager) LiveQueueStats() (waiters, dropped, max int64) {
	return m.liveWaiters.Load(), m.liveQueueDrop.Load(), m.liveWaitersMax.Load()
}

type livePlan struct {
	request  engine.SearchRequest
	mode     engine.Mode
	fallback bool
}

// planLiveSearch decides the effective mode and query. It mirrors the
// fallbacks used by Jackett and Prowlarr: a TV search without tv-search
// support becomes a text search for "SxxEyy", a movie search appends the year,
// and an ID-only request is skipped instead of inventing a query.
func planLiveSearch(caps engine.Capabilities, req LiveQuery) (livePlan, bool, string) {
	if caps.LocalOnly {
		return livePlan{}, false, "feed-only indexer: cache only"
	}
	mode := engine.Mode(strings.ToLower(strings.TrimSpace(req.Mode)))
	if mode == "" {
		mode = engine.ModeSearch
	}
	if !mode.Valid() {
		return livePlan{}, false, "unsupported search mode"
	}
	query := strings.TrimSpace(req.Query)
	categories := append([]int(nil), req.Categories...)
	if len(categories) == 0 {
		// Arr movie/tv requests may omit cat=. The definition category map
		// still needs the standard root to choose c=Movies or c=TV.
		switch mode {
		case engine.ModeMovie:
			categories = []int{2000}
		case engine.ModeTV:
			categories = []int{5000}
		}
	}
	plan := livePlan{
		mode: mode,
		request: engine.SearchRequest{
			Mode:          mode,
			Query:         query,
			Season:        req.Season,
			Episode:       req.Episode,
			Year:          req.Year,
			IMDbID:        strings.TrimSpace(req.IMDbID),
			TMDbID:        strings.TrimSpace(req.TMDbID),
			TVDbID:        strings.TrimSpace(req.TVDbID),
			Artist:        strings.TrimSpace(req.Artist),
			Album:         strings.TrimSpace(req.Album),
			Author:        strings.TrimSpace(req.Author),
			Title:         strings.TrimSpace(req.Title),
			Categories:    categories,
			Limit:         req.Limit,
			SkipDetails:   true,
			FreeleechOnly: req.FreeleechOnly,
		},
	}
	if plan.request.Limit <= 0 {
		plan.request.Limit = 50
	}
	if caps.Protocol == engine.ProtocolEd2k {
		// An eD2k listing has no magnet or .torrent: the link lives on the
		// topic page. Resolve a bounded number of topics so a live client
		// search returns the real ed2k:// links instead of a proxy link the
		// client cannot recognise. The archive run already stores the rest.
		plan.request.SkipDetails = false
		if plan.request.Limit > 10 {
			plan.request.Limit = 10
		}
	}

	supportsMode := caps.Supports(mode)
	switch mode {
	case engine.ModeSearch:
		if !supportsMode {
			return livePlan{}, false, "search not supported"
		}
	case engine.ModeTV:
		if !supportsMode {
			if !caps.Supports(engine.ModeSearch) || query == "" {
				return livePlan{}, false, "tv-search not supported"
			}
			plan.mode = engine.ModeSearch
			plan.fallback = true
			plan.request.Mode = engine.ModeSearch
			plan.request.Query = appendEpisode(query, req.Season, req.Episode)
		}
	case engine.ModeMovie:
		if !supportsMode {
			if !caps.Supports(engine.ModeSearch) || query == "" {
				return livePlan{}, false, "movie-search not supported"
			}
			plan.mode = engine.ModeSearch
			plan.fallback = true
			plan.request.Mode = engine.ModeSearch
			plan.request.Query = appendYear(query, req.Year)
		}
	case engine.ModeMusic, engine.ModeBook:
		if !supportsMode {
			if !caps.Supports(engine.ModeSearch) || query == "" {
				return livePlan{}, false, string(mode) + " not supported"
			}
			plan.mode = engine.ModeSearch
			plan.fallback = true
			plan.request.Mode = engine.ModeSearch
		}
	}

	if plan.request.Query == "" {
		// Without a keyword only an identifier or a music/book field the
		// connector declares can answer.
		if !hasSupportedID(caps, plan.mode, plan.request) &&
			!hasSupportedField(caps, plan.mode, plan.request) {
			return livePlan{}, false, "no query and no supported field"
		}
	}
	return plan, true, ""
}

// hasSupportedField reports whether the request carries a music or book
// parameter the effective mode accepts. It never invents a query.
func hasSupportedField(caps engine.Capabilities, mode engine.Mode, req engine.SearchRequest) bool {
	candidates := []struct {
		param string
		value string
	}{
		{engine.ParamArtist, req.Artist},
		{engine.ParamAlbum, req.Album},
		{engine.ParamAuthor, req.Author},
		{engine.ParamTitle, req.Title},
	}
	for _, candidate := range candidates {
		if strings.TrimSpace(candidate.value) != "" && caps.SupportsParam(mode, candidate.param) {
			return true
		}
	}
	return false
}

// hasSupportedID reports whether the request has at least one identifier the
// effective mode accepts. It never fabricates a query.
func hasSupportedID(caps engine.Capabilities, mode engine.Mode, req engine.SearchRequest) bool {
	candidates := []struct {
		param string
		value string
	}{
		{engine.ParamIMDbID, req.IMDbID},
		{engine.ParamTMDbID, req.TMDbID},
		{engine.ParamTVDbID, req.TVDbID},
	}
	for _, candidate := range candidates {
		if strings.TrimSpace(candidate.value) != "" && caps.SupportsParam(mode, candidate.param) {
			return true
		}
	}
	return false
}

// appendEpisode adds the canonical SxxEyy (or Sxx) tag without duplicating a
// tag the user already typed.
func appendEpisode(query string, season, episode int) string {
	if season <= 0 {
		return query
	}
	if liveSeasonEpisode.MatchString(query) {
		return query
	}
	tag := fmt.Sprintf("S%02d", season)
	if episode > 0 {
		tag += fmt.Sprintf("E%02d", episode)
	}
	return strings.TrimSpace(query + " " + tag)
}

// appendYear appends the release year when it is known and not already part
// of the query.
func appendYear(query string, year int) string {
	if year <= 0 {
		return query
	}
	value := strconv.Itoa(year)
	for _, field := range strings.Fields(query) {
		if field == value {
			return query
		}
	}
	return strings.TrimSpace(query + " " + value)
}

func requestedMode(req LiveQuery) string {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		return string(engine.ModeSearch)
	}
	return mode
}

func liveQueryPresent(req LiveQuery) bool {
	if strings.TrimSpace(req.Query) != "" {
		return true
	}
	if strings.TrimSpace(req.IMDbID) != "" || strings.TrimSpace(req.TMDbID) != "" ||
		strings.TrimSpace(req.TVDbID) != "" {
		return true
	}
	return strings.TrimSpace(req.Artist) != "" || strings.TrimSpace(req.Album) != "" ||
		strings.TrimSpace(req.Author) != "" || strings.TrimSpace(req.Title) != ""
}

// storeLiveItems writes the items of a live search into the cache. It never
// opens a details page and never downloads a payload: a magnet is built from
// the infohash in the listing, otherwise the item is kept behind a sealed
// download reference that the existing resolver opens at grab time.
func (m *Manager) storeLiveItems(ctx context.Context, indexer store.Indexer, items []engine.Item, matcher *store.BlocklistMatcher) (int, error) {
	stored := 0
	seen := make(map[string]struct{}, len(items))
	for _, raw := range items {
		if ctx.Err() != nil {
			return stored, ctx.Err()
		}
		item := raw
		// The same repair as the full run: a title that a site handed out
		// double encoded must not reach the cache, the search title or the
		// magnet name.
		item.Title = textutil.RepairDoubleEncoded(item.Title)
		usenet := item.Protocol == engine.ProtocolUsenet ||
			(strings.EqualFold(strings.TrimSpace(indexer.Protocol), "usenet") && item.Protocol == "")
		hash := itemHash(item)
		if usenet {
			// A Newznab item has no infohash and no magnet. Keeping either one
			// would make the Torznab output look like a torrent and hide the
			// NZB behind a client that cannot open it.
			hash = ""
			item.InfoHash = ""
			item.Magnet = ""
		}
		if hash != "" {
			item.InfoHash = hash
		}
		magnet := strings.TrimSpace(item.Magnet)
		if magnet == "" && hash != "" {
			magnet = feed.MagnetFromHash(hash, item.Title)
		}
		item.Magnet = magnet
		if key := itemIdentity(item); key != "" {
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}
		}
		category := itemCategory(item)
		if _, blocked := matcher.Match(hash, item.Title, indexer.Name, category); blocked {
			continue
		}

		// An eD2k item is complete when the search already resolved its link.
		if link := strings.TrimSpace(item.Ed2k); link != "" {
			now := time.Now()
			release := &store.Release{
				DedupKey:       releaseKey("", item, indexer.Slug),
				Title:          item.Title,
				SearchTitle:    textutil.NormalizeTitle(item.Title),
				Size:           item.Size,
				Seeders:        item.Seeders,
				Leechers:       item.Leechers,
				Freeleech:      item.Freeleech,
				FreeleechKnown: item.FreeleechKnown,
				Category:       category,
				PublishedAt:    item.Published,
				GUID:           item.GUID,
				Ed2k:           link,
				Ed2kHash:       strings.ToLower(strings.TrimSpace(item.Ed2kHash)),
				Protocol:       "ed2k",
				FirstSeenAt:    now,
				LastSeenAt:     now,
			}
			if _, skipped, err := m.upsertReleaseRetry(ctx, release); err != nil {
				return stored, Internal("store a live result", err)
			} else if skipped {
				continue
			}
			if err := m.store.RecordReleaseSource(ctx, store.ReleaseSource{
				ReleaseID:   release.ID,
				IndexerID:   indexer.ID,
				FirstSeenAt: release.FirstSeenAt,
				LastSeenAt:  release.LastSeenAt,
				Seeders:     item.Seeders,
				Leechers:    item.Leechers,
			}); err != nil {
				if errors.Is(err, store.ErrIndexerGone) {
					m.logger.Debug("live search: indexer deleted during search; provenance discarded",
						"indexer", indexer.Slug)
					break
				}
				m.logger.Warn("live search: provenance", "indexer", indexer.Slug, "error", err)
			}
			stored++
			continue
		}
		// A row of an eD2k source with no link at all is a topic whose page
		// could not be opened. A sealed reference would grab the topic's first
		// file, not the one the client chose, so the row is dropped like the
		// scheduled archive drops it. A topic that carried a magnet or a
		// .torrent arrives here as a torrent row and is stored as one.
		if strings.EqualFold(strings.TrimSpace(indexer.Protocol), "ed2k") &&
			magnet == "" && strings.TrimSpace(item.DownloadURL) == "" {
			continue
		}

		downloadRef := ""
		needsRef := usenet ||
			(magnet == "" && (hash == "" || feed.LooksLikeTorrentURL(item.DownloadURL, item.Attributes["enclosure_type"])))
		if needsRef {
			if m.vault == nil {
				continue
			}
			if strings.TrimSpace(item.GUID) == "" &&
				strings.TrimSpace(item.DownloadURL) == "" && strings.TrimSpace(item.DetailsURL) == "" {
				continue
			}
			ref, refErr := SealDownloadRef(m.vault, indexer.ID, item)
			if refErr != nil {
				m.logger.Warn("live search: seal download reference",
					"indexer", indexer.Slug, "error", refErr)
				continue
			}
			downloadRef = ref
		}

		dedupKey := releaseKey(hash, item, indexer.Slug)
		if dedupKey == "" {
			continue
		}
		protocol := "torrent"
		if usenet {
			protocol = "usenet"
		}
		now := time.Now()
		release := &store.Release{
			DedupKey:       dedupKey,
			InfoHash:       hash,
			IMDbID:         item.IMDbID,
			TMDbID:         item.TMDbID,
			TVDbID:         item.TVDbID,
			Title:          item.Title,
			SearchTitle:    textutil.NormalizeTitle(item.Title),
			Size:           item.Size,
			Seeders:        item.Seeders,
			Leechers:       item.Leechers,
			Freeleech:      item.Freeleech,
			FreeleechKnown: item.FreeleechKnown,
			Category:       category,
			PublishedAt:    item.Published,
			GUID:           item.GUID,
			Magnet:         magnet,
			Protocol:       protocol,
			FirstSeenAt:    now,
			LastSeenAt:     now,
		}
		if _, skipped, err := m.upsertReleaseRetry(ctx, release); err != nil {
			return stored, Internal("store a live result", err)
		} else if skipped {
			continue
		}
		if err := m.store.RecordReleaseSource(ctx, store.ReleaseSource{
			ReleaseID:   release.ID,
			IndexerID:   indexer.ID,
			FirstSeenAt: release.FirstSeenAt,
			LastSeenAt:  release.LastSeenAt,
			Seeders:     item.Seeders,
			Leechers:    item.Leechers,
			DownloadRef: downloadRef,
		}); err != nil {
			if errors.Is(err, store.ErrIndexerGone) {
				m.logger.Debug("live search: indexer deleted during search; provenance discarded",
					"indexer", indexer.Slug)
				break
			}
			m.logger.Warn("live search: provenance", "indexer", indexer.Slug, "error", err)
		}
		stored++
	}
	if stored > 0 {
		m.store.InvalidateCounts()
	}
	return stored, nil
}

// NonLatinSkipReason is the outcome text of an indexer left out because the
// query is written in a script the site does not carry.
const NonLatinSkipReason = "title in another script: not sent to this site"

// skipsNonLatin applies the indexer's choice for a query in another script.
// The definition is read only for such a query and only on the automatic
// choice; a definition that cannot be read sends the query as before.
func (m *Manager) skipsNonLatin(ctx context.Context, indexer store.Indexer, query string) bool {
	choice := store.NormalizeNonLatin(indexer.NonLatin)
	language := ""
	if choice == store.NonLatinAuto {
		def, err := m.definitionFor(ctx, indexer)
		if err != nil || def == nil {
			return false
		}
		language = def.Meta.Language
	}
	return skipNonLatinQuery(choice, language, query)
}
