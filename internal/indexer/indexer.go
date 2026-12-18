// Package indexer is the integration layer of indexarr 2: it turns a stored
// definition plus one configured indexer plus its vault secrets into a live
// engine.Connector, caches the result, and runs one indexer into the release
// cache. Every configured indexer goes through its family or definition
// connector; there is no bridged legacy path.
package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buzzqw/indexarr/internal/definition"
	"github.com/buzzqw/indexarr/internal/engine"
	"github.com/buzzqw/indexarr/internal/family"
	"github.com/buzzqw/indexarr/internal/store"
	"github.com/buzzqw/indexarr/internal/vault"
)

// DefaultMaxTorrentsPerRun bounds how many .torrent payloads one run fetches.
const DefaultMaxTorrentsPerRun = 30

// maxRunItems bounds the engine items kept in RunStats for the admin UI.
const maxRunItems = 100

const (
	// sessionSweepInterval is how often idle browser sessions are checked. It
	// matches the gextto sweeper: often enough that a browser does not survive
	// long after the last request, cheap when there is nothing to close.
	sessionSweepInterval = 2 * time.Minute
	sessionSweepTimeout  = 45 * time.Second
	sessionCloseTimeout  = 20 * time.Second
	// sessionReconcileStartDelay leaves a restarting process a moment to
	// settle before it closes the sessions it may find from the old one.
	sessionReconcileStartDelay = 30 * time.Second
)

var (
	// ErrVaultRequired is returned when an indexer has sealed secrets but the
	// Manager was built without a vault.
	ErrVaultRequired = errors.New("indexer: vault required for indexer secrets")

	// ErrStoreRequired is returned by New without a store.
	ErrStoreRequired = errors.New("indexer: store is required")

	// ErrQueryLimit is returned when an indexer has exhausted its daily query
	// budget. The limit covers search, latest and run attempts.
	ErrQueryLimit = errors.New("indexer: daily query limit reached")

	// ErrGrabLimit is returned when an indexer has exhausted its daily grab
	// budget for release downloads.
	ErrGrabLimit = errors.New("indexer: daily grab limit reached")
)

// Config configures a Manager. Store is required; every other field has a
// usable default.
type Config struct {
	Store             *store.Store
	Vault             *vault.Vault      // nil => indexers with secrets cannot be built
	Registry          *engine.Registry  // nil => built with family.Register
	Transport         *engine.Transport // nil => NewTransport(TransportConfig{})
	Logger            *slog.Logger
	MaxTorrentsPerRun int // 0 => 30
}

// Manager builds and caches connectors and runs indexers into the store.
type Manager struct {
	store       *store.Store
	vault       *vault.Vault
	registry    *engine.Registry
	transport   *engine.Transport
	logger      *slog.Logger
	maxTorrents int

	mu    sync.Mutex
	cache map[int64]cachedConnector

	// sessions tracks the FlareSolverr browser sessions owned by the cached
	// connectors, so orphan cleanup never closes a session still in use.
	sessions *engine.SessionRegistry

	// liveCache keeps recent fan-out results so Sonarr/Radarr repetitions and
	// pagination do not hit every site again. It is bounded and expires.
	liveCacheMu sync.Mutex
	liveCache   map[string]liveCacheEntry

	liveFlightMu sync.Mutex
	liveFlights  map[string]*liveFlight

	// runLocks serializes the full runs of one indexer. A manual update and
	// the scheduled pass can otherwise log in at the same time: the forum
	// invalidates the form token of the first request and both fail.
	runLocksMu sync.Mutex
	runLocks   map[int64]*sync.Mutex

	// liveSem is the global fan-out limit shared by every Torznab request.
	liveSem chan struct{}

	// liveWorkers deduplicates in-flight (indexer, effective query) workers.
	// A detached worker remains here until it finishes, so later requests join
	// it instead of starting a second one.
	liveWorkersMu  sync.Mutex
	liveWorkers    map[string]*liveWorker
	liveWaiters    atomic.Int64
	liveWaitersMax atomic.Int64
	liveQueueDrop  atomic.Int64

	// liveStats keeps a small per-indexer picture of the newest live searches.
	// The early-finish rule uses it to stop waiting for sites that, on average,
	// answer late without bringing a result.
	liveStatsMu sync.Mutex
	liveStats   map[int64]*liveStatSeries

	// liveRuns keeps the fan-out of each query alive after the first page
	// returned. The next page waits for it, so the rows found by the late
	// workers are part of the same client search instead of the next one.
	liveRunsMu sync.Mutex
	liveRuns   map[string]*liveRun

	// liveEpisodes remembers when one Sonarr/Radarr search for an episode
	// started. The title variants of the same episode share one wait budget,
	// so four requests cannot cost four full windows.
	liveEpisodesMu sync.Mutex
	liveEpisodes   map[string]time.Time
}

type liveRun struct {
	done    chan struct{}
	started time.Time
}

type liveFlight struct {
	done   chan struct{}
	result LiveResult
	err    error
}

type liveWorker struct {
	done      chan struct{}
	result    LiveIndexerResult
	abandoned chan struct{}
	mu        sync.Mutex
	refs      int
	running   bool
	abandon   sync.Once
}

