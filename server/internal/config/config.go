package config

import (
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/viper"
)

type Config struct {
	Server      ServerConfig      `mapstructure:"server"`
	AdminServer AdminServerConfig `mapstructure:"admin_server"`
	ClickHouse  ClickHouseConfig  `mapstructure:"clickhouse"`
	Auth        AuthConfig        `mapstructure:"auth"`
	RateLimit   RateLimitConfig   `mapstructure:"ratelimit"`
	Alert       AlertConfig       `mapstructure:"alert"`
	Ops         OpsConfig         `mapstructure:"ops"`
	S3          S3Config          `mapstructure:"s3"`
	// SessionFiles: uploaded AiTelemetry session directories of dev builds (APM-13).
	SessionFiles SessionFilesConfig `mapstructure:"session_files"`
	// ReleaseConfigURL is ozx_release's publishing history (its data.json),
	// from which the admin API shows the switches and values a client had
	// (APM-29). Read on demand, not stored. Empty: off. Environment:
	// OZX_RELEASE_CONFIG_URL.
	ReleaseConfigURL string `mapstructure:"release_config_url"`
}

// S3Config locates the object store of the session files (APM-13): an
// S3-compatible bucket (SeaweedFS on n192), path-style, SigV4. Session files
// are disabled while Endpoint, Bucket or a key is empty. The keys are
// secrets: never logged. Environment: OZX_S3_ENDPOINT, OZX_S3_BUCKET,
// OZX_S3_REGION, OZX_S3_ACCESS_KEY, OZX_S3_SECRET_KEY, OZX_S3_PREFIX.
type S3Config struct {
	Endpoint  string `mapstructure:"endpoint"`
	Bucket    string `mapstructure:"bucket"`
	Region    string `mapstructure:"region"`
	AccessKey string `mapstructure:"access_key"`
	SecretKey string `mapstructure:"secret_key"`
	// Prefix of every key the server writes (default "session-files/"), so
	// the bucket can be shared and the cleaner never touches other keys.
	Prefix string `mapstructure:"prefix"`
}

// Configured reports whether the bucket and credentials are set.
func (c S3Config) Configured() bool {
	return c.Endpoint != "" && c.Bucket != "" && c.AccessKey != "" && c.SecretKey != ""
}

// SessionFilesConfig configures the session file upload and retrieval
// (APM-13). Environment: OZX_SESSION_FILES_<KEY> (e.g.
// OZX_SESSION_FILES_RETENTION_DAYS) except the admin token.
type SessionFilesConfig struct {
	// UploadKey: the SDK must send it (X-Apm-Upload-Key;
	// ApmConfig.SessionFilesUploadKey, set only in development builds).
	// Uploads are refused while it is empty. Environment:
	// OZX_SESSION_FILES_UPLOAD_KEY. A secret: never logged.
	UploadKey string `mapstructure:"upload_key"`
	// AdminToken protects the list, link and download endpoints of the
	// admin API (Authorization: Bearer); they answer 403 while it is empty.
	// Environment: OZX_ADMIN_SESSIONFILES_TOKEN. A secret: never logged.
	AdminToken string `mapstructure:"admin_token"`
	// RetentionDays: a recording is deleted (object and index row) this many
	// days after its upload started. Default 30.
	RetentionDays int `mapstructure:"retention_days"`
	// IncompleteDays: the parts of an upload never committed are deleted
	// after this many days (the device then starts it again). Default 7.
	IncompleteDays int `mapstructure:"incomplete_days"`
	// MaxArchiveBytes bounds one recording's archive. Default 512 MiB.
	MaxArchiveBytes int64 `mapstructure:"max_archive_bytes"`
	// MaxUploadsPerDevicePerDay / MaxBytesPerDevicePerDay: uploads one
	// device starts in 24 hours (429 beyond). Defaults 100 and 4 GiB.
	MaxUploadsPerDevicePerDay int   `mapstructure:"max_uploads_per_device_per_day"`
	MaxBytesPerDevicePerDay   int64 `mapstructure:"max_bytes_per_device_per_day"`
	// MaxOpenUploadsPerDevice: uploads of one device started but not
	// committed (within IncompleteDays). Default 4.
	MaxOpenUploadsPerDevice int `mapstructure:"max_open_uploads_per_device"`
	// CleanerInterval between two runs of the expiry cleaner. Default 1h; 0
	// or negative disables it in this process.
	CleanerInterval time.Duration `mapstructure:"cleaner_interval"`
}

