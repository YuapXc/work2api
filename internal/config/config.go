// Package config loads runtime configuration from flags, environment
// variables, and an optional .env file (in that precedence: flag > env > .env).
//
// It intentionally mirrors the knobs that the three upstream gateways exposed
// so operators migrating from any of them find familiar names.
package config

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
)

// Config is the fully-resolved runtime configuration.
type Config struct {
	RequestBodyReadTimeoutSeconds int

	Host                      string // listen host
	Port                      int    // listen port
	AllowPortFallback         bool   // only an unconfigured default port may auto-avoid
	DBPath                    string // SQLite file path
	AdminToken                string // admin/WebUI auth; empty => loopback-only
	AdminCookieSecure         bool   // force Secure cookies behind a TLS-terminating proxy
	AdminCookieSecureAuto     bool   // automatic policy permits genuine loopback HTTP access
	TrustedProxyCIDRs         string // explicit peers permitted to supply overwritten X-Real-IP
	MaxRequestBytes           int64
	ModelMemoryGuard          bool
	ModelBufferBudgetBytes    int64
	ModelMemoryHighBytes      int64
	ModelLimitsDisabled       bool // Model execution has no local concurrency, queue or daily quota caps.
	MaxConcurrentRequests     int
	ModelQueueSize            int
	ModelQueueWaitSeconds     int
	ModelKeyQueueSize         int
	ModelKeyLimits            string
	AdminConcurrency          int
	HeavyAdminConcurrency     int
	QueryConcurrency          int
	BodyReadConcurrency       int
	RequestBodyBudget         int64
	ResponseHistoryBytes      int64
	ResponseHistoryTTLSeconds int
	MaxResponseBytes          int64
	MaxJSONItems              int
	MaxJSONDepth              int
	DataDir                   string // base dir for data (db, attachments, secrets)
	LogLevel                  string
	LogToFile                 bool

	// 用户门户（HANDOFF §8 方案）：注册模式 invite|open|closed；贡献扫码任务
	// 上限（防批量任务耗尽内存）；用户级并发与每日用量（0 = 不启用该限制，
	// 但共享调用要求先配置模型范围）。
	PortalRegistrationMode  string
	PortalMaxTasksPerUser   int
	PortalUserConcurrency   int
	PortalUserQueueSize     int
	PortalSharedQueueSize   int
	PortalSharedConcurrency int
	// Bound simultaneous WorkBuddy requests per UID across users, models and pools.
	WorkBuddyAccountConcurrency int
	PortalDailyRequests         int
	PortalDailyInputTokens      int
	PortalDailyOutputTokens     int
	PortalKeyMaxPerUser         int
	PortalEnabled               bool

	// workbuddy provider knobs (ported from workbuddy_one/config.py)
	AllowExternalHost     bool
	ChannelIdentityCompat bool
	ChannelMetadataCompat bool
	OptimizeContext       bool
	Ratelimit             bool
	RatelimitInterval     float64
	CheckinHours          []int
	CreditRefreshMin      int
	ModelRefreshHour      int
	KeepaliveHour         int
	UsageRetentionDays    int
	// UsageMaxRows caps total usage_logs rows (0 = unlimited). Guards against a
	// burst of high-frequency calls bloating the DB within the retention window.
	UsageMaxRows int
	// UsageCheckIntervalMin is how often the row-count guard runs (cheap MIN/MAX
	// id precheck; only trims when actually over the cap).
	UsageCheckIntervalMin int
	// UsageContentMaxBytes truncates each stored input/output/reasoning content
	// field at write (0 = unlimited). The real DB-size driver is base64 image
	// payloads in request/response bodies; this bounds per-row bytes.
	UsageContentMaxBytes      int
	UsageContentRetentionDays int
	UsageContentBudgetBytes   int64
}

// PackageRoot is the directory containing the executable's working tree root.
// Relative paths (DB, data) anchor here so data does not drift with the
// process CWD.
var PackageRoot string

const DefaultMaxRequestBytes = 256 << 20
const DefaultMaxResponseBytes = 128 << 20
const DefaultRequestBodyReadTimeoutSeconds = 120
const DefaultRequestBodyBudget = 256 << 20

// Structure protection is independent of execution quotas. Strings (including
// large prompts and image data) do not contribute internal punctuation.
const DefaultMaxJSONItems = 1000000
const DefaultMaxJSONDepth = 512

func init() {
	if wd, err := os.Getwd(); err == nil {
		PackageRoot = wd
	}
}