type liveCacheEntry struct {
	result  LiveResult
	expires time.Time
	created time.Time
}

const liveCacheMaxEntries = 256

type cachedConnector struct {
	key       string
	connector engine.Connector
	secrets   []string
	transport *engine.Transport
}

// RunStats is what one Run did. Items is capped to keep memory bounded.
//
// Skipped is the legacy "not stored" counter: it includes duplicates, which
// are also reported separately, so existing callers keep their meaning. The
// Discarded* counters partition the real discard reasons and sum to
// Discarded. Completeness is measured on the normalized items the connector
// returned, before any run-level filter.
type RunStats struct {
	Seen     int
	New      int
	Updated  int
	Blocked  int
	Skipped  int
	Torrents int
	Items    []engine.Item

	Duplicates      int
	Discarded       int
	DiscardNoLink   int
	DiscardTooOld   int
	DiscardCategory int
	DiscardParse    int
	DiscardOther    int
	FieldTotal      int
	FieldSize       int
	FieldSeeders    int
	FieldCategory   int
	FieldDate       int
	FieldHash       int
	SampleItems     []store.SampleItem
	maxSampleItems  int
}

// New builds a Manager.
func New(cfg Config) (*Manager, error) {
	if cfg.Store == nil {
		return nil, ErrStoreRequired
	}
	registry := cfg.Registry
	if registry == nil {
		registry = engine.NewRegistry()
		if err := family.Register(registry); err != nil {
			return nil, fmt.Errorf("indexer: register family connectors: %w", err)
		}
	}
	transport := cfg.Transport
	if transport == nil {
		transport = engine.NewTransport(engine.TransportConfig{})
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	maxTorrents := cfg.MaxTorrentsPerRun
	if maxTorrents <= 0 {
		maxTorrents = DefaultMaxTorrentsPerRun
	}
	m := &Manager{
		store:        cfg.Store,
		vault:        cfg.Vault,
		registry:     registry,
		transport:    transport,
		logger:       logger,
		maxTorrents:  maxTorrents,
		cache:        make(map[int64]cachedConnector),
		sessions:     engine.NewSessionRegistry(),
		liveCache:    make(map[string]liveCacheEntry),
		liveFlights:  make(map[string]*liveFlight),
		liveWorkers:  make(map[string]*liveWorker),
		liveStats:    make(map[int64]*liveStatSeries),
		liveRuns:     make(map[string]*liveRun),
		liveEpisodes: make(map[string]time.Time),
		liveSem:      make(chan struct{}, liveGlobalConcurrency),
	}
	// Best effort: a fresh database simply starts with an empty picture and
	// the fan-out waits normally until it has measured the sites.
	seedCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	m.seedLiveStats(seedCtx)
	cancel()
	return m, nil
}

// Connector returns the live connector for one indexer together with the
// indexer row it was built from. Connectors are cached per indexer and rebuilt
// when the definition body, the definition timestamp or the indexer row
// changes.
func (m *Manager) Connector(ctx context.Context, indexerID int64) (engine.Connector, store.Indexer, error) {
	indexer, err := m.store.GetIndexer(ctx, indexerID)
	if err != nil {
		return nil, store.Indexer{}, Internal("load indexer",
			fmt.Errorf("indexer %d: %w", indexerID, err))
	}
	connector, err := m.connectorFor(ctx, indexer)
	if err != nil {
		return nil, indexer, Internal("build the connector", err)
	}
	return connector, indexer, nil
}

// ConnectorForRow is Connector for callers that already hold the indexer
// row (the live fan-out lists every indexer first): it skips the per-indexer
// GetIndexer read.
func (m *Manager) ConnectorForRow(ctx context.Context, indexer store.Indexer) (engine.Connector, error) {
	connector, err := m.connectorFor(ctx, indexer)
	if err != nil {
		return nil, Internal("build the connector", err)
	}
	return connector, nil
}

// Invalidate drops the cached connector of one indexer.
func (m *Manager) Invalidate(indexerID int64) {
	m.mu.Lock()
	entry, ok := m.cache[indexerID]
	delete(m.cache, indexerID)
	m.mu.Unlock()
	if ok {
		// Closing the browser is a network call to FlareSolverr: keep it off
		// the handler that saved the indexer. Without it the session would
		// stay alive until the next request of the same definition.
		m.closeConnectorAsync(entry.connector)
	}
	m.liveCacheMu.Lock()
	m.liveCache = make(map[string]liveCacheEntry)
	m.liveCacheMu.Unlock()
}

// InvalidateAll drops every cached connector.
func (m *Manager) InvalidateAll() {
	m.mu.Lock()
	entries := make([]cachedConnector, 0, len(m.cache))
	for _, entry := range m.cache {
		entries = append(entries, entry)
	}
	m.cache = make(map[int64]cachedConnector)
	m.mu.Unlock()
	for _, entry := range entries {
		m.closeConnectorAsync(entry.connector)
	}
	m.liveCacheMu.Lock()
	m.liveCache = make(map[string]liveCacheEntry)
	m.liveCacheMu.Unlock()
}

// CloseAll closes the browser sessions of every cached connector and empties
// the cache. It runs at shutdown, so stopping indexarr does not leave Chromium
// running for days.
func (m *Manager) CloseAll(ctx context.Context) {
	if m == nil {
		return
	}
	m.mu.Lock()
	entries := make([]cachedConnector, 0, len(m.cache))
	for _, entry := range m.cache {
		entries = append(entries, entry)
	}
	m.cache = make(map[int64]cachedConnector)
	m.mu.Unlock()
	for _, entry := range entries {
		m.closeConnector(ctx, entry.connector)
	}
}

// SweepSessions closes the browser sessions that have been idle longer than
// the definition's idle timeout and returns how many browsers were closed.
func (m *Manager) SweepSessions(ctx context.Context) int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	connectors := make([]engine.Connector, 0, len(m.cache))
	for _, entry := range m.cache {
		connectors = append(connectors, entry.connector)
	}
	m.mu.Unlock()
	closed := 0
	for _, connector := range connectors {
		holder, ok := connector.(engine.SessionConnector)
		if !ok {
			continue
		}
		if holder.SweepSession(ctx) {
			closed++
		}
	}
	return closed
}

