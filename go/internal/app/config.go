package app

// Everything is read once at init time; "" from a
// docker env_file counts as absent.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type Config struct {
	PORT         int64
	SERVICE_NAME string

	DATA_DIR   string
	DB_PATH    string
	VIDEOS_DIR string
	LOGS_DIR   string

	AGENT_TOKENS_RAW  string
	MASTER_TOKEN      string
	TRUSTED_PROXY_IPS string

	IG_API_VERSION string

	PUBLIC_BASE_URL string

	NTFY_BASE           string
	NTFY_TOPIC_OK       string
	NTFY_TOPIC_FAIL     string
	NTFY_TOPIC_PLATFORM string
	NTFY_TOPIC_AGENTS   string
	NTFY_TOKEN          string
	NTFY_TIMEOUT_MS     int64

	MAX_UPLOAD_BYTES int64

	CONTAINER_POLL_INTERVAL_MS int64
	CONTAINER_POLL_TIMEOUT_MS  int64

	FILE_RETENTION_HOURS int64

	STORAGE_VIDEO_BUDGET_BYTES int64
	STORAGE_DB_BUDGET_BYTES    int64
	REEL_TERMINAL_KEEP_DAYS    int64
	SNAPSHOT_FULL_DAYS         int64
	SNAPSHOT_KEEP_DAYS         int64
	SWEEP_KEEP_DAYS            int64
	ACCOUNT_SERIES_KEEP_DAYS   int64

	HISTORY_LIMIT int64

	SCHEDULER_TICK_MS                 int64
	SCHEDULE_MAX_LATE_MIN             int64
	SCHEDULER_STALL_MS                int64
	SCHEDULE_MAX_CONCURRENT_PUBLISHES int64
	TRIAL_MAX_CONCURRENT_PUBLISHES    int64
	TRIAL_MIN_FOLLOWERS               int64

	SCHEDULERS_EXTERNAL     string
	PLR_CALLBACK_TOKEN      string
	PLR_CALLBACK_TOKEN_NEXT string
	PLR_BASE_URL            string
	PLR_HTTP_TIMEOUT_MS     int64
	PLR_HEARTBEAT_MS        int64
	PLR_TICK_FALLBACK_MS    int64
	PLR_JOB_FALLBACK_MS     int64

	MAX_SCHEDULE_HORIZON_HOURS      int64
	MAX_SCHEDULED_PER_ACCOUNT       int64
	MAX_TRIAL_SCHEDULED_PER_ACCOUNT int64
	CROSSCHECK_SETTLE_MS            int64
	MAX_QUEUED_PER_ACCOUNT          int64
	STORAGE_MIN_FREE_BYTES          int64
	SHUTDOWN_GRACE_MS               int64
	MAX_INFLIGHT_UPLOADS_PER_AGENT  int64

	VAULT_BASE_URL string
	VAULT_TOKEN    string
	VAULT_FOLDER   string

	// SECRETS_BACKEND: "vault" (default) or "file". SECRETS_FILE: the JSON file of the file backend.
	SECRETS_BACKEND string
	SECRETS_FILE    string

	REFRESH_HTTP_TIMEOUT_MS int64
	VAULT_GET_TIMEOUT_MS    int64
	VAULT_WRITE_TIMEOUT_MS  int64

	REFRESH_CHECK_INTERVAL_MS int64
	REFRESH_AT_DAYS           int64
	ESCALATION_WARN_DAYS      int64
	ESCALATION_PAGE_DAYS      int64

	TOKEN_AUTOREFRESH    bool
	IG_ACCOUNTS_CACHE_MS int64
	TOKEN_SELFTEST_ARMED bool

	INSIGHTS_ENABLED          bool
	INSIGHTS_DB_PATH          string
	POLL_INTERVAL_MS          int64
	ACCOUNT_INSIGHTS          bool
	SNAPSHOT_MIN_GAP_MS       int64
	ACCOUNT_SERIES_MIN_GAP_MS int64
	PAGING_MAX_PAGES          int64
	SCOPE_REPROBE_MS          int64
	DISCONNECT_RETRY_MS       int64
	FAIL_NTFY_GAP_MS          int64
	BACKOFF_BUFFER_MS         int64
	BUC_DEFAULT_REGAIN_MIN    int64

	COMMENTS_WRITES_PER_MIN int64
	COMMENTS_READS_PER_MIN  int64
	READOPT_MIN_INTERVAL_MS int64

	// Test-only seam: set directly by tests, never populated from the environment.
	TEST_MODE                bool
	GRAPH_BASE_URL_FACEBOOK  string
	GRAPH_BASE_URL_INSTAGRAM string
	IG_REFRESH_URL           string
}