// sessionFilesDefaults are the session_files.* defaults; each key is also
// bound to OZX_SESSION_FILES_<KEY>.
var sessionFilesDefaults = map[string]interface{}{
	"retention_days":                 30,
	"incomplete_days":                7,
	"max_archive_bytes":              int64(512 << 20),
	"max_uploads_per_device_per_day": 100,
	"max_bytes_per_device_per_day":   int64(4 << 30),
	"max_open_uploads_per_device":    4,
	"cleaner_interval":               "1h",
	"upload_key":                     "",
}

// OpsConfig configures the operations data channel (APM-12): what ingest
// copies from an ops event into ops_events.
type OpsConfig struct {
	// ContextKeys is the whitelist of game context keys (ApmClient.SetContext)
	// stored with an ops event (ops_events.ctx); every other key is dropped at
	// ingest. nil (not configured): DefaultOpsContextKeys; an empty list
	// stores none. Environment: OZX_OPS_CONTEXT_KEYS, comma separated.
	ContextKeys []string `mapstructure:"context_keys"`
	// CountryHeader names a request header that a trusted proxy or CDN in
	// front of the ingest server sets to the client's ISO 3166-1 alpha-2
	// country (Cloudflare: CF-IPCountry). When it is set and the request
	// carries a valid code, it wins over the country the SDK sent (the
	// device's region setting). Empty: not used. The IP address itself is
	// never stored. Environment: OZX_OPS_COUNTRY_HEADER.
	CountryHeader string `mapstructure:"country_header"`
	// Now replaces the ingest server's clock (the receive time of ops events)
	// in tests. Not configurable.
	Now func() time.Time `mapstructure:"-"`
}

// DefaultOpsContextKeys are the game context keys an ops event keeps when
// ops.context_keys is not configured: the run and its place in the game
// (runId, chapter, levelId, room, roomId) and the revives used in the run
// (revivesUsed), by which ad events are analysed (OZX-1280). Nothing else of
// the context (seeds, commits, data packs, counts) is operations data.
var DefaultOpsContextKeys = []string{"runId", "chapter", "levelId", "room", "roomId", "revivesUsed"}

// OpsContextKeys returns the configured whitelist, or the defaults when none
// is configured.
func (c OpsConfig) OpsContextKeys() []string {
	if c.ContextKeys == nil {
		return DefaultOpsContextKeys
	}
	return c.ContextKeys
}

type ServerConfig struct {
	Enabled      bool          `mapstructure:"enabled"`
	Host         string        `mapstructure:"host"`
	Port         int           `mapstructure:"port"`
	ReadTimeout  time.Duration `mapstructure:"read_timeout"`
	WriteTimeout time.Duration `mapstructure:"write_timeout"`
}