// ReconcileSessions closes the FlareSolverr browser sessions that carry a
// prefix owned by indexarr but are not live in this process, and returns how
// many browsers were closed. The idle sweep only sees the cached connectors:
// without this pass a session left by a stopped process, or by a definition
// nobody has queried since the restart, would keep its Chromium alive until
// FlareSolverr restarts.
func (m *Manager) ReconcileSessions(ctx context.Context) int {
	if m == nil || m.sessions == nil || m.store == nil {
		return 0
	}
	network, err := m.store.LoadSettings(ctx)
	if err != nil {
		return 0
	}
	global := strings.TrimSpace(network.FlareSolverrURL)
	timeout := time.Duration(network.FlareSolverrTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(store.DefaultSettings().FlareSolverrTimeoutSeconds) * time.Second
	}
	// Default session names start with "indexarr-": registering the wildcard
	// also covers the sessions of a definition removed from the store.
	if global != "" {
		m.sessions.RegisterPrefix(global, "indexarr")
	}
	m.seedSessionPrefixes(ctx, global)
	closed := 0
	for _, endpoint := range m.sessions.Endpoints() {
		closed += m.sessions.ReconcileSessions(ctx, endpoint, timeout)
	}
	return closed
}

// seedSessionPrefixes registers the ownership prefix of every stored
// definition with a persistent session. A definition that has not been queried
// since the restart has no cached connector, so its prefix would otherwise be
// unknown to the reconcile and its session from the previous run would survive.
func (m *Manager) seedSessionPrefixes(ctx context.Context, global string) {
	defs, err := m.store.ListDefinitions(ctx)
	if err != nil {
		return
	}
	for _, stored := range defs {
		parsed, err := definition.ParseShared([]byte(stored.Body))
		if err != nil || parsed.Session == nil {
			continue
		}
		mode := strings.ToLower(strings.TrimSpace(parsed.Session.Mode))
		if mode != "" && mode != "flaresolverr" {
			continue
		}
		endpoint := sessionSeedEndpoint(parsed.Session.Endpoint, global)
		if endpoint == "" {
			continue
		}
		m.sessions.RegisterPrefix(endpoint, sessionPrefix(parsed))
	}
}

// sessionSeedEndpoint resolves the endpoint of a stored definition without an
// indexer instance: a template means "the global setting", which is what the
// connector falls back to when the rendered value is empty.
func sessionSeedEndpoint(declared, global string) string {
	declared = strings.TrimSpace(declared)
	if declared == "" || strings.Contains(declared, "{{") {
		return strings.TrimSpace(global)
	}
	return declared
}

// sessionPrefix mirrors the default of DefinitionConnector.configureSession.
func sessionPrefix(def *definition.Definition) string {
	prefix := strings.TrimSpace(def.Session.NamePrefix)
	if prefix == "" {
		prefix = "indexarr-" + def.Meta.ID
	}
	return prefix
}

// StartSessionSweeper closes idle browser sessions and reconciles the ones
// left by a previous run in the background until ctx is cancelled. A
// Cloudflare-protected indexer queried once would otherwise keep a whole
// Chromium (hundreds of MB) alive for the rest of the process.
func (m *Manager) StartSessionSweeper(ctx context.Context) {
	if m == nil {
		return
	}
	// Sessions left by the previous run are already waiting in FlareSolverr:
	// close them once before the regular idle sweep starts. The short delay
	// leaves a restarting process time to settle, as the gextto worker does.
	select {
	case <-ctx.Done():
		return
	case <-time.After(sessionReconcileStartDelay):
	}
	if closed := m.reconcileOnce(ctx); closed > 0 && m.logger != nil {
		m.logger.Info("closed FlareSolverr sessions left by a previous run", "browsers", closed)
	}
	ticker := time.NewTicker(sessionSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweepCtx, cancel := context.WithTimeout(ctx, sessionSweepTimeout)
			closed := m.SweepSessions(sweepCtx)
			cancel()
			// Routine housekeeping: 44 lines a day at info level told the
			// operator nothing. Orphans below stay at info, they mean a leak.
			if closed > 0 && m.logger != nil {
				m.logger.Debug("closed idle FlareSolverr sessions", "browsers", closed)
			}
			orphans := m.reconcileOnce(ctx)
			if orphans > 0 && m.logger != nil {
				m.logger.Info("closed orphan FlareSolverr sessions", "browsers", orphans)
			}
		}
	}
}