var config Config

// loadConfig reads the environment into config. Main calls it first (it used to be init(),
// which froze config at package load — the trap the tests work around); tests call it
// from TestMain.
func loadConfig() {
	dataDir := envStr("DATA_DIR", "/data")
	config = Config{
		PORT:         envIntTS("PORT", 3000),
		SERVICE_NAME: envStr("SERVICE_NAME", "reel-drop"),

		DATA_DIR:   dataDir,
		DB_PATH:    filepath.Join(dataDir, "reel-drop.db"),
		VIDEOS_DIR: filepath.Join(dataDir, "videos"),
		LOGS_DIR:   filepath.Join(dataDir, "logs"),

		AGENT_TOKENS_RAW:  envStr("AGENT_TOKENS", ""),
		MASTER_TOKEN:      envStr("MASTER_TOKEN", ""),
		TRUSTED_PROXY_IPS: envStr("TRUSTED_PROXY_IPS", ""),

		IG_API_VERSION: envStr("IG_API_VERSION", "v23.0"),

		PUBLIC_BASE_URL: envURL("PUBLIC_BASE_URL", "http://localhost:3000"),

		NTFY_BASE:           envURL("NTFY_BASE", "https://ntfy.sh"),
		NTFY_TOPIC_OK:       envStr("NTFY_TOPIC_OK", ""),
		NTFY_TOPIC_FAIL:     envStr("NTFY_TOPIC_FAIL", ""),
		NTFY_TOPIC_PLATFORM: envStr("NTFY_TOPIC_PLATFORM", ""),
		NTFY_TOPIC_AGENTS:   envStr("NTFY_AGENTS", ""),
		NTFY_TOKEN:          envStr("NTFY_TOKEN", ""),
		NTFY_TIMEOUT_MS:     envIntTS("NTFY_TIMEOUT_MS", 10_000),

		MAX_UPLOAD_BYTES: envIntTS("MAX_UPLOAD_BYTES", 300*1024*1024),

		CONTAINER_POLL_INTERVAL_MS: envIntTS("CONTAINER_POLL_INTERVAL_MS", 5_000),
		CONTAINER_POLL_TIMEOUT_MS:  envIntTS("CONTAINER_POLL_TIMEOUT_MS", 10*60_000),

		FILE_RETENTION_HOURS: envIntTS("FILE_RETENTION_HOURS", 24),

		STORAGE_VIDEO_BUDGET_BYTES: envIntTS("STORAGE_VIDEO_BUDGET_BYTES", 5_500_000_000),
		STORAGE_DB_BUDGET_BYTES:    envIntTS("STORAGE_DB_BUDGET_BYTES", 500_000_000),
		REEL_TERMINAL_KEEP_DAYS:    envIntTS("REEL_TERMINAL_KEEP_DAYS", 15),
		SNAPSHOT_FULL_DAYS:         envIntTS("SNAPSHOT_FULL_DAYS", 14),
		SNAPSHOT_KEEP_DAYS:         envIntTS("SNAPSHOT_KEEP_DAYS", 90),
		SWEEP_KEEP_DAYS:            envIntTS("SWEEP_KEEP_DAYS", 14),
		ACCOUNT_SERIES_KEEP_DAYS:   envIntTS("ACCOUNT_SERIES_KEEP_DAYS", 90),

		HISTORY_LIMIT: envIntTS("HISTORY_LIMIT", 50),

		SCHEDULER_TICK_MS:                 envIntTS("SCHEDULER_TICK_MS", 15_000),
		SCHEDULE_MAX_LATE_MIN:             envIntTS("SCHEDULE_MAX_LATE_MIN", 60),
		SCHEDULER_STALL_MS:                envIntTS("SCHEDULER_STALL_MS", 180_000),
		SCHEDULE_MAX_CONCURRENT_PUBLISHES: envIntTS("SCHEDULE_MAX_CONCURRENT_PUBLISHES", 2),
		TRIAL_MAX_CONCURRENT_PUBLISHES:    envIntTS("TRIAL_MAX_CONCURRENT_PUBLISHES", 2),
		TRIAL_MIN_FOLLOWERS:               envStrictInt("TRIAL_MIN_FOLLOWERS", 200),

		SCHEDULERS_EXTERNAL:     envStr("SCHEDULERS_EXTERNAL", ""),
		PLR_CALLBACK_TOKEN:      envStr("PLR_CALLBACK_TOKEN", ""),
		PLR_CALLBACK_TOKEN_NEXT: envStr("PLR_CALLBACK_TOKEN_NEXT", ""),
		PLR_BASE_URL:            envStr("PLR_BASE_URL", ""),
		PLR_HTTP_TIMEOUT_MS:     envIntTS("PLR_HTTP_TIMEOUT_MS", 5_000),
		PLR_HEARTBEAT_MS:        envIntTS("PLR_HEARTBEAT_MS", 30_000),
		PLR_TICK_FALLBACK_MS:    envIntTS("PLR_TICK_FALLBACK_MS", 90_000),
		PLR_JOB_FALLBACK_MS:     envIntTS("PLR_JOB_FALLBACK_MS", 7_200_000),

		MAX_SCHEDULE_HORIZON_HOURS:      envIntTS("MAX_SCHEDULE_HORIZON_HOURS", 24),
		MAX_SCHEDULED_PER_ACCOUNT:       envIntTS("MAX_SCHEDULED_PER_ACCOUNT", 4),
		MAX_TRIAL_SCHEDULED_PER_ACCOUNT: envIntTS("MAX_TRIAL_SCHEDULED_PER_ACCOUNT", 4),
		CROSSCHECK_SETTLE_MS:            envIntTS("CROSSCHECK_SETTLE_MS", 600_000),
		MAX_QUEUED_PER_ACCOUNT:          envIntTS("MAX_QUEUED_PER_ACCOUNT", 4),
		STORAGE_MIN_FREE_BYTES:          envIntTS("STORAGE_MIN_FREE_BYTES", 1_000_000_000),
		SHUTDOWN_GRACE_MS:               envIntTS("SHUTDOWN_GRACE_MS", 8_000),
		MAX_INFLIGHT_UPLOADS_PER_AGENT:  envIntTS("MAX_INFLIGHT_UPLOADS_PER_AGENT", 2),

		VAULT_BASE_URL: envURL("VAULT_BASE_URL", "http://localhost:8000"),
		VAULT_TOKEN:    envStr("VAULT_TOKEN", ""),
		VAULT_FOLDER:   envStr("VAULT_FOLDER", "reel-drop"),

		SECRETS_BACKEND: strings.ToLower(envStr("SECRETS_BACKEND", "vault")),
		SECRETS_FILE:    envStr("SECRETS_FILE", filepath.Join(dataDir, "secrets.json")),

		REFRESH_HTTP_TIMEOUT_MS: envIntTS("REFRESH_HTTP_TIMEOUT_MS", 10_000),
		VAULT_GET_TIMEOUT_MS:    envIntTS("VAULT_GET_TIMEOUT_MS", 2_000),
		VAULT_WRITE_TIMEOUT_MS:  envIntTS("VAULT_WRITE_TIMEOUT_MS", 5_000),

		REFRESH_CHECK_INTERVAL_MS: envIntTS("REFRESH_CHECK_INTERVAL_MS", 3_600_000),
		REFRESH_AT_DAYS:           envIntTS("REFRESH_AT_DAYS", 30),
		ESCALATION_WARN_DAYS:      envIntTS("ESCALATION_WARN_DAYS", 45),
		ESCALATION_PAGE_DAYS:      envIntTS("ESCALATION_PAGE_DAYS", 55),

		TOKEN_AUTOREFRESH:    !strings.EqualFold(envStr("REEL_DROP_TOKEN_AUTOREFRESH", "on"), "off"),
		IG_ACCOUNTS_CACHE_MS: envIntTS("IG_ACCOUNTS_CACHE_MS", 60_000),
		TOKEN_SELFTEST_ARMED: envStr("REEL_DROP_TOKEN_SELFTEST_ARMED", "") != "",

		INSIGHTS_ENABLED:          !strings.EqualFold(envStr("INSIGHTS_ENABLED", "on"), "off"),
		INSIGHTS_DB_PATH:          filepath.Join(dataDir, "insights.db"),
		POLL_INTERVAL_MS:          envIntTS("POLL_INTERVAL_MS", 900_000),
		ACCOUNT_INSIGHTS:          strings.EqualFold(envStr("IG_ACCOUNT_INSIGHTS", "off"), "on"),
		SNAPSHOT_MIN_GAP_MS:       envIntTS("SNAPSHOT_MIN_GAP_MS", 6*3_600_000),
		ACCOUNT_SERIES_MIN_GAP_MS: envIntTS("ACCOUNT_SERIES_MIN_GAP_MS", 86_400_000),
		PAGING_MAX_PAGES:          envIntTS("PAGING_MAX_PAGES", 20),
		SCOPE_REPROBE_MS:          envIntTS("SCOPE_REPROBE_MS", 6*3_600_000),
		DISCONNECT_RETRY_MS:       envIntTS("DISCONNECT_RETRY_MS", 3_600_000),
		FAIL_NTFY_GAP_MS:          envIntTS("FAIL_NTFY_GAP_MS", 3_600_000),
		BACKOFF_BUFFER_MS:         envIntTS("BACKOFF_BUFFER_MS", 15*60_000),
		BUC_DEFAULT_REGAIN_MIN:    envIntTS("BUC_DEFAULT_REGAIN_MIN", 60),

		COMMENTS_WRITES_PER_MIN: envIntTS("COMMENTS_WRITES_PER_MIN", 30),
		COMMENTS_READS_PER_MIN:  envIntTS("COMMENTS_READS_PER_MIN", 120),
		READOPT_MIN_INTERVAL_MS: envIntTS("READOPT_MIN_INTERVAL_MS", 3_600_000),
	}
}