// Load resolves configuration. flags override env, env overrides .env defaults.
func Load(args []string) *Config {
	loadDotEnv(filepath.Join(PackageRoot, ".env"))

	fs := flag.NewFlagSet("work2api", flag.ContinueOnError)
	host := fs.String("host", env("HOST", "127.0.0.1"), "listen host")
	port := fs.Int("port", envInt("PORT", 8787), "listen port")
	strictPort := fs.Bool("strict-port", false, "disable automatic port fallback")
	dataDir := fs.String("data-dir", env("DATA_DIR", "data"), "data directory")
	dbPath := fs.String("db", env("DB_PATH", ""), "sqlite db path (default <data-dir>/work2api.db)")
	adminToken := fs.String("admin-token", env("ADMIN_TOKEN", ""), "admin/webui token; empty => loopback only")
	logLevel := fs.String("log-level", env("LOG_LEVEL", "INFO"), "log level")
	_ = fs.Parse(args)

	if *port < 1 || *port > 65535 {
		warnf("PORT=%d 超出 1–65535 范围，已回退默认 8787", *port)
		*port = 8787
	}

	dd := resolvePath(*dataDir)
	dbp := *dbPath
	if dbp == "" {
		dbp = filepath.Join(dd, "work2api.db")
	} else {
		dbp = resolvePath(dbp)
	}

	explicitPort := os.Getenv("PORT") != "" || *strictPort
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "port" {
			explicitPort = true
		}
	})
	allowExternalHost, _ := deploymentBoolEnv("ALLOW_EXTERNAL_HOST", *adminToken != "")
	cookieSecure, cookieExplicit := deploymentBoolEnv("ADMIN_COOKIE_SECURE", *adminToken != "" || allowExternalHost)
	memoryGuard, _ := deploymentBoolEnv("MODEL_MEMORY_GUARD", false)
	requestLimit := int64(positiveEnvInt("MAX_REQUEST_BYTES", DefaultMaxRequestBytes))
	responseLimit := int64(positiveEnvInt("MAX_RESPONSE_BYTES", DefaultMaxResponseBytes))
	modelConcurrency := positiveEnvInt("MAX_CONCURRENT_REQUESTS", 13)
	// Cover raw-buffer growth and all configured execution slots without requiring
	// operators to tune independent byte budgets for ordinary Agent requests.
	bodyBudget := int64(0) // No extra global request-body quota by default.
	responseBudget := 4 * responseLimit * int64(modelConcurrency)
	return &Config{
		RequestBodyReadTimeoutSeconds: positiveEnvInt("REQUEST_BODY_READ_TIMEOUT_SECONDS", DefaultRequestBodyReadTimeoutSeconds),

		AllowPortFallback:         !explicitPort,
		Host:                      *host,
		Port:                      *port,
		DataDir:                   dd,
		DBPath:                    dbp,
		AdminToken:                *adminToken,
		AdminCookieSecure:         cookieSecure,
		AdminCookieSecureAuto:     !cookieExplicit,
		TrustedProxyCIDRs:         envOr("TRUSTED_PROXY_CIDRS", ""),
		MaxRequestBytes:           requestLimit,
		ModelMemoryGuard:          memoryGuard,
		ModelBufferBudgetBytes:    int64(positiveEnvInt("MODEL_BUFFER_BUDGET_BYTES", int(responseBudget))),
		ModelMemoryHighBytes:      int64(positiveEnvInt("MODEL_MEMORY_HIGH_BYTES", 256<<20)),
		ModelLimitsDisabled:       true,
		MaxConcurrentRequests:     modelConcurrency,
		ModelQueueSize:            positiveEnvInt("MODEL_QUEUE_SIZE", 32),
		ModelQueueWaitSeconds:     positiveEnvInt("MODEL_QUEUE_WAIT_SECONDS", 60),
		ModelKeyQueueSize:         positiveEnvInt("MODEL_KEY_QUEUE_SIZE", 16),
		ModelKeyLimits:            env("MODEL_KEY_CONCURRENCY_LIMITS", ""),
		AdminConcurrency:          positiveEnvInt("ADMIN_CONCURRENCY", 8),
		HeavyAdminConcurrency:     positiveEnvInt("HEAVY_ADMIN_CONCURRENCY", 2),
		QueryConcurrency:          positiveEnvInt("QUERY_CONCURRENCY", 4),
		BodyReadConcurrency:       positiveEnvInt("BODY_READ_CONCURRENCY", 4),
		RequestBodyBudget:         int64(max(0, envInt("REQUEST_BODY_BUDGET", int(bodyBudget)))),
		ResponseHistoryBytes:      ResponseHistoryBudget(),
		ResponseHistoryTTLSeconds: max(0, envInt("RESPONSE_HISTORY_TTL_SECONDS", 21600)),
		MaxResponseBytes:          responseLimit,
		MaxJSONItems:              max(0, envInt("MAX_JSON_ITEMS", DefaultMaxJSONItems)),
		MaxJSONDepth:              max(0, envInt("MAX_JSON_DEPTH", DefaultMaxJSONDepth)),
		LogLevel:                  strings.ToUpper(*logLevel),
		LogToFile:                 env("LOG_TO_FILE", "1") != "0",

		PortalRegistrationMode:  strings.ToLower(strings.TrimSpace(envOr("PORTAL_REGISTRATION_MODE", envOr("PORTAL_INVITE_MODE", "invite")))),
		PortalMaxTasksPerUser:   positiveEnvInt("PORTAL_MAX_TASKS_PER_USER", 3),
		PortalUserConcurrency:   positiveEnvInt("PORTAL_USER_CONCURRENCY", 4),
		PortalUserQueueSize:     positiveEnvInt("PORTAL_USER_QUEUE_SIZE", 6),
		PortalSharedQueueSize:   positiveEnvInt("PORTAL_SHARED_QUEUE_SIZE", 28),
		PortalSharedConcurrency: positiveEnvInt("PORTAL_SHARED_CONCURRENCY", 12),
		// 单账号 UID 的真实名额保护；不改变服务器、共享池及用户硬上限。
		WorkBuddyAccountConcurrency: positiveEnvInt("WORKBUDDY_ACCOUNT_CONCURRENCY", 4),
		PortalDailyRequests:         0,
		PortalDailyInputTokens:      0,
		PortalDailyOutputTokens:     0,
		PortalKeyMaxPerUser:         positiveEnvInt("PORTAL_KEY_MAX_PER_USER", 2),
		PortalEnabled:               boolEnv("PORTAL_ENABLED", true),

		AllowExternalHost:     allowExternalHost,
		ChannelIdentityCompat: boolEnv("CHANNEL_IDENTITY_COMPAT", true),
		ChannelMetadataCompat: boolEnv("CHANNEL_METADATA_COMPAT", true),
		OptimizeContext:       boolEnv("OPTIMIZE_CONTEXT", false),
		Ratelimit:             false,
		RatelimitInterval:     floatEnv("RATELIMIT_INTERVAL", 1.5),
		CheckinHours:          intListEnv("CHECKIN_HOURS", []int{9, 21}),
		CreditRefreshMin:      envInt("CREDIT_REFRESH_MIN", 30),
		ModelRefreshHour:      envInt("MODEL_REFRESH_HOUR", 6),
		KeepaliveHour:         envInt("KEEPALIVE_HOUR", 22),
		UsageRetentionDays:    envInt("USAGE_RETENTION_DAYS", 90),
		// 行数上限默认 10 万条（0=不限）：多数个人用量到不了，却能兜住失控增长。
		UsageMaxRows:          envInt("USAGE_MAX_ROWS", 100000),
		UsageCheckIntervalMin: envInt("USAGE_CHECK_INTERVAL_MIN", 30),
		// 单条 content 字段上限默认 32KB（0=不限）：纯文本远够（约 8k tokens），
		// 主要截断 base64 图片这类撑爆库的大 payload。
		UsageContentMaxBytes:      envInt("USAGE_CONTENT_MAX_BYTES", 32768),
		UsageContentRetentionDays: max(0, envInt("USAGE_CONTENT_RETENTION_DAYS", 7)),
		UsageContentBudgetBytes:   int64(max(0, envInt("USAGE_CONTENT_BUDGET_BYTES", 512<<20))),
	}
}