// reconcileOnce bounds one global reconcile with the sweep timeout.
func (m *Manager) reconcileOnce(ctx context.Context) int {
	reconcileCtx, cancel := context.WithTimeout(ctx, sessionSweepTimeout)
	defer cancel()
	return m.ReconcileSessions(reconcileCtx)
}

func (m *Manager) closeConnector(ctx context.Context, connector engine.Connector) {
	// Stop the background search queue first: a session close is a network
	// call, and the queued sends must not use the connector while it closes.
	if closer, ok := connector.(interface{ Close() }); ok {
		closer.Close()
	}
	holder, ok := connector.(engine.SessionConnector)
	if !ok {
		return
	}
	if err := holder.CloseSession(ctx); err != nil && m.logger != nil {
		m.logger.Debug("closing a FlareSolverr session failed", "error", err)
	}
}

func (m *Manager) closeConnectorAsync(connector engine.Connector) {
	// Stop the queue now, not when the browser-close goroutine runs: a queued
	// search must not leave while the manager is dropping the connector.
	if closer, ok := connector.(interface{ Close() }); ok {
		closer.Close()
	}
	if _, ok := connector.(engine.SessionConnector); !ok {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), sessionCloseTimeout)
		defer cancel()
		m.closeConnector(ctx, connector)
	}()
}