var labelControlRe = regexp.MustCompile("[\x00-\x1f\x7f]")

// parseAgentTokens: parse + validate AGENT_TOKENS (the one-time import source).
func parseAgentTokens() (map[string]string, error) {
	raw := config.AGENT_TOKENS_RAW
	if raw == "" {
		return map[string]string{}, nil
	}
	var anyParsed any
	if err := json.Unmarshal([]byte(raw), &anyParsed); err != nil {
		return nil, errors.New(`AGENT_TOKENS is not valid JSON. Expected {"label":"token"}.`)
	}
	parsed, isObject := anyParsed.(map[string]any)
	if !isObject {
		return nil, errors.New("AGENT_TOKENS must be a JSON object of {label: token}")
	}
	out := map[string]string{}
	seen := map[string]bool{}
	for label, v := range parsed {
		if labelControlRe.MatchString(label) || utf16Len(label) > 64 {
			return nil, fmt.Errorf("AGENT_TOKENS label %q must be <=64 printable characters", labelControlRe.ReplaceAllString(label, "?"))
		}
		if strings.TrimSpace(label) == "" {
			return nil, errors.New("AGENT_TOKENS has an empty label — labels attribute uploads, so they must be non-empty")
		}
		token, ok := v.(string)
		if !ok || utf16Len(token) < 32 {
			return nil, fmt.Errorf("AGENT_TOKENS[%q] must be a string of at least 32 characters", label)
		}
		if label == "admin" || label == "master" || label == "none" {
			return nil, fmt.Errorf("AGENT_TOKENS label %q is reserved (master = MASTER_TOKEN, admin = the retired admin token's uploads, none = the \"no uploader\" filter on GET /api/reels)", label)
		}
		if seen[token] {
			return nil, errors.New("AGENT_TOKENS maps more than one label to the same token value — every agent needs its own token, or attribution silently picks the first matching label")
		}
		seen[token] = true
		out[label] = token
	}
	return out, nil
}

