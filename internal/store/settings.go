package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buzzqw/indexarr/internal/vault"
)

// settingsTTL bounds how long a LoadSettings snapshot may be reused. Writes
// through SaveSettings invalidate immediately; the TTL only covers direct
// settings-table writes (maintenance state, legacy migration).
const settingsTTL = 10 * time.Second

type settingsCache struct {
	mu    sync.Mutex
	rev   uint64
	ok    bool
	at    time.Time
	value Settings
}

func (s *Store) invalidateSettingsCache() {
	s.settingsCache.mu.Lock()
	s.settingsCache.rev++
	s.settingsCache.ok = false
	s.settingsCache.mu.Unlock()
}

// Setting keys. They are stored one row per key so a new option can be added
// without a schema migration.
const (
	KeyAPIKey               = "api_key"
	KeyPublicURL            = "public_url"
	KeyTrustedHosts         = "trusted_hosts"
	KeyFlareSolverr         = "flaresolverr_url"
	KeyFlareSolverrTimeout  = "flaresolverr_timeout_seconds"
	KeyDefaultInterval      = "default_interval_seconds"
	KeyRetentionDays        = "retention_days"
	KeyHistoryRetentionDays = "history_retention_days"
	KeyStoredSourceLimit    = "stored_source_limit"
	KeyStoredRetentionDays  = "stored_retention_days"
	KeyMaxTorrentBytes      = "max_torrent_bytes"
	KeyFetchTimeout         = "fetch_timeout_seconds"
	KeyWorkers              = "workers"
	KeyMaxTorrentsPerRun    = "max_torrents_per_run"
	KeyFetchTorrents        = "fetch_torrents"
	KeyUserAgent            = "user_agent"
	KeyUIUser               = "ui_user"
	KeyUIPasswordHash       = "ui_password_hash"
	KeyTorznabDownloadFac   = "torznab_download_factor"
	KeyTorznabUploadFactor  = "torznab_upload_factor"
	KeyNotifyWebhook        = "notify_webhook_url"
	KeyNotifyTelegramToken  = "notify_telegram_token"
	KeyNotifyTelegramChat   = "notify_telegram_chat_id"
	KeyNotifyAppriseURL     = "notify_apprise_url"
	KeyNotifyAppriseKey     = "notify_apprise_key"
	KeyNotifyDiscordURL     = "notify_discord_webhook_url"
	KeyNotifySlackURL       = "notify_slack_webhook_url"
	KeyNotifyGotifyURL      = "notify_gotify_url"
	KeyNotifyGotifyToken    = "notify_gotify_token"
	KeyNotifyNtfyURL        = "notify_ntfy_url"
	KeyNotifyNtfyTopic      = "notify_ntfy_topic"
	KeyNotifyNtfyToken      = "notify_ntfy_token"
	KeyNotifyPushoverToken  = "notify_pushover_token"
	KeyNotifyPushoverUser   = "notify_pushover_user"
	KeyNotifySMTPHost       = "notify_smtp_host"
	KeyNotifySMTPStartTLS   = "notify_smtp_starttls"
	KeyNotifySMTPUsername   = "notify_smtp_username"
	KeyNotifySMTPPassword   = "notify_smtp_password"
	KeyNotifySMTPFrom       = "notify_smtp_from"
	KeyNotifySMTPTo         = "notify_smtp_to"
	KeyNotifyScriptPath     = "notify_script_path"
	KeyNotifyScriptArgs     = "notify_script_args"
	KeyNotifyNewReleases    = "notify_new_releases"
	KeyNotifyFailures       = "notify_failures"
	KeyNotifyGrabFailed     = "notify_grab_failed"
	KeyNotifyGrabSuccess    = "notify_grab_success"
	KeyNotifyCatalogUpdated = "notify_catalog_updated"
	KeyNotifyBackupFailed   = "notify_backup_failed"
	KeyNotifyCooldown       = "notify_cooldown_minutes"
	KeyNotifyLanguage       = "notify_language"
	KeyUILanguage           = "ui_language"
	KeyAutoDisableAfter     = "auto_disable_after"
	KeyLogLevel             = "log_level"
	KeyAPIRateLimit         = "api_rate_limit_per_minute"
	KeyBackupEnabled        = "backup_enabled"
	KeyBackupInterval       = "backup_interval_hours"
	KeyMaintenanceAuto      = "maintenance_auto"
	KeyMaintenanceIdle      = "maintenance_idle_minutes"
	KeyBackupKeep           = "backup_keep"
	KeyTorznabLive          = "torznab_live_search"
	KeyTorznabLiveTimeout   = "torznab_live_timeout_seconds"
	KeyTorznabProxyMagnets  = "torznab_proxy_magnets"
	KeyTorznabProxyEd2k     = "torznab_proxy_ed2k"
	KeyTorznabLiveCache     = "torznab_live_cache_seconds"
	KeyTorznabLiveWait      = "torznab_live_wait_seconds"
	KeyDownloadClient       = "download_client"
	KeyDownloadClientURL    = "download_client_url"
	KeyDownloadClientUser   = "download_client_user"
	KeyDownloadClientPass   = "download_client_password"
	KeyDownloadClientCat    = "download_client_category"
	KeyDownloadClientPath   = "download_client_save_path"
	KeyDownloadClientPause  = "download_client_paused"
	KeyHostRate             = "host_rate"
	KeyHostBurst            = "host_burst"
	KeyBreakerThreshold     = "breaker_threshold"
	KeyBreakerCooldown      = "breaker_cooldown"
	KeySetupDismissed       = "setup_dismissed"
	KeySeedersTTLHours      = "seeders_ttl_hours"
)