// connectorFor loads the definition, builds the settings map and returns the
// cached or freshly built connector.
func (m *Manager) connectorFor(ctx context.Context, indexer store.Indexer) (engine.Connector, error) {
	// On a cache hit only the stored fingerprint and timestamp are needed:
	// reading the definition body and hashing it on every live worker cost a
	// query with the body on the hottest path.
	hash, updatedAt, metaErr := m.store.DefinitionMeta(ctx, indexer.DefinitionID)
	if metaErr != nil {
		return nil, fmt.Errorf("indexer %s: load definition %q: %w", indexer.Slug, indexer.DefinitionID, metaErr)
	}
	if strings.TrimSpace(hash) != "" {
		key := connectorKeyHash(hash, updatedAt, indexer)
		m.mu.Lock()
		if entry, ok := m.cache[indexer.ID]; ok && entry.key == key {
			m.mu.Unlock()
			return entry.connector, nil
		}
		m.mu.Unlock()
	}
	def, err := m.store.GetDefinition(ctx, indexer.DefinitionID)
	if err != nil {
		return nil, fmt.Errorf("indexer %s: load definition %q: %w", indexer.Slug, indexer.DefinitionID, err)
	}
	// Old rows may carry no stored hash; fall back to hashing the body.
	fingerprint := strings.TrimSpace(def.Hash)
	if fingerprint == "" {
		fingerprint = definition.Fingerprint([]byte(def.Body))
	}
	// The key carries the definition fingerprint, so a cached connector was
	// built from this exact body: the YAML is parsed only on a miss.
	key := connectorKeyHash(fingerprint, def.UpdatedAt, indexer)
	m.mu.Lock()
	if entry, ok := m.cache[indexer.ID]; ok && entry.key == key {
		m.mu.Unlock()
		return entry.connector, nil
	}
	m.mu.Unlock()

	parsed, err := definition.Parse([]byte(def.Body))
	if err != nil {
		return nil, fmt.Errorf("indexer %s: parse definition %q: %w", indexer.Slug, def.ID, err)
	}

	config, err := decodeConfig(indexer.ConfigJSON)
	if err != nil {
		return nil, fmt.Errorf("indexer %s: parse config_json: %w", indexer.Slug, err)
	}
	settings := settingsFromConfig(config)
	secretValues, err := m.applySecrets(ctx, indexer.ID, settings)
	if err != nil {
		return nil, err
	}
	applyDefaults(indexer, parsed, settings)

	network, err := m.store.LoadSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("indexer %s: load network settings: %w", indexer.Slug, err)
	}
	solver, solverOverride, err := challengeSolver(settings, network)
	if err != nil {
		return nil, redactError(fmt.Errorf("indexer %s: %w", indexer.Slug, err), secretValues)
	}

	proxyURL, proxySecrets, err := m.proxyURLFor(ctx, indexer)
	if err != nil {
		return nil, redactError(err, append(secretValues, proxySecrets...))
	}
	secretValues = append(secretValues, proxySecrets...)

	protocol := engine.Protocol(strings.TrimSpace(indexer.Protocol))
	if !protocol.Valid() {
		protocol = engine.ProtocolTorrent
	}
	ref := engine.IndexerRef{
		ID:       indexer.ID,
		Slug:     indexer.Slug,
		Name:     indexer.Name,
		Protocol: protocol,
	}

	// The shared transport serves every public indexer. A local indexer (an
	// explicit opt-in) and an indexer with a proxy get their own transport, so
	// private addresses and the proxy stay scoped to that one indexer.
	transport := m.transport
	transportCfg := m.transport.Config()
	allowPrivate := settingBool(settings["allow_private"])
	// A per-indexer timeout is an explicit request to give this site a
	// different window from the global one, so it needs its own transport
	// even when the address is public and no proxy is configured.
	if indexer.RequestTimeoutSeconds > 0 {
		transportCfg.Timeout = time.Duration(indexer.RequestTimeoutSeconds) * time.Second
	}
	// Settings are read on every connector build, so changing the global
	// FlareSolverr URL or its timeout takes effect without a restart.
	if solver != nil || transportCfg.Solver != nil {
		solverOverride = true
	}
	if allowPrivate || proxyURL != "" || solverOverride || indexer.RequestTimeoutSeconds > 0 {
		if allowPrivate {
			transportCfg.AllowPrivate = true
		}
		if proxyURL != "" {
			transportCfg.ProxyURL = proxyURL
		}
		transportCfg.Solver = solver
		transport = engine.NewTransport(transportCfg)
	}

	name := connectorName(parsed, def)
	var connector engine.Connector
	switch name {
	case "", "definition":
		// The flood clock lives in memory in the connector. After a restart
		// the newest search row tells when the site really answered, so a
		// queued search cannot be sent before the definition's interval and a
		// refusal pause that was still active is not lost.
		lastSearchAt, refusals, historyErr := m.store.LastSearchOutcome(ctx, indexer.ID)
		if historyErr != nil && m.logger != nil {
			m.logger.Warn("cannot read the last search time",
				"indexer", indexer.Slug, "error", historyErr)
		}
		var blockedUntil time.Time
		if refusals > 0 {
			blockedUntil = lastSearchAt.Add(engine.SearchRefusalPause(
				parsed.Search.Interval.Duration(), refusals))
		}
		connector, err = engine.NewDefinitionConnector(engine.DefinitionConfig{
			Indexer:         ref,
			Definition:      parsed,
			Settings:        settings,
			Transport:       transport,
			SessionEndpoint: network.FlareSolverrURL,
			SessionTimeout:  time.Duration(network.FlareSolverrTimeoutSeconds) * time.Second,
			Sessions:        m.sessions,
			DeferredSearch:  m.deferredSearchObserver(indexer),
			DeferredSearchAllowed: func(ctx context.Context) error {
				return m.checkQueryLimit(ctx, indexer.ID)
			},
			SavePendingSearches: m.pendingSearchSaver(indexer),
			LastSearchAt:        lastSearchAt,
			SearchBlockedUntil:  blockedUntil,
			SearchRefusals:      refusals,
		})
		if err != nil {
			return nil, redactError(fmt.Errorf("indexer %s: build definition connector: %w", indexer.Slug, err), secretValues)
		}
	default:
		// Every family connector is native now, including torznab and rss:
		// the Jackett/Prowlarr bridge is an ordinary torznab indexer.
		if _, ok := m.registry.Factory(name); !ok {
			return nil, fmt.Errorf("indexer %s: connector %q is not registered", indexer.Slug, name)
		}
		connector, err = m.registry.NewConnector(name, engine.Config{
			Indexer:   ref,
			Settings:  settings,
			Transport: transport,
		})
		if err != nil {
			return nil, redactError(fmt.Errorf("indexer %s: build connector %q: %w", indexer.Slug, name, err), secretValues)
		}
	}

	entry := cachedConnector{key: key, connector: connector, secrets: secretValues, transport: transport}
	m.mu.Lock()
	// A concurrent build may have won the race. Reuse it so callers always
	// observe one cached connector per indexer.
	if existing, ok := m.cache[indexer.ID]; ok && existing.key == key {
		m.mu.Unlock()
		return existing.connector, nil
	}
	replaced, had := m.cache[indexer.ID]
	m.cache[indexer.ID] = entry
	m.mu.Unlock()
	if had {
		// The connector was rebuilt because the definition or the settings
		// changed: drop its browser too, otherwise the old session stays alive
		// until the next request of the definition.
		m.closeConnectorAsync(replaced.connector)
	}
	// Only the connector kept in the cache takes over the saved queue: the old
	// one is closed above and a connector that lost the build race is never
	// resumed, so a page cannot be sent twice.
	m.resumePendingSearches(ctx, indexer, connector)
	return connector, nil
}

// connectorName applies the precedence fixed by the plan: the YAML
// connector, then the definitions.family column, then the native definition
// interpreter.
func connectorName(parsed *definition.Definition, def store.Definition) string {
	if name := strings.ToLower(strings.TrimSpace(parsed.Connector)); name != "" {
		return name
	}
	if name := strings.ToLower(strings.TrimSpace(def.Family)); name != "" {
		return name
	}
	return "definition"
}

func connectorKey(def store.Definition, indexer store.Indexer) string {
	fingerprint := strings.TrimSpace(def.Hash)
	if fingerprint == "" {
		fingerprint = definition.Fingerprint([]byte(def.Body))
	}
	return connectorKeyHash(fingerprint, def.UpdatedAt, indexer)
}