type AdminServerConfig struct {
	Enabled        bool          `mapstructure:"enabled"`
	Host           string        `mapstructure:"host"`
	Port           int           `mapstructure:"port"`
	ReadTimeout    time.Duration `mapstructure:"read_timeout"`
	WriteTimeout   time.Duration `mapstructure:"write_timeout"`
	AllowedOrigins []string      `mapstructure:"allowed_origins"`
	// PrivacyToken enables the privacy deletion endpoints (APM-14): they
	// require "Authorization: Bearer <token>" and are disabled while it is
	// empty. Environment: OZX_ADMIN_PRIVACY_TOKEN. Never logged.
	PrivacyToken string `mapstructure:"privacy_token"`
	// AlertToken enables POST /api/alerts/test (APM-8), which makes the
	// alert evaluator post a test message to the webhook: "Authorization:
	// Bearer <token>"; disabled while empty. Environment:
	// OZX_ADMIN_ALERT_TOKEN. Never logged.
	AlertToken string `mapstructure:"alert_token"`
	// SymbolsToken enables the symbol upload endpoints (APM-7, cmd/apmsym):
	// they require "Authorization: Bearer <token>" and are disabled while it
	// is empty. Environment: OZX_SYMBOLS_UPLOAD_TOKEN. Never logged.
	SymbolsToken string `mapstructure:"symbols_token"`
	// OpsToken enables the operations data imports (APM-12: daily exchange
	// rates and ad network reports, POST /api/ops/import/fx-rates and
	// /api/ops/import/ad-report): they require "Authorization: Bearer
	// <token>" and are disabled while it is empty. Environment:
	// OZX_ADMIN_OPS_TOKEN. Never logged.
	OpsToken string `mapstructure:"ops_token"`
}

type ClickHouseConfig struct {
	Host     string `mapstructure:"host"`
	Port     int    `mapstructure:"port"`
	Database string `mapstructure:"database"`
	Username string `mapstructure:"username"`
	Password string `mapstructure:"password"`
	// AsyncInsert sends ingest inserts with async_insert=1 and
	// wait_for_async_insert=1 so concurrent requests share parts.
	// Off by default; see storage/insert.go for measurements.
	AsyncInsert bool `mapstructure:"async_insert"`
}

type AuthConfig struct {
	Enabled bool              `mapstructure:"enabled"`
	AppKeys map[string]string `mapstructure:"app_keys"` // app_key -> app_name
}

type RateLimitConfig struct {
	Enabled        bool `mapstructure:"enabled"`
	RequestsPerMin int  `mapstructure:"requests_per_min"`
}

// AlertConfig configures the alert evaluator (APM-8). Every key can be set
// by an environment variable OZX_ALERT_<KEY> (e.g. OZX_ALERT_ENABLED,
// OZX_ALERT_WEBHOOK_URL). Off by default; it must run in one process only
// (RELEASE.md, APM-8), although two running at once send each alert once.
type AlertConfig struct {
	Enabled bool `mapstructure:"enabled"`
	// WebhookURL receives the alerts (POST, JSON). A secret: never logged.
	WebhookURL string `mapstructure:"webhook_url"`
	// WebhookFormat: generic (the documented JSON with a "text" field),
	// slack ({"text"}) or feishu ({"msg_type":"text","content":{"text"}}).
	WebhookFormat string `mapstructure:"webhook_format"`
	// AdminBaseURL is the admin UI's address, for links in alerts
	// (e.g. https://apm-admin.local.playquota.com). Empty: no links.
	AdminBaseURL string `mapstructure:"admin_base_url"`
	// Interval between evaluations.
	Interval time.Duration `mapstructure:"interval"`
	// IncludeDevBuilds: also alert on dev and editor builds (off: release
	// builds and events without a build type).
	IncludeDevBuilds bool `mapstructure:"include_dev_builds"`

	// New issues: at most NewIssueMaxPerCycle individual alerts per
	// evaluation and NewIssueMaxPerHour per hour, the rest in one digest per
	// 15 minutes. NewIssueWindow is how far back each
	// evaluation looks for rows (by event time); every SweepInterval the
	// whole retention is searched instead (late uploads).
	NewIssueMaxPerCycle int           `mapstructure:"new_issue_max_per_cycle"`
	NewIssueMaxPerHour  int           `mapstructure:"new_issue_max_per_hour"`
	NewIssueWindow      time.Duration `mapstructure:"new_issue_window"`
	SweepInterval       time.Duration `mapstructure:"sweep_interval"`

	// Crash rate spike: crashed sessions / sessions of a version over
	// CrashRateWindow, checked every CrashRateCheckInterval, against all
	// versions over the CrashRateBaselineWindow before it.
	CrashRateWindow         time.Duration `mapstructure:"crash_rate_window"`
	CrashRateBaselineWindow time.Duration `mapstructure:"crash_rate_baseline_window"`
	CrashRateCheckInterval  time.Duration `mapstructure:"crash_rate_check_interval"`
	CrashRateMinSessions    int64         `mapstructure:"crash_rate_min_sessions"`
	CrashRateMinCrashed     int64         `mapstructure:"crash_rate_min_crashed_sessions"`
	CrashRateMinRate        float64       `mapstructure:"crash_rate_min_rate"`
	CrashRateFactor         float64       `mapstructure:"crash_rate_factor"`
	CrashRateCooldown       time.Duration `mapstructure:"crash_rate_cooldown"`

	// Startup P95 regression: the newest version against the previous one,
	// over StartupWindow, checked every StartupCheckInterval.
	StartupEnabled       bool          `mapstructure:"startup_enabled"`
	StartupWindow        time.Duration `mapstructure:"startup_window"`
	StartupCheckInterval time.Duration `mapstructure:"startup_check_interval"`
	StartupMinSamples    int64         `mapstructure:"startup_min_samples"`
	StartupIncrease      float64       `mapstructure:"startup_increase"`
	StartupMinDeltaMs    float64       `mapstructure:"startup_min_delta_ms"`
}