// Settings are the runtime options edited from the web interface.
type Settings struct {
	APIKey    string
	PublicURL string
	// TrustedHosts is an optional comma-separated allowlist of hostnames the
	// public links may be built from. Empty accepts every Host header, so an
	// existing installation keeps working unchanged.
	TrustedHosts               string
	FlareSolverrURL            string
	FlareSolverrTimeoutSeconds int
	DefaultIntervalSeconds     int
	RetentionDays              int
	// HistoryRetentionDays is how long run history, its metrics, app
	// searches and indexer samples are kept. Zero keeps them forever.
	HistoryRetentionDays int
	// StoredSourceLimit is the soft limit of search-only sites whose new
	// releases are memorised. The fourth source warns; it is not blocked.
	StoredSourceLimit int
	// StoredRetentionDays is the retention of releases that came only from a
	// stored source. Zero keeps them forever; favorites and downloads survive.
	StoredRetentionDays   int
	MaxTorrentBytes       int64
	FetchTimeoutSeconds   int
	Workers               int
	MaxTorrentsPerRun     int
	FetchTorrents         bool
	UserAgent             string
	UIUser                string
	UIPasswordHash        string
	TorznabDownloadFactor int
	TorznabUploadFactor   int
	NotifyWebhookURL      string
	NotifyTelegramToken   string
	NotifyTelegramChatID  string
	// Apprise posts a JSON title/body/type to an Apprise API server. The key
	// selects one Apprise configuration and is optional.
	NotifyAppriseURL string
	NotifyAppriseKey string
	// Discord and Slack receive an incoming-webhook JSON POST.
	NotifyDiscordURL string
	NotifySlackURL   string
	// Gotify needs the server address and an application token.
	NotifyGotifyURL   string
	NotifyGotifyToken string
	// ntfy publishes the message on a topic; the token protects a private one.
	NotifyNtfyURL   string
	NotifyNtfyTopic string
	NotifyNtfyToken string
	// Pushover needs the application token and the user or group key.
	NotifyPushoverToken string
	NotifyPushoverUser  string
	// Email over SMTP. Host is host:port; STARTTLS upgrades port 587.
	NotifySMTPHost     string
	NotifySMTPStartTLS bool
	NotifySMTPUsername string
	NotifySMTPPassword string
	NotifySMTPFrom     string
	NotifySMTPTo       string
	// A custom script runs on the host; the event travels in INDEXARR_*
	// environment variables.
	NotifyScriptPath  string
	NotifyScriptArgs  string
	NotifyNewReleases bool
	// NotifyFailures gates the indexer state changes: a site that becomes
	// unreachable, blocked, degraded or healthy again.
	NotifyFailures       bool
	NotifyGrabFailed     bool
	NotifyGrabSuccess    bool
	NotifyCatalogUpdated bool
	NotifyBackupFailed   bool
	// NotifyCooldownMinutes is the anti-spam window for the same event kind
	// and source. Zero means the documented default.
	NotifyCooldownMinutes int
	// UILanguage is the language the operator last chose in the interface.
	// Background jobs have no request, so it is also the default language of
	// the notification messages.
	UILanguage string
	// NotifyLanguage is the language of the notification messages when the
	// operator wants one different from the interface. Empty means "same as
	// the interface": UILanguage is used.
	NotifyLanguage      string
	AutoDisableAfter    int
	LogLevel            string
	APIRateLimit        int
	BackupEnabled       bool
	BackupIntervalHours int
	// MaintenanceAuto runs the routine maintenance (checks, duplicate merge,
	// cleanup of unusable rows, index upkeep, compaction) once a day when
	// indexarr has been idle for MaintenanceIdleMinutes.
	MaintenanceAuto        bool
	MaintenanceIdleMinutes int
	BackupKeep             int
	TorznabLiveSearch      bool
	TorznabProxyMagnets    bool // magnet grabs go through /dl and are counted
	TorznabProxyEd2k       bool // eD2k grabs go through /dl and are counted
	TorznabLiveTimeout     int
	TorznabLiveCache       int
	TorznabLiveWait        int
	DownloadClient         string
	DownloadClientURL      string
	DownloadClientUser     string
	DownloadClientPassword string
	DownloadClientCategory string
	DownloadClientSavePath string
	DownloadClientPaused   bool
	HostRate               float64
	HostBurst              int
	BreakerThreshold       int
	BreakerCooldownSeconds int
	// SetupDismissed remembers that the operator skipped the first-run
	// wizard. It is reopened from Settings → General.
	SetupDismissed  bool
	SeedersTTLHours int
}