func connectorKeyHash(fingerprint string, defUpdatedAt time.Time, indexer store.Indexer) string {
	var b strings.Builder
	b.WriteString(fingerprint)
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(defUpdatedAt.UnixNano(), 10))
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(indexer.UpdatedAt.UnixNano(), 10))
	b.WriteByte('|')
	b.WriteString(indexer.ConfigJSON)
	b.WriteByte('|')
	b.WriteString(indexer.Name)
	b.WriteByte('|')
	b.WriteString(indexer.Slug)
	b.WriteByte('|')
	b.WriteString(indexer.Protocol)
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(indexer.RequestTimeoutSeconds))
	b.WriteByte('|')
	if indexer.ProxyID != nil {
		b.WriteString(strconv.FormatInt(*indexer.ProxyID, 10))
	}
	return b.String()
}

// proxyURLFor resolves the optional proxy of an indexer. Sealed credentials are
// decrypted and injected as username:password into the proxy URL. The returned
// plaintext values are used only to redact errors and are never logged.
func (m *Manager) proxyURLFor(ctx context.Context, indexer store.Indexer) (string, []string, error) {
	if indexer.ProxyID == nil {
		return "", nil, nil
	}
	proxy, err := m.store.GetProxy(ctx, *indexer.ProxyID)
	if err != nil {
		return "", nil, fmt.Errorf("indexer %s: load proxy %d: %w", indexer.Slug, *indexer.ProxyID, err)
	}
	raw := strings.TrimSpace(proxy.URL)
	if raw == "" {
		return "", nil, fmt.Errorf("indexer %s: proxy %d has no URL", indexer.Slug, proxy.ID)
	}
	if len(proxy.SecretsEnc) == 0 {
		return raw, nil, nil
	}
	if m.vault == nil {
		return "", nil, fmt.Errorf("indexer %s: proxy %d has sealed credentials: %w",
			indexer.Slug, proxy.ID, ErrVaultRequired)
	}
	credentials, err := m.vault.OpenString(string(proxy.SecretsEnc))
	if err != nil {
		return "", nil, fmt.Errorf("indexer %s: decrypt proxy %d credentials: %w",
			indexer.Slug, proxy.ID, err)
	}
	withCredentials, err := proxyWithCredentials(raw, credentials)
	if err != nil {
		return "", nil, fmt.Errorf("indexer %s: proxy %d: %w", indexer.Slug, proxy.ID, err)
	}
	var secrets []string
	if strings.TrimSpace(credentials) != "" {
		secrets = append(secrets, credentials)
	}
	return withCredentials, secrets, nil
}

// proxyWithCredentials injects decrypted credentials into a proxy URL. The
// error never repeats the URL or the credentials.
func proxyWithCredentials(raw, credentials string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" {
		return "", errors.New("invalid proxy URL")
	}
	credentials = strings.TrimSpace(credentials)
	if credentials == "" {
		return raw, nil
	}
	username, password, hasPassword := strings.Cut(credentials, ":")
	if hasPassword {
		parsed.User = url.UserPassword(username, password)
	} else {
		parsed.User = url.User(username)
	}
	return parsed.String(), nil
}

// applySecrets decrypts every secret of the indexer into settings and returns
// the plaintext values so errors can be redacted. Values never appear in
// returned errors or logs.
func (m *Manager) applySecrets(ctx context.Context, indexerID int64, settings map[string]string) ([]string, error) {
	secrets, err := m.store.ListSecrets(ctx, indexerID)
	if err != nil {
		return nil, fmt.Errorf("indexer %d: list secrets: %w", indexerID, err)
	}
	if len(secrets) == 0 {
		return nil, nil
	}
	if m.vault == nil {
		return nil, fmt.Errorf("indexer %d: %w", indexerID, ErrVaultRequired)
	}
	values := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		value, err := m.vault.Open(secret.Nonce, secret.Ciphertext)
		if err != nil {
			return nil, fmt.Errorf("indexer %d: decrypt secret %q: %w", indexerID, secret.Key, err)
		}
		settings[secret.Key] = value
		if value != "" {
			values = append(values, value)
		}
	}
	return values, nil
}

// applyDefaults gives family connectors the settings they read and exposes the
// indexer identity to definitions. An explicitly configured value always wins.
func applyDefaults(indexer store.Indexer, parsed *definition.Definition, settings map[string]string) {
	// Format v1 setting names are slugs, so a definition declares "apikey" and
	// the family connectors read the canonical "api_key". Keep the two names in
	// sync here as the definition connector already does for its own settings.
	if strings.TrimSpace(settings["api_key"]) == "" {
		settings["api_key"] = settings["apikey"]
	}
	if strings.TrimSpace(settings["apikey"]) == "" {
		settings["apikey"] = settings["api_key"]
	}
	if strings.TrimSpace(settings["base_url"]) == "" {
		if url := strings.TrimSpace(settings["url"]); url != "" {
			settings["base_url"] = url
		} else if parsed != nil && len(parsed.Meta.URLs) > 0 {
			settings["base_url"] = parsed.Meta.URLs[0]
		}
	}
	if strings.TrimSpace(settings["url"]) == "" {
		settings["url"] = settings["base_url"]
	}
	if strings.TrimSpace(settings["name"]) == "" {
		settings["name"] = indexer.Name
	}
	if strings.TrimSpace(settings["slug"]) == "" {
		settings["slug"] = indexer.Slug
	}
	if strings.TrimSpace(settings["protocol"]) == "" {
		settings["protocol"] = indexer.Protocol
	}
}