func assertConfig() error {
	if config.MASTER_TOKEN == "" {
		return errors.New("Refusing to start: MASTER_TOKEN is missing. Add REEL_DROP_MASTER_TOKEN to the secrets manager and redeploy (it is the only operator token and the only way to create agent tokens)")
	}
	if len(config.MASTER_TOKEN) < 8 {
		return errors.New("Refusing to start: MASTER_TOKEN must be at least 8 characters")
	}
	if config.POLL_INTERVAL_MS < 60_000 {
		return errors.New("Refusing to start: POLL_INTERVAL_MS must be at least 60000 (1 minute)")
	}
	if config.COMMENTS_READS_PER_MIN < 1 {
		return errors.New("Refusing to start: COMMENTS_READS_PER_MIN must be at least 1")
	}
	if config.COMMENTS_WRITES_PER_MIN < 1 {
		return errors.New("Refusing to start: COMMENTS_WRITES_PER_MIN must be at least 1")
	}
	if config.READOPT_MIN_INTERVAL_MS < 60_000 {
		return errors.New("Refusing to start: READOPT_MIN_INTERVAL_MS must be at least 60000")
	}
	if config.STORAGE_VIDEO_BUDGET_BYTES < config.MAX_UPLOAD_BYTES {
		return errors.New("Refusing to start: STORAGE_VIDEO_BUDGET_BYTES must be at least MAX_UPLOAD_BYTES")
	}
	if config.MAX_SCHEDULE_HORIZON_HOURS < 1 || config.MAX_SCHEDULE_HORIZON_HOURS > 720 {
		return errors.New("Refusing to start: MAX_SCHEDULE_HORIZON_HOURS must be 1-720")
	}
	if config.MAX_SCHEDULED_PER_ACCOUNT < 1 || config.MAX_SCHEDULED_PER_ACCOUNT > 100 {
		return errors.New("Refusing to start: MAX_SCHEDULED_PER_ACCOUNT must be 1-100")
	}
	if config.MAX_TRIAL_SCHEDULED_PER_ACCOUNT < 1 || config.MAX_TRIAL_SCHEDULED_PER_ACCOUNT > 100 {
		return errors.New("Refusing to start: MAX_TRIAL_SCHEDULED_PER_ACCOUNT must be 1-100")
	}
	if config.TRIAL_MAX_CONCURRENT_PUBLISHES < 1 {
		return errors.New("Refusing to start: TRIAL_MAX_CONCURRENT_PUBLISHES must be at least 1")
	}
	if config.TRIAL_MIN_FOLLOWERS < 1 || config.TRIAL_MIN_FOLLOWERS > 1_000_000 {
		return errors.New("Refusing to start: TRIAL_MIN_FOLLOWERS must be an integer 1-1000000")
	}
	if config.MAX_INFLIGHT_UPLOADS_PER_AGENT < 1 || config.MAX_INFLIGHT_UPLOADS_PER_AGENT > 20 {
		return errors.New("Refusing to start: MAX_INFLIGHT_UPLOADS_PER_AGENT must be 1-20")
	}
	if config.MAX_QUEUED_PER_ACCOUNT < 1 || config.MAX_QUEUED_PER_ACCOUNT > 50 {
		return errors.New("Refusing to start: MAX_QUEUED_PER_ACCOUNT must be 1-50")
	}
	if _, invalid := parseIPList(config.TRUSTED_PROXY_IPS); len(invalid) > 0 {
		return fmt.Errorf("Refusing to start: TRUSTED_PROXY_IPS has invalid entries: %s", strings.Join(invalid, ", "))
	}
	if config.STORAGE_MIN_FREE_BYTES < 0 {
		return errors.New("Refusing to start: STORAGE_MIN_FREE_BYTES must be at least 0")
	}
	if config.SHUTDOWN_GRACE_MS < 0 || config.SHUTDOWN_GRACE_MS > 60_000 {
		return errors.New("Refusing to start: SHUTDOWN_GRACE_MS must be 0-60000")
	}
	if config.CROSSCHECK_SETTLE_MS < 60_000 {
		return errors.New("Refusing to start: CROSSCHECK_SETTLE_MS must be at least 60000")
	}
	if config.STORAGE_DB_BUDGET_BYTES < 50_000_000 {
		return errors.New("Refusing to start: STORAGE_DB_BUDGET_BYTES must be at least 50000000")
	}
	if config.REEL_TERMINAL_KEEP_DAYS < 1 || config.REEL_TERMINAL_KEEP_DAYS > 365 {
		return errors.New("Refusing to start: REEL_TERMINAL_KEEP_DAYS must be 1-365")
	}
	if config.SNAPSHOT_FULL_DAYS < 1 || config.SNAPSHOT_FULL_DAYS >= config.SNAPSHOT_KEEP_DAYS {
		return errors.New("Refusing to start: need 1 <= SNAPSHOT_FULL_DAYS < SNAPSHOT_KEEP_DAYS")
	}
	if config.SWEEP_KEEP_DAYS < 1 || config.ACCOUNT_SERIES_KEEP_DAYS < 1 {
		return errors.New("Refusing to start: SWEEP_KEEP_DAYS and ACCOUNT_SERIES_KEEP_DAYS must be at least 1")
	}
	if _, invalid := parseExternal(config.SCHEDULERS_EXTERNAL); len(invalid) > 0 {
		return fmt.Errorf("Refusing to start: SCHEDULERS_EXTERNAL has unknown names: %s (use publish, refresh, insights, storage or all)", strings.Join(invalid, ", "))
	}
	// PLR token problems log, never throw.
	for _, p := range plrConfigProblems() {
		logError("[config] %s", p)
	}
	if config.PLR_JOB_FALLBACK_MS != 0 && (config.PLR_JOB_FALLBACK_MS < 3_600_000 || config.PLR_JOB_FALLBACK_MS > 86_400_000) {
		return errors.New("Refusing to start: PLR_JOB_FALLBACK_MS must be 0 or 3600000-86400000")
	}
	if config.PLR_BASE_URL == "" {
		if config.SCHEDULERS_EXTERNAL != "" {
			return errors.New("Refusing to start: SCHEDULERS_EXTERNAL needs PLR_BASE_URL (an http(s) origin, e.g. http://scheduler:3000)")
		}
	} else if ok, _ := regexp.MatchString(`(?i)^https?://[^/\s]+/?$`, config.PLR_BASE_URL); !ok {
		return errors.New("Refusing to start: PLR_BASE_URL must be an http(s) origin, e.g. http://scheduler:3000")
	}
	if config.PLR_TICK_FALLBACK_MS != 0 && (config.PLR_TICK_FALLBACK_MS < 30_000 || config.PLR_TICK_FALLBACK_MS > 600_000) {
		return errors.New("Refusing to start: PLR_TICK_FALLBACK_MS must be 0 or 30000-600000")
	}
	if config.PLR_HEARTBEAT_MS < 5_000 || config.PLR_HEARTBEAT_MS > 60_000 {
		return errors.New("Refusing to start: PLR_HEARTBEAT_MS must be 5000-60000")
	}
	if config.PLR_HTTP_TIMEOUT_MS < 1_000 || config.PLR_HTTP_TIMEOUT_MS > 30_000 {
		return errors.New("Refusing to start: PLR_HTTP_TIMEOUT_MS must be 1000-30000")
	}
	switch config.SECRETS_BACKEND {
	case "", "vault", "file":
	default:
		return errors.New("Refusing to start: SECRETS_BACKEND must be vault or file")
	}
	if config.SECRETS_BACKEND == "file" {
		if config.SECRETS_FILE == "" {
			return errors.New("Refusing to start: SECRETS_FILE is required when SECRETS_BACKEND=file")
		}
		if fi, err := os.Stat(config.SECRETS_FILE); err == nil && fi.IsDir() {
			return errors.New("Refusing to start: SECRETS_FILE must be a file path, not a directory")
		}
	}
	if secretsBackendIsVault() && config.VAULT_TOKEN == "" {
		return errors.New("Refusing to start: VAULT_TOKEN is missing — the account manifest and every IG token live in the vault. Add REEL_DROP_VAULT_TOKEN to the secrets manager and redeploy")
	}
	return nil
}

// secretsBackendIsVault: the HTTP vault is the secret store (the default; a zero Config in tests too).
func secretsBackendIsVault() bool {
	return config.SECRETS_BACKEND == "" || config.SECRETS_BACKEND == "vault"
}

// selfTestArmed: the vault self-test needs the vault's own token key, so it is vault-only.
// Every read of the flag goes through this, or an armed flag on the file backend would leave
// VaultOk false forever and skip every refresh.
func selfTestArmed() bool {
	return config.TOKEN_SELFTEST_ARMED && secretsBackendIsVault()
}