// alertDefaults are the alert.* defaults; each key is also bound to the
// environment variable OZX_ALERT_<KEY>.
var alertDefaults = map[string]interface{}{
	"enabled":                         false,
	"webhook_url":                     "",
	"webhook_format":                  "generic",
	"admin_base_url":                  "",
	"interval":                        "60s",
	"include_dev_builds":              false,
	"new_issue_max_per_cycle":         10,
	"new_issue_max_per_hour":          30,
	"new_issue_window":                "26h",
	"sweep_interval":                  "6h",
	"crash_rate_window":               "1h",
	"crash_rate_baseline_window":      "24h",
	"crash_rate_check_interval":       "5m",
	"crash_rate_min_sessions":         50,
	"crash_rate_min_crashed_sessions": 5,
	"crash_rate_min_rate":             0.005,
	"crash_rate_factor":               2.0,
	"crash_rate_cooldown":             "6h",
	"startup_enabled":                 true,
	"startup_window":                  "168h",
	"startup_check_interval":          "1h",
	"startup_min_samples":             100,
	"startup_increase":                0.2,
	"startup_min_delta_ms":            100,
}

func Load() (*Config, error) {
	viper.SetConfigName("config")
	viper.SetConfigType("yaml")
	viper.AddConfigPath(".")
	viper.AddConfigPath("./config")
	viper.AddConfigPath("/etc/ozx-apm/")

	// Set defaults
	viper.SetDefault("server.enabled", true)
	viper.SetDefault("server.host", "0.0.0.0")
	viper.SetDefault("server.port", 8080)
	viper.SetDefault("server.read_timeout", "30s")
	viper.SetDefault("server.write_timeout", "30s")

	viper.SetDefault("admin_server.enabled", true)
	viper.SetDefault("admin_server.host", "0.0.0.0")
	viper.SetDefault("admin_server.port", 8081)
	viper.SetDefault("admin_server.read_timeout", "30s")
	viper.SetDefault("admin_server.write_timeout", "30s")
	viper.SetDefault("admin_server.allowed_origins", []string{"*"})
	viper.SetDefault("admin_server.privacy_token", "")
	_ = viper.BindEnv("admin_server.privacy_token", "OZX_ADMIN_PRIVACY_TOKEN")
	viper.SetDefault("admin_server.alert_token", "")
	_ = viper.BindEnv("admin_server.alert_token", "OZX_ADMIN_ALERT_TOKEN")
	viper.SetDefault("admin_server.symbols_token", "")
	_ = viper.BindEnv("admin_server.symbols_token", "OZX_SYMBOLS_UPLOAD_TOKEN")
	viper.SetDefault("admin_server.ops_token", "")
	_ = viper.BindEnv("admin_server.ops_token", "OZX_ADMIN_OPS_TOKEN")

	viper.SetDefault("release_config_url", "")
	_ = viper.BindEnv("release_config_url", "OZX_RELEASE_CONFIG_URL")

	viper.SetDefault("ops.context_keys", DefaultOpsContextKeys)
	_ = viper.BindEnv("ops.context_keys", "OZX_OPS_CONTEXT_KEYS")
	viper.SetDefault("ops.country_header", "")
	_ = viper.BindEnv("ops.country_header", "OZX_OPS_COUNTRY_HEADER")

	for key, value := range sessionFilesDefaults {
		viper.SetDefault("session_files."+key, value)
		_ = viper.BindEnv("session_files."+key, "OZX_SESSION_FILES_"+strings.ToUpper(key))
	}
	viper.SetDefault("session_files.admin_token", "")
	_ = viper.BindEnv("session_files.admin_token", "OZX_ADMIN_SESSIONFILES_TOKEN")
	for _, key := range []string{"endpoint", "bucket", "region", "access_key", "secret_key", "prefix"} {
		def := ""
		switch key {
		case "region":
			def = "us-east-1"
		case "prefix":
			def = "session-files/"
		}
		viper.SetDefault("s3."+key, def)
		_ = viper.BindEnv("s3."+key, "OZX_S3_"+strings.ToUpper(key))
	}

	viper.SetDefault("clickhouse.host", "localhost")
	viper.SetDefault("clickhouse.port", 9000)
	viper.SetDefault("clickhouse.database", "ozx_apm")
	viper.SetDefault("clickhouse.username", "default")
	viper.SetDefault("clickhouse.password", "")
	viper.SetDefault("clickhouse.async_insert", false)

	viper.SetDefault("auth.enabled", false)
	viper.SetDefault("ratelimit.enabled", true)
	viper.SetDefault("ratelimit.requests_per_min", 1000)
	for key, value := range alertDefaults {
		viper.SetDefault("alert."+key, value)
		_ = viper.BindEnv("alert."+key, "OZX_ALERT_"+strings.ToUpper(key))
	}

	// Read environment variables
	viper.AutomaticEnv()
	viper.SetEnvPrefix("OZX")

	// Try to read config file (not required)
	_ = viper.ReadInConfig()

	var cfg Config
	if err := viper.Unmarshal(&cfg); err != nil {
		return nil, err
	}

	// Override ClickHouse config if DATABASE_URL is set
	if dbURL := os.Getenv("DATABASE_URL"); dbURL != "" {
		if err := parseClickHouseURL(dbURL, &cfg.ClickHouse); err != nil {
			return nil, err
		}
	}

	return &cfg, nil
}

// parseClickHouseURL parses a ClickHouse connection URL and populates the config.
// Supported formats:
//   - clickhouse://user:password@host:port/database
//   - clickhouse://host:port/database
//   - host:port (legacy format)
func parseClickHouseURL(rawURL string, cfg *ClickHouseConfig) error {
	// Handle legacy format: host:port
	if !strings.Contains(rawURL, "://") {
		parts := strings.Split(rawURL, ":")
		if len(parts) == 2 {
			cfg.Host = parts[0]
			if port, err := strconv.Atoi(parts[1]); err == nil {
				cfg.Port = port
			}
		}
		return nil
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}

	// Host and port
	cfg.Host = u.Hostname()
	if portStr := u.Port(); portStr != "" {
		if port, err := strconv.Atoi(portStr); err == nil {
			cfg.Port = port
		}
	}

	// Username and password
	if u.User != nil {
		cfg.Username = u.User.Username()
		if password, ok := u.User.Password(); ok {
			cfg.Password = password
		}
	}

	// Database from path
	if u.Path != "" {
		cfg.Database = strings.TrimPrefix(u.Path, "/")
	}

	return nil
}