// decodeConfig parses config_json into a generic object. Numbers stay exact by
// using json.Number.
func decodeConfig(raw string) (map[string]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return map[string]any{}, nil
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var out map[string]any
	if err := decoder.Decode(&out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

// settingsFromConfig flattens config_json into the string map connectors
// receive. Arrays become comma-separated lists.
func settingsFromConfig(config map[string]any) map[string]string {
	out := make(map[string]string, len(config))
	for key, value := range config {
		out[key] = settingString(value)
	}
	return out
}

func settingString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case bool:
		return strconv.FormatBool(typed)
	case json.Number:
		return typed.String()
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case []any:
		parts := make([]string, 0, len(typed))
		for _, item := range typed {
			if text := settingString(item); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, ",")
	case map[string]any:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return ""
		}
		return string(encoded)
	default:
		return fmt.Sprint(typed)
	}
}

// queryFromConfig returns the configured run query, if any.
func queryFromConfig(config map[string]any) string {
	value, ok := config["query"]
	if !ok {
		return ""
	}
	return strings.TrimSpace(settingString(value))
}

// categoriesFromValue accepts an array or a comma-separated string.
func categoriesFromValue(value any) []int {
	switch typed := value.(type) {
	case nil:
		return nil
	case []int:
		return append([]int(nil), typed...)
	case []any:
		out := make([]int, 0, len(typed))
		for _, item := range typed {
			out = appendCategories(out, settingString(item))
		}
		return dedupeCategories(out)
	case string:
		return dedupeCategories(appendCategories(nil, typed))
	default:
		return dedupeCategories(appendCategories(nil, settingString(typed)))
	}
}

func appendCategories(out []int, raw string) []int {
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.Atoi(part)
		if err != nil || id <= 0 {
			continue
		}
		out = append(out, id)
	}
	return out
}

// challengeSolver resolves the Cloudflare retry for one indexer. The
// per-indexer "challenge" setting is "none" or "flaresolverr"; empty follows
// the global FlareSolverr URL. A per-indexer URL and timeout override the
// global values. The second return value says whether the connector needs a
// private transport even when it has no proxy and no private-address opt-in.
func challengeSolver(settings map[string]string, network store.Settings) (engine.ChallengeSolver, bool, error) {
	mode := strings.ToLower(strings.TrimSpace(settings["challenge"]))
	switch mode {
	case "", "auto", "none", "flaresolverr":
	default:
		return nil, false, fmt.Errorf("challenge: unsupported value %q", mode)
	}
	perSiteURL := strings.TrimSpace(settings["flaresolverr_url"])
	perSiteTimeout := strings.TrimSpace(settings["flaresolverr_timeout"])
	override := mode != "" || perSiteURL != "" || perSiteTimeout != ""

	if mode == "none" {
		return nil, true, nil
	}

	endpoint := perSiteURL
	if endpoint == "" {
		endpoint = strings.TrimSpace(network.FlareSolverrURL)
	}
	timeoutSeconds := network.FlareSolverrTimeoutSeconds
	if perSiteTimeout != "" {
		value, err := strconv.Atoi(perSiteTimeout)
		if err != nil || value < 5 || value > 300 {
			return nil, override, fmt.Errorf("challenge: FlareSolverr timeout must be 5-300 seconds")
		}
		timeoutSeconds = value
	}
	if timeoutSeconds <= 0 {
		timeoutSeconds = 60
	}
	if endpoint == "" {
		if mode == "flaresolverr" {
			return nil, override, errors.New("challenge: FlareSolverr is enabled but no URL is configured")
		}
		return nil, override, nil
	}
	return engine.NewFlareSolverrSolver(endpoint, time.Duration(timeoutSeconds)*time.Second), override, nil
}