// DefaultSettings returns the options used before the first save.
func DefaultSettings() Settings {
	return Settings{
		DefaultIntervalSeconds:     3600,
		RetentionDays:              0,
		HistoryRetentionDays:       30,
		StoredSourceLimit:          3,
		StoredRetentionDays:        90,
		MaxTorrentBytes:            8 << 20,
		FlareSolverrTimeoutSeconds: 60,
		FetchTimeoutSeconds:        45,
		Workers:                    2,
		MaxTorrentsPerRun:          30,
		FetchTorrents:              true,
		UserAgent:                  "indexarr/1.0",
		TorznabDownloadFactor:      0,
		TorznabUploadFactor:        1,
		NotifyNewReleases:          true,
		NotifyFailures:             true,
		NotifyGrabFailed:           true,
		NotifyGrabSuccess:          true,
		NotifyCatalogUpdated:       true,
		NotifyBackupFailed:         true,
		NotifyCooldownMinutes:      30,
		UILanguage:                 "en",
		AutoDisableAfter:           0,
		BackupEnabled:              true,
		BackupIntervalHours:        24,
		MaintenanceAuto:            true,
		MaintenanceIdleMinutes:     15,
		BackupKeep:                 7,
		TorznabLiveSearch:          true,
		TorznabProxyEd2k:           true,
		TorznabLiveTimeout:         20,
		TorznabLiveCache:           300,
		TorznabLiveWait:            5,
		DownloadClient:             "none",
		HostRate:                   1,
		HostBurst:                  4,
		BreakerThreshold:           5,
		BreakerCooldownSeconds:     600,
		SeedersTTLHours:            6,
	}
}

// DefaultInterval is the scheduler interval when a source does not override it.
// SeedersTTL is how old a provenance row must be before the refresh job
// queries the source again.
func (s Settings) SeedersTTL() time.Duration {
	hours := s.SeedersTTLHours
	if hours < 1 {
		hours = 6
	}
	return time.Duration(hours) * time.Hour
}

// NotifyCooldown is the anti-spam window for one event kind and source.
func (s Settings) NotifyCooldown() time.Duration {
	minutes := s.NotifyCooldownMinutes
	if minutes <= 0 {
		minutes = 30
	}
	if minutes > 7*24*60 {
		minutes = 7 * 24 * 60
	}
	return time.Duration(minutes) * time.Minute
}

func (s Settings) DefaultInterval() time.Duration {
	seconds := s.DefaultIntervalSeconds
	if seconds < 60 {
		seconds = 60
	}
	return time.Duration(seconds) * time.Second
}

// FetchTimeout is the per-request timeout towards an indexer or feed.
func (s Settings) FetchTimeout() time.Duration {
	seconds := s.FetchTimeoutSeconds
	if seconds < 5 {
		seconds = 5
	}
	return time.Duration(seconds) * time.Second
}

// BreakerCooldown is how long a host stays blocked after repeated failures or
// a Retry-After response.
func (s Settings) BreakerCooldown() time.Duration {
	seconds := s.BreakerCooldownSeconds
	if seconds < 1 {
		seconds = 60
	}
	return time.Duration(seconds) * time.Second
}