// Empty optional deployment overrides retain automatic defaults.
func deploymentBoolEnv(key string, fallback bool) (value, explicit bool) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback, false
	}
	return v != "0" && !strings.EqualFold(v, "false"), true
}

func positiveEnvInt(k string, def int) int {
	v := envInt(k, def)
	if v <= 0 {
		warnf("%s=%d 必须大于 0，已回退默认值 %d", k, v, def)
		return def
	}
	return v
}

func boolEnv(k string, def bool) bool {
	v, ok := os.LookupEnv(k)
	if !ok {
		return def
	}
	return v != "0" && !strings.EqualFold(v, "false")
}

func floatEnv(k string, def float64) float64 {
	if v, ok := os.LookupEnv(k); ok {
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return f
		}
		warnf("%s=%q 不是合法数字，已回退默认值 %g", k, v, def)
	}
	return def
}

func intListEnv(k string, def []int) []int {
	v, ok := os.LookupEnv(k)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	var out []int
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if n, err := strconv.Atoi(p); err == nil {
			out = append(out, n)
		} else {
			warnf("%s 中的 %q 不是合法整数，已忽略该项", k, p)
		}
	}
	if len(out) == 0 {
		warnf("%s=%q 无任何合法整数，已回退默认值 %v", k, v, def)
		return def
	}
	return out
}

func resolvePath(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(PackageRoot, p)
}

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return def
}

// envOr is env but treats an empty configured value as unset (alias chains).
func envOr(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && strings.TrimSpace(v) != "" {
		return v
	}
	return def
}

func ResponseHistoryBudget() int64 {
	limit := debug.SetMemoryLimit(-1)
	budget := 256 << 20
	if limit > 0 {
		budget = int(max(1<<20, min(limit/4, 256<<20)))
	}
	return int64(max(0, envInt("RESPONSE_HISTORY_BYTES", budget)))
}

func envInt(k string, def int) int {
	if v, ok := os.LookupEnv(k); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
		warnf("%s=%q 不是合法整数，已回退默认值 %d", k, v, def)
	}
	return def
}

// warnf prints a configuration warning to stderr. Bad values are non-fatal:
// the caller falls back to the documented default, but the operator is told
// which key was ignored and why (satisfies “遇到错误的变量配置在命令中提示”).
func warnf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "⚠ 配置警告："+format+"\n", args...)
}

// loadDotEnv is a minimal .env reader (no external dependency). Existing env
// vars are never overwritten.
func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		k, v, _ := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if k != "" {
			if _, ok := os.LookupEnv(k); !ok {
				_ = os.Setenv(k, v)
			}
		}
	}
}