func settingBool(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func dedupeCategories(in []int) []int {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(in))
	out := make([]int, 0, len(in))
	for _, id := range in {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// CircuitState reports the live breaker state of one source: "open",
// "half-open" or "closed". Unknown sources report "closed".
func (m *Manager) CircuitState(indexerID int64, slug string) engine.BreakerState {
	m.mu.Lock()
	entry, ok := m.cache[indexerID]
	m.mu.Unlock()
	transport := m.transport
	if ok && entry.transport != nil {
		transport = entry.transport
	}
	if transport == nil {
		return engine.BreakerClosed
	}
	return transport.BreakerState(slug)
}

// CircuitOpenUntil reports when a paused source is probed again. It reads the
// same transport CircuitState uses: the cached connector's private one, or the
// shared transport. The host cooldown a 429 taught the site is considered too
// and wins when it is later: that is the time the operator really waits, while
// the per-indexer breaker only lasts the base cooldown.
func (m *Manager) CircuitOpenUntil(indexer store.Indexer) (time.Time, bool) {
	m.mu.Lock()
	entry, ok := m.cache[indexer.ID]
	m.mu.Unlock()
	transport := m.transport
	if ok && entry.transport != nil {
		transport = entry.transport
	}
	if transport == nil {
		return time.Time{}, false
	}
	until, found := transport.BreakerOpenUntil(indexer.Slug)
	if host := m.indexerHost(indexer, entry, ok); host != "" {
		if hostUntil, hostFound := transport.HostOpenUntil(host); hostFound &&
			(!found || hostUntil.After(until)) {
			return hostUntil, true
		}
	}
	return until, found
}

// ResetCircuit clears the live breaker of one source, both the per-indexer
// entry and the per-host entry it shares with its mirrors, so the next request
// is attempted at once. It is the manual answer to a paused source: the
// automatic cooldown is bounded but the operator may know the site is back.
// It never touches the stored state or the query budget.
func (m *Manager) ResetCircuit(ctx context.Context, indexerID int64) (store.Indexer, error) {
	indexer, err := m.store.GetIndexer(ctx, indexerID)
	if err != nil {
		return store.Indexer{}, err
	}
	m.mu.Lock()
	entry, ok := m.cache[indexerID]
	m.mu.Unlock()

	transport := m.transport
	if ok && entry.transport != nil {
		transport = entry.transport
	}
	if transport == nil {
		return indexer, nil
	}
	transport.ResetBreaker(indexer.Slug)
	if host := m.indexerHost(indexer, entry, ok); host != "" {
		transport.ResetHost(host)
	}
	return indexer, nil
}

// indexerHost reports the hostname the source is talking to: the address of
// the cached connector (the mirror it moved to, when it moved), or the
// configured address when no connector has been built yet.
func (m *Manager) indexerHost(indexer store.Indexer, entry cachedConnector, cached bool) string {
	if cached && entry.connector != nil {
		if active, ok := entry.connector.(interface{ ActiveBaseURL() *url.URL }); ok {
			if base := active.ActiveBaseURL(); base != nil && base.Hostname() != "" {
				return base.Hostname()
			}
		}
	}
	config, err := decodeConfig(indexer.ConfigJSON)
	if err != nil {
		return ""
	}
	settings := settingsFromConfig(config)
	applyDefaults(indexer, nil, settings)
	for _, key := range []string{"base_url", "url", "site"} {
		raw := strings.TrimSpace(settings[key])
		if raw == "" {
			continue
		}
		parsed, parseErr := url.Parse(raw)
		if parseErr == nil && parsed.Hostname() != "" {
			return parsed.Hostname()
		}
	}
	return ""
}

// ActiveBaseURL reports the address a source is using now, read from the
// connector already in the cache: the definition's first address, or the
// mirror it moved to when that one stopped answering. It never builds a
// connector, so a source that has not run yet reports false.
func (m *Manager) ActiveBaseURL(indexerID int64) (string, bool) {
	m.mu.Lock()
	entry, ok := m.cache[indexerID]
	m.mu.Unlock()
	if !ok || entry.connector == nil {
		return "", false
	}
	active, ok := entry.connector.(interface{ ActiveBaseURL() *url.URL })
	if !ok {
		return "", false
	}
	base := active.ActiveBaseURL()
	if base == nil {
		return "", false
	}
	return base.String(), true
}

// breakerOpen reports whether the existing per-indexer breaker is open for the
// transport that actually serves this indexer (the shared one, or the private
// transport built for a local/proxied site).
func (m *Manager) breakerOpen(indexerID int64, slug string) bool {
	return m.CircuitState(indexerID, slug) == engine.BreakerOpen
}

// redact removes every known secret value of the indexer and the usual
// credential query parameters from text. It is safe to call at any time.
func (m *Manager) redact(indexerID int64, text string) string {
	m.mu.Lock()
	var secrets []string
	if entry, ok := m.cache[indexerID]; ok {
		secrets = append(secrets, entry.secrets...)
	}
	m.mu.Unlock()

	return redactValues(text, secrets)
}

// RedactError removes every known secret value of an indexer from an error
// message. It is safe to call from the scheduler before logging.
func (m *Manager) RedactError(indexerID int64, err error) string {
	if err == nil {
		return ""
	}
	return m.redact(indexerID, errorText(err))
}

func errorText(err error) string {
	text := strings.TrimSpace(err.Error())
	text = strings.ReplaceAll(text, "\n", " ")
	if len(text) > 500 {
		text = text[:500] + "…"
	}
	return text
}

// lockRun waits for the full run of one indexer to finish and returns the
// release function. The lock is per indexer: two sources still run together.
func (m *Manager) lockRun(indexerID int64) func() {
	m.runLocksMu.Lock()
	if m.runLocks == nil {
		m.runLocks = make(map[int64]*sync.Mutex)
	}
	lock := m.runLocks[indexerID]
	if lock == nil {
		lock = &sync.Mutex{}
		m.runLocks[indexerID] = lock
	}
	m.runLocksMu.Unlock()
	lock.Lock()
	return lock.Unlock
}