// LoadSettings reads every option, falling back to the defaults for missing or
// malformed rows. A snapshot microseconds old is reused instead of re-reading
// the table and re-opening every sealed secret on each request.
func (s *Store) LoadSettings(ctx context.Context) (Settings, error) {
	now := time.Now()
	s.settingsCache.mu.Lock()
	if s.settingsCache.ok && now.Sub(s.settingsCache.at) < settingsTTL {
		out := s.settingsCache.value
		s.settingsCache.mu.Unlock()
		return out, nil
	}
	rev := s.settingsCache.rev
	s.settingsCache.mu.Unlock()

	out, err := s.loadSettingsUncached(ctx)
	if err != nil {
		return out, err
	}
	s.settingsCache.mu.Lock()
	if s.settingsCache.rev == rev {
		s.settingsCache.ok = true
		s.settingsCache.at = now
		s.settingsCache.value = out
	}
	s.settingsCache.mu.Unlock()
	return out, nil
}

func (s *Store) loadSettingsUncached(ctx context.Context) (Settings, error) {
	out := DefaultSettings()
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return out, fmt.Errorf("load settings: %w", err)
	}
	defer rows.Close()
	values := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return out, err
		}
		values[key] = value
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	out.APIKey = strings.TrimSpace(values[KeyAPIKey])
	out.PublicURL = strings.TrimRight(strings.TrimSpace(values[KeyPublicURL]), "/")
	out.TrustedHosts = strings.TrimSpace(values[KeyTrustedHosts])
	out.FlareSolverrURL = strings.TrimRight(strings.TrimSpace(values[KeyFlareSolverr]), "/")
	out.UIUser = strings.TrimSpace(values[KeyUIUser])
	out.UIPasswordHash = values[KeyUIPasswordHash]
	out.UserAgent = strings.TrimSpace(values[KeyUserAgent])
	if out.UserAgent == "" {
		out.UserAgent = DefaultSettings().UserAgent
	}
	out.DefaultIntervalSeconds = intValue(values, KeyDefaultInterval, 3600, 60, 30*24*3600)
	out.RetentionDays = intValue(values, KeyRetentionDays, 0, 0, 3650)
	out.HistoryRetentionDays = intValue(values, KeyHistoryRetentionDays, 30, 0, 3650)
	out.StoredSourceLimit = intValue(values, KeyStoredSourceLimit, 3, 0, 20)
	out.StoredRetentionDays = intValue(values, KeyStoredRetentionDays, 90, 0, 3650)
	out.MaxTorrentBytes = int64(intValue(values, KeyMaxTorrentBytes, 8<<20, 64<<10, 64<<20))
	out.FlareSolverrTimeoutSeconds = intValue(values, KeyFlareSolverrTimeout, 60, 5, 300)
	out.FetchTimeoutSeconds = intValue(values, KeyFetchTimeout, 45, 5, 300)
	out.Workers = intValue(values, KeyWorkers, 2, 1, 16)
	out.MaxTorrentsPerRun = intValue(values, KeyMaxTorrentsPerRun, 30, 0, 200)
	out.TorznabDownloadFactor = intValue(values, KeyTorznabDownloadFac, 0, 0, 100)
	out.TorznabUploadFactor = intValue(values, KeyTorznabUploadFactor, 1, 0, 100)
	out.NotifyWebhookURL = strings.TrimSpace(values[KeyNotifyWebhook])
	out.NotifyTelegramToken = strings.TrimSpace(values[KeyNotifyTelegramToken])
	out.NotifyTelegramChatID = strings.TrimSpace(values[KeyNotifyTelegramChat])
	out.NotifyAppriseURL = strings.TrimRight(strings.TrimSpace(values[KeyNotifyAppriseURL]), "/")
	out.NotifyAppriseKey = strings.TrimSpace(values[KeyNotifyAppriseKey])
	out.NotifyDiscordURL = strings.TrimSpace(values[KeyNotifyDiscordURL])
	out.NotifySlackURL = strings.TrimSpace(values[KeyNotifySlackURL])
	out.NotifyGotifyURL = strings.TrimRight(strings.TrimSpace(values[KeyNotifyGotifyURL]), "/")
	out.NotifyGotifyToken = strings.TrimSpace(values[KeyNotifyGotifyToken])
	out.NotifyNtfyURL = strings.TrimRight(strings.TrimSpace(values[KeyNotifyNtfyURL]), "/")
	out.NotifyNtfyTopic = strings.Trim(strings.TrimSpace(values[KeyNotifyNtfyTopic]), "/")
	out.NotifyNtfyToken = strings.TrimSpace(values[KeyNotifyNtfyToken])
	out.NotifyPushoverToken = strings.TrimSpace(values[KeyNotifyPushoverToken])
	out.NotifyPushoverUser = strings.TrimSpace(values[KeyNotifyPushoverUser])
	out.NotifySMTPHost = strings.TrimSpace(values[KeyNotifySMTPHost])
	out.NotifySMTPStartTLS = boolValue(values, KeyNotifySMTPStartTLS, false)
	out.NotifySMTPUsername = strings.TrimSpace(values[KeyNotifySMTPUsername])
	out.NotifySMTPPassword = values[KeyNotifySMTPPassword]
	out.NotifySMTPFrom = strings.TrimSpace(values[KeyNotifySMTPFrom])
	out.NotifySMTPTo = strings.TrimSpace(values[KeyNotifySMTPTo])
	out.NotifyScriptPath = strings.TrimSpace(values[KeyNotifyScriptPath])
	out.NotifyScriptArgs = strings.TrimSpace(values[KeyNotifyScriptArgs])
	out.NotifyNewReleases = boolValue(values, KeyNotifyNewReleases, true)
	out.NotifyFailures = boolValue(values, KeyNotifyFailures, true)
	out.NotifyGrabFailed = boolValue(values, KeyNotifyGrabFailed, true)
	out.NotifyGrabSuccess = boolValue(values, KeyNotifyGrabSuccess, true)
	out.NotifyCatalogUpdated = boolValue(values, KeyNotifyCatalogUpdated, true)
	out.NotifyBackupFailed = boolValue(values, KeyNotifyBackupFailed, true)
	out.NotifyCooldownMinutes = intValue(values, KeyNotifyCooldown, 30, 1, 7*24*60)
	out.NotifyLanguage = normalizeLanguage(values[KeyNotifyLanguage])
	out.UILanguage = strings.ToLower(strings.TrimSpace(values[KeyUILanguage]))
	switch out.UILanguage {
	case "en", "it", "de", "fr", "es", "pl", "zh":
	default:
		out.UILanguage = "en"
	}
	// The channels live sealed in app_secrets. Opening them here keeps every
	// caller on the same Settings value, while the plaintext never reaches the
	// database. A missing row or a wrong master key leaves the field empty.
	if s.vaultValue() != nil {
		if value, ok := s.openAppSecret(ctx, AppSecretNotifyWebhook); ok {
			out.NotifyWebhookURL = value
		}
		if value, ok := s.openAppSecret(ctx, AppSecretNotifyTelegramToken); ok {
			out.NotifyTelegramToken = value
		}
		for _, item := range []struct {
			secret string
			target *string
		}{
			{AppSecretNotifyAppriseKey, &out.NotifyAppriseKey},
			{AppSecretNotifyDiscordURL, &out.NotifyDiscordURL},
			{AppSecretNotifySlackURL, &out.NotifySlackURL},
			{AppSecretNotifyGotifyToken, &out.NotifyGotifyToken},
			{AppSecretNotifyNtfyToken, &out.NotifyNtfyToken},
			{AppSecretNotifyPushoverToken, &out.NotifyPushoverToken},
			{AppSecretNotifyPushoverUser, &out.NotifyPushoverUser},
			{AppSecretNotifySMTPPassword, &out.NotifySMTPPassword},
		} {
			if value, ok := s.openAppSecret(ctx, item.secret); ok {
				*item.target = value
			}
		}
	}
	out.AutoDisableAfter = intValue(values, KeyAutoDisableAfter, 0, 0, 100)
	out.LogLevel = strings.ToLower(strings.TrimSpace(values[KeyLogLevel]))
	switch out.LogLevel {
	case "", "debug", "info", "warn", "error":
	default:
		out.LogLevel = ""
	}
	out.APIRateLimit = intValue(values, KeyAPIRateLimit, 0, 0, 100000)
	out.BackupEnabled = boolValue(values, KeyBackupEnabled, true)
	out.BackupIntervalHours = intValue(values, KeyBackupInterval, 24, 6, 168)
	out.MaintenanceAuto = boolValue(values, KeyMaintenanceAuto, true)
	out.MaintenanceIdleMinutes = intValue(values, KeyMaintenanceIdle, 15, 5, 240)
	out.BackupKeep = intValue(values, KeyBackupKeep, 7, 1, 60)
	out.TorznabLiveSearch = boolValue(values, KeyTorznabLive, true)
	out.TorznabProxyMagnets = boolValue(values, KeyTorznabProxyMagnets, false)
	out.TorznabProxyEd2k = boolValue(values, KeyTorznabProxyEd2k, true)
	out.TorznabLiveTimeout = intValue(values, KeyTorznabLiveTimeout, 20, 5, 120)
	out.TorznabLiveCache = intValue(values, KeyTorznabLiveCache, 300, 0, 3600)
	out.TorznabLiveWait = intValue(values, KeyTorznabLiveWait, 5, 1, 120)
	out.DownloadClient = strings.ToLower(strings.TrimSpace(values[KeyDownloadClient]))
	switch out.DownloadClient {
	case "qbittorrent", "transmission":
	case "", "none":
		out.DownloadClient = "none"
	default:
		out.DownloadClient = "none"
	}
	out.DownloadClientURL = strings.TrimRight(strings.TrimSpace(values[KeyDownloadClientURL]), "/")
	out.DownloadClientUser = strings.TrimSpace(values[KeyDownloadClientUser])
	out.DownloadClientPassword = values[KeyDownloadClientPass]
	out.DownloadClientCategory = strings.TrimSpace(values[KeyDownloadClientCat])
	out.DownloadClientSavePath = strings.TrimSpace(values[KeyDownloadClientPath])
	out.DownloadClientPaused = boolValue(values, KeyDownloadClientPause, false)
	out.HostRate = floatValue(values, KeyHostRate, 1, 0, 100)
	out.HostBurst = intValue(values, KeyHostBurst, 4, 1, 100)
	out.BreakerThreshold = intValue(values, KeyBreakerThreshold, 5, 1, 100)
	out.BreakerCooldownSeconds = intValue(values, KeyBreakerCooldown, 600, 1, 3600)
	out.SetupDismissed = boolValue(values, KeySetupDismissed, false)
	out.SeedersTTLHours = intValue(values, KeySeedersTTLHours, 6, 1, 168)
	if raw, ok := values[KeyFetchTorrents]; ok {
		out.FetchTorrents = raw == "1" || strings.EqualFold(raw, "true")
	}
	return out, nil
}

// SaveSettings writes every option.
func (s *Store) SaveSettings(ctx context.Context, in Settings) error {
	pairs := map[string]string{
		KeyAPIKey:               in.APIKey,
		KeyPublicURL:            strings.TrimRight(strings.TrimSpace(in.PublicURL), "/"),
		KeyTrustedHosts:         strings.TrimSpace(in.TrustedHosts),
		KeyFlareSolverr:         strings.TrimRight(strings.TrimSpace(in.FlareSolverrURL), "/"),
		KeyFlareSolverrTimeout:  strconv.Itoa(in.FlareSolverrTimeoutSeconds),
		KeyDefaultInterval:      strconv.Itoa(in.DefaultIntervalSeconds),
		KeyRetentionDays:        strconv.Itoa(in.RetentionDays),
		KeyHistoryRetentionDays: strconv.Itoa(in.HistoryRetentionDays),
		KeyStoredSourceLimit:    strconv.Itoa(in.StoredSourceLimit),
		KeyStoredRetentionDays:  strconv.Itoa(in.StoredRetentionDays),
		KeyMaxTorrentBytes:      strconv.FormatInt(in.MaxTorrentBytes, 10),
		KeyFetchTimeout:         strconv.Itoa(in.FetchTimeoutSeconds),
		KeyWorkers:              strconv.Itoa(in.Workers),
		KeyMaxTorrentsPerRun:    strconv.Itoa(in.MaxTorrentsPerRun),
		KeyUserAgent:            strings.TrimSpace(in.UserAgent),
		KeyUIUser:               strings.TrimSpace(in.UIUser),
		KeyUIPasswordHash:       in.UIPasswordHash,
		KeyTorznabDownloadFac:   strconv.Itoa(in.TorznabDownloadFactor),
		KeyTorznabUploadFactor:  strconv.Itoa(in.TorznabUploadFactor),
		KeyNotifyTelegramChat:   strings.TrimSpace(in.NotifyTelegramChatID),
		KeyNotifyAppriseURL:     strings.TrimRight(strings.TrimSpace(in.NotifyAppriseURL), "/"),
		KeyNotifyGotifyURL:      strings.TrimRight(strings.TrimSpace(in.NotifyGotifyURL), "/"),
		KeyNotifyNtfyURL:        strings.TrimRight(strings.TrimSpace(in.NotifyNtfyURL), "/"),
		KeyNotifyNtfyTopic:      strings.Trim(strings.TrimSpace(in.NotifyNtfyTopic), "/"),
		KeyNotifySMTPHost:       strings.TrimSpace(in.NotifySMTPHost),
		KeyNotifySMTPStartTLS:   boolString(in.NotifySMTPStartTLS),
		KeyNotifySMTPUsername:   strings.TrimSpace(in.NotifySMTPUsername),
		KeyNotifySMTPFrom:       strings.TrimSpace(in.NotifySMTPFrom),
		KeyNotifySMTPTo:         strings.TrimSpace(in.NotifySMTPTo),
		KeyNotifyScriptPath:     strings.TrimSpace(in.NotifyScriptPath),
		KeyNotifyScriptArgs:     strings.TrimSpace(in.NotifyScriptArgs),
		KeyNotifyNewReleases:    boolString(in.NotifyNewReleases),
		KeyNotifyFailures:       boolString(in.NotifyFailures),
		KeyNotifyGrabFailed:     boolString(in.NotifyGrabFailed),
		KeyNotifyGrabSuccess:    boolString(in.NotifyGrabSuccess),
		KeyNotifyCatalogUpdated: boolString(in.NotifyCatalogUpdated),
		KeyNotifyBackupFailed:   boolString(in.NotifyBackupFailed),
		KeyNotifyCooldown:       strconv.Itoa(in.NotifyCooldownMinutes),
		KeyNotifyLanguage:       normalizeLanguage(in.NotifyLanguage),
		KeyUILanguage:           strings.ToLower(strings.TrimSpace(in.UILanguage)),
		KeyAutoDisableAfter:     strconv.Itoa(in.AutoDisableAfter),
		KeyLogLevel:             strings.ToLower(strings.TrimSpace(in.LogLevel)),
		KeyAPIRateLimit:         strconv.Itoa(in.APIRateLimit),
		KeyBackupEnabled:        boolString(in.BackupEnabled),
		KeyBackupInterval:       strconv.Itoa(in.BackupIntervalHours),
		KeyMaintenanceAuto:      boolString(in.MaintenanceAuto),
		KeyMaintenanceIdle:      strconv.Itoa(in.MaintenanceIdleMinutes),
		KeyBackupKeep:           strconv.Itoa(in.BackupKeep),
		KeyTorznabLive:          boolString(in.TorznabLiveSearch),
		KeyTorznabProxyMagnets:  boolString(in.TorznabProxyMagnets),
		KeyTorznabProxyEd2k:     boolString(in.TorznabProxyEd2k),
		KeyTorznabLiveTimeout:   strconv.Itoa(in.TorznabLiveTimeout),
		KeyTorznabLiveCache:     strconv.Itoa(in.TorznabLiveCache),
		KeyTorznabLiveWait:      strconv.Itoa(in.TorznabLiveWait),
		KeyDownloadClient:       strings.ToLower(strings.TrimSpace(in.DownloadClient)),
		KeyDownloadClientURL:    strings.TrimRight(strings.TrimSpace(in.DownloadClientURL), "/"),
		KeyDownloadClientUser:   strings.TrimSpace(in.DownloadClientUser),
		KeyDownloadClientPass:   in.DownloadClientPassword,
		KeyDownloadClientCat:    strings.TrimSpace(in.DownloadClientCategory),
		KeyDownloadClientPath:   strings.TrimSpace(in.DownloadClientSavePath),
		KeyDownloadClientPause:  boolString(in.DownloadClientPaused),
		KeyHostRate:             strconv.FormatFloat(in.HostRate, 'f', -1, 64),
		KeyHostBurst:            strconv.Itoa(in.HostBurst),
		KeyBreakerThreshold:     strconv.Itoa(in.BreakerThreshold),
		KeyBreakerCooldown:      strconv.Itoa(in.BreakerCooldownSeconds),
		KeySetupDismissed:       boolString(in.SetupDismissed),
		KeySeedersTTLHours:      strconv.Itoa(in.SeedersTTLHours),
	}
	if in.FetchTorrents {
		pairs[KeyFetchTorrents] = "1"
	} else {
		pairs[KeyFetchTorrents] = "0"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for key, value := range pairs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings(key, value) VALUES(?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value); err != nil {
			return fmt.Errorf("save setting %s: %w", key, err)
		}
	}
	// The notification secrets are sealed in app_secrets, never written in
	// clear. Without a vault the legacy plaintext rows are kept, so an
	// installation with no master key still delivers what it can.
	secrets := []struct{ secret, setting, value string }{
		{AppSecretNotifyWebhook, KeyNotifyWebhook, strings.TrimSpace(in.NotifyWebhookURL)},
		{AppSecretNotifyTelegramToken, KeyNotifyTelegramToken, strings.TrimSpace(in.NotifyTelegramToken)},
		{AppSecretNotifyAppriseKey, KeyNotifyAppriseKey, strings.TrimSpace(in.NotifyAppriseKey)},
		{AppSecretNotifyDiscordURL, KeyNotifyDiscordURL, strings.TrimSpace(in.NotifyDiscordURL)},
		{AppSecretNotifySlackURL, KeyNotifySlackURL, strings.TrimSpace(in.NotifySlackURL)},
		{AppSecretNotifyGotifyToken, KeyNotifyGotifyToken, strings.TrimSpace(in.NotifyGotifyToken)},
		{AppSecretNotifyNtfyToken, KeyNotifyNtfyToken, strings.TrimSpace(in.NotifyNtfyToken)},
		{AppSecretNotifyPushoverToken, KeyNotifyPushoverToken, strings.TrimSpace(in.NotifyPushoverToken)},
		{AppSecretNotifyPushoverUser, KeyNotifyPushoverUser, strings.TrimSpace(in.NotifyPushoverUser)},
		{AppSecretNotifySMTPPassword, KeyNotifySMTPPassword, in.NotifySMTPPassword},
	}
	if v := s.vaultValue(); v != nil {
		for _, item := range secrets {
			if err := saveSealedSetting(ctx, tx, v, item.secret, item.value); err != nil {
				return err
			}
		}
		for _, item := range secrets {
			if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, item.setting); err != nil {
				return fmt.Errorf("drop plaintext setting %s: %w", item.setting, err)
			}
		}
	} else {
		for _, item := range secrets {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO settings(key, value) VALUES(?, ?)
				 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, item.setting, item.value); err != nil {
				return fmt.Errorf("save setting %s: %w", item.setting, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateSettingsCache()
	return nil
}

// saveSealedSetting seals (or removes) one settings-level secret inside an
// open transaction. An empty value removes the row.
func saveSealedSetting(ctx context.Context, tx *sql.Tx, v *vault.Vault, key, plaintext string) error {
	if plaintext == "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM app_secrets WHERE key = ?`, key); err != nil {
			return fmt.Errorf("remove app secret %q: %w", key, err)
		}
		return nil
	}
	nonce, ciphertext, err := v.Seal(plaintext)
	if err != nil {
		return fmt.Errorf("seal app secret %q: %w", key, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO app_secrets(key, nonce, ciphertext, updated_at)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			nonce = excluded.nonce,
			ciphertext = excluded.ciphertext,
			updated_at = excluded.updated_at`,
		key, nonce, ciphertext, time.Now().Unix()); err != nil {
		return fmt.Errorf("save app secret %q: %w", key, err)
	}
	return nil
}

// SetSetting writes one option, leaving the others untouched.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES(?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	if err == nil {
		s.invalidateSettingsCache()
	}
	return err
}

// EnsureAPIKey returns the Torznab key, generating one on first start.
func (s *Store) EnsureAPIKey(ctx context.Context) (string, bool, error) {
	settings, err := s.LoadSettings(ctx)
	if err != nil {
		return "", false, err
	}
	if settings.APIKey != "" {
		return settings.APIKey, false, nil
	}
	key, err := NewAPIKey()
	if err != nil {
		return "", false, err
	}
	if err := s.SetSetting(ctx, KeyAPIKey, key); err != nil {
		return "", false, err
	}
	return key, true, nil
}

// NewAPIKey returns a random 64-character hexadecimal key.
func NewAPIKey() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate api key: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func intValue(values map[string]string, key string, fallback, min, max int) int {
	raw, ok := values[key]
	if !ok {
		return fallback
	}
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || value < min || value > max {
		return fallback
	}
	return value
}

func floatValue(values map[string]string, key string, fallback, min, max float64) float64 {
	raw, ok := values[key]
	if !ok {
		return fallback
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || value < min || value > max {
		return fallback
	}
	return value
}

func boolValue(values map[string]string, key string, fallback bool) bool {
	raw, ok := values[key]
	if !ok {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "on", "yes":
		return true
	case "0", "false", "off", "no":
		return false
	default:
		return fallback
	}
}

func boolString(value bool) string {
	if value {
		return "1"
	}
	return "0"
}

// normalizeLanguage keeps a stored language code when it is one of the
// interface catalogs and clears anything else. An empty result means "no
// explicit choice", which the callers read as "follow the interface".
func normalizeLanguage(raw string) string {
	code := strings.ToLower(strings.TrimSpace(raw))
	switch code {
	case "en", "it", "de", "fr", "es", "pl", "zh":
		return code
	default:
		return ""
	}
}
