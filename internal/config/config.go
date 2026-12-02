// Package config loads and validates environment configuration for Graft
// binaries using 12-Factor environment variables with fail-fast startup checks.
package config

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Environment names supported by GRAFT_ENV.
const (
	EnvDevelopment = "development"
	EnvStaging     = "staging"
	EnvProduction  = "production"
	EnvTest        = "test"
)

// LLMProvider identifies the configured LLM transport adapter (ADR-004).
type LLMProvider string

const (
	// LLMProviderOllama routes requests to Ollama's native /api/chat endpoint.
	LLMProviderOllama LLMProvider = "ollama"
	// LLMProviderOpenAI routes requests to OpenAI-compatible /v1/chat/completions.
	LLMProviderOpenAI LLMProvider = "openai"
)

// Default values aligned with .env.example and Phase 0 baselines (NFR-04, NFR-08, NFR-09).
const (
	DefaultEnv                  = EnvDevelopment
	DefaultHTTPAddr             = ":8080"
	DefaultLogLevel             = slog.LevelInfo
	DefaultRedisAddr            = "localhost:6379"
	DefaultGitHubTriggerLabel   = "graft-fix"
	DefaultLLMProvider          = LLMProviderOllama
	DefaultOllamaBaseURL        = "http://localhost:11434"
	DefaultOpenAIBaseURL        = "https://api.openai.com/v1"
	DefaultOllamaModel          = "qwen2.5-coder:14b"
	DefaultLLMNumCtx            = 8192
	DefaultLLMTurnTimeoutSec    = int64(90)
	DefaultSandboxCPUCores      = 1.0
	DefaultSandboxMemoryMB      = int64(1024)
	DefaultSandboxPidsLimit     = int64(256)
	DefaultSandboxMaxRetries    = 3
	DefaultJobHeartbeatSec      = int64(30)
	DefaultJobStaleHeartbeatSec = int64(120)
	DefaultJobMaxTimeoutSec     = int64(1200)
)

// Safety bounds grounded in Phase 0 requirements (NFR-04, NFR-08, T-08, T-09).
const (
	MinLLMNumCtx       = 4096
	MinSandboxCPUCores = 0.01 // Docker Engine minimum NanoCPUs (10_000_000).
	MaxSandboxCPUCores = 1024.0
	MinSandboxMemoryMB = int64(128)
	MaxSandboxMemoryMB = int64(1 << 20) // 1 TiB guard against int64 byte overflow.
	maxDurationSec     = math.MaxInt64 / int64(time.Second)
	maxTCPPort         = 65535
)

// LookupFunc resolves an environment variable key, matching os.LookupEnv.
type LookupFunc func(key string) (string, bool)

// RuntimeConfig holds shared runtime and logging settings for Graft binaries.
type RuntimeConfig struct {
	Env      string
	LogLevel slog.Level
}

// NewLogger constructs a structured slog.Logger matching the runtime environment
// and configured minimum level.
func (r RuntimeConfig) NewLogger(w io.Writer) *slog.Logger {
	if w == nil {
		w = io.Discard
	}
	opts := &slog.HandlerOptions{Level: r.LogLevel}
	if r.Env == EnvProduction || r.Env == EnvStaging {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// RedisConfig holds Redis connection settings shared by API and Worker processes.
type RedisConfig struct {
	Addr     string
	Password Secret
}

// LogValue implements slog.LogValuer with the Redis password redacted.
func (c RedisConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("addr", c.Addr),
		slog.Any("password", c.Password),
	)
}

// WebhookConfig holds GitHub webhook verification and trigger settings.
type WebhookConfig struct {
	Secret       Secret
	TriggerLabel string
}

// LogValue implements slog.LogValuer with the webhook secret redacted.
func (c WebhookConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Any("secret", c.Secret),
		slog.String("trigger_label", c.TriggerLabel),
	)
}

// GitHubAppConfig holds GitHub App authentication settings for worker processes (ADR-005).
type GitHubAppConfig struct {
	AppID          int64
	PrivateKeyPath string
}

// LogValue implements slog.LogValuer.
func (c GitHubAppConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Int64("app_id", c.AppID),
		slog.String("private_key_path", c.PrivateKeyPath),
	)
}

// LLMConfig holds provider transport and context-window settings (ADR-004, NFR-08).
type LLMConfig struct {
	Provider    LLMProvider
	BaseURL     string
	APIKey      Secret
	Model       string
	NumCtx      int
	TurnTimeout time.Duration
}

// LogValue implements slog.LogValuer with the API key redacted.
func (c LLMConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("provider", string(c.Provider)),
		slog.String("base_url", c.BaseURL),
		slog.Any("api_key", c.APIKey),
		slog.String("model", c.Model),
		slog.Int("num_ctx", c.NumCtx),
		slog.Duration("turn_timeout", c.TurnTimeout),
	)
}

// SandboxConfig holds Docker Engine and cgroup isolation limits (ADR-002, NFR-04).
type SandboxConfig struct {
	DockerHost string
	CPUCores   float64
	MemoryMB   int64
	PidsLimit  int64
	MaxRetries int
}

// NanoCPUs converts CPUCores to Docker Engine HostConfig.NanoCPUs.
func (c SandboxConfig) NanoCPUs() int64 {
	return int64(math.Round(c.CPUCores * 1e9))
}

// MemoryBytes converts MemoryMB to bytes for Docker HostConfig.Memory.
func (c SandboxConfig) MemoryBytes() int64 {
	return c.MemoryMB * 1024 * 1024
}

// LogValue implements slog.LogValuer.
func (c SandboxConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("docker_host", c.DockerHost),
		slog.Float64("cpu_cores", c.CPUCores),
		slog.Int64("memory_mb", c.MemoryMB),
		slog.Int64("pids_limit", c.PidsLimit),
		slog.Int("max_retries", c.MaxRetries),
	)
}

// APIConfig holds validated configuration for the graft-api Control Plane.
type APIConfig struct {
	RuntimeConfig
	HTTPAddr          string
	DatabaseURL       DSN
	Redis             RedisConfig
	Webhook           WebhookConfig
	JobStaleHeartbeat time.Duration
	JobMaxTimeout     time.Duration
}

// LogValue implements slog.LogValuer with all secrets redacted.
func (c APIConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("env", c.Env),
		slog.String("log_level", c.LogLevel.String()),
		slog.String("http_addr", c.HTTPAddr),
		slog.Any("database_url", c.DatabaseURL),
		slog.Any("redis", c.Redis),
		slog.Any("webhook", c.Webhook),
		slog.Duration("job_stale_heartbeat", c.JobStaleHeartbeat),
		slog.Duration("job_max_timeout", c.JobMaxTimeout),
	)
}

// String implements fmt.Stringer with all secrets automatically redacted via Secret/DSN.
func (c APIConfig) String() string {
	type plain APIConfig
	return fmt.Sprintf("%+v", plain(c))
}

// WorkerConfig holds validated configuration for the graft-worker process.
type WorkerConfig struct {
	RuntimeConfig
	DatabaseURL          DSN
	Redis                RedisConfig
	GitHub               GitHubAppConfig
	LLM                  LLMConfig
	Sandbox              SandboxConfig
	JobHeartbeatInterval time.Duration
	JobMaxTimeout        time.Duration
}

// LogValue implements slog.LogValuer with all secrets redacted.
func (c WorkerConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("env", c.Env),
		slog.String("log_level", c.LogLevel.String()),
		slog.Any("database_url", c.DatabaseURL),
		slog.Any("redis", c.Redis),
		slog.Any("github", c.GitHub),
		slog.Any("llm", c.LLM),
		slog.Any("sandbox", c.Sandbox),
		slog.Duration("job_heartbeat_interval", c.JobHeartbeatInterval),
		slog.Duration("job_max_timeout", c.JobMaxTimeout),
	)
}

// String implements fmt.Stringer with all secrets automatically redacted via Secret/DSN.
func (c WorkerConfig) String() string {
	type plain WorkerConfig
	return fmt.Sprintf("%+v", plain(c))
}

// LoadAPI reads and validates Control Plane configuration from process environment variables.
func LoadAPI() (APIConfig, error) {
	return LoadAPIFrom(os.LookupEnv)
}

// LoadAPIFrom reads and validates Control Plane configuration using the provided lookup function.
func LoadAPIFrom(lookup LookupFunc) (APIConfig, error) {
	if lookup == nil {
		return APIConfig{}, errors.New("nil lookup function")
	}

	l := &envLoader{lookup: lookup}
	var cfg APIConfig

	cfg.RuntimeConfig = l.runtimeConfig()

	cfg.HTTPAddr = l.getDefault("GRAFT_HTTP_ADDR", DefaultHTTPAddr)
	if err := validateListenAddr(cfg.HTTPAddr); err != nil {
		l.errf("GRAFT_HTTP_ADDR invalid: %w", err)
	}

	cfg.DatabaseURL = l.databaseURL()
	cfg.Redis = l.redisConfig()

	webhookSecret := l.get("GITHUB_WEBHOOK_SECRET")
	if webhookSecret == "" {
		l.err(errors.New("GITHUB_WEBHOOK_SECRET is required"))
	} else {
		cfg.Webhook.Secret = Secret(webhookSecret)
	}
	cfg.Webhook.TriggerLabel = l.getDefault("GITHUB_TRIGGER_LABEL", DefaultGitHubTriggerLabel)

	staleDur, staleSec, staleOK := l.positiveDurationSec("JOB_STALE_HEARTBEAT_SEC", DefaultJobStaleHeartbeatSec)
	cfg.JobStaleHeartbeat = staleDur

	maxTimeoutDur, maxTimeoutSec, maxTimeoutOK := l.positiveDurationSec("JOB_MAX_TIMEOUT_SEC", DefaultJobMaxTimeoutSec)
	cfg.JobMaxTimeout = maxTimeoutDur

	if staleOK && maxTimeoutOK && staleSec >= maxTimeoutSec {
		l.errf("JOB_STALE_HEARTBEAT_SEC (%d) must be < JOB_MAX_TIMEOUT_SEC (%d)", staleSec, maxTimeoutSec)
	}

	if err := errors.Join(l.errs...); err != nil {
		return APIConfig{}, fmt.Errorf("invalid API configuration: %w", err)
	}
	return cfg, nil
}

// LoadWorker reads and validates Worker configuration from process environment variables.
func LoadWorker() (WorkerConfig, error) {
	return LoadWorkerFrom(os.LookupEnv)
}

// LoadWorkerFrom reads and validates Worker configuration using the provided lookup function.
func LoadWorkerFrom(lookup LookupFunc) (WorkerConfig, error) {
	if lookup == nil {
		return WorkerConfig{}, errors.New("nil lookup function")
	}

	l := &envLoader{lookup: lookup}
	var cfg WorkerConfig

	cfg.RuntimeConfig = l.runtimeConfig()
	cfg.DatabaseURL = l.databaseURL()
	cfg.Redis = l.redisConfig()
	cfg.GitHub = l.githubAppConfig()

	var turnTimeoutSec int64
	var turnTimeoutOK bool
	cfg.LLM, turnTimeoutSec, turnTimeoutOK = l.llmConfig()
	cfg.Sandbox = l.sandboxConfig()

	heartbeatDur, heartbeatSec, heartbeatOK := l.positiveDurationSec("JOB_HEARTBEAT_INTERVAL_SEC", DefaultJobHeartbeatSec)
	cfg.JobHeartbeatInterval = heartbeatDur

	maxTimeoutDur, maxTimeoutSec, maxTimeoutOK := l.positiveDurationSec("JOB_MAX_TIMEOUT_SEC", DefaultJobMaxTimeoutSec)
	cfg.JobMaxTimeout = maxTimeoutDur

	if heartbeatOK && maxTimeoutOK && heartbeatSec >= maxTimeoutSec {
		l.errf("JOB_HEARTBEAT_INTERVAL_SEC (%d) must be < JOB_MAX_TIMEOUT_SEC (%d)", heartbeatSec, maxTimeoutSec)
	}
	if turnTimeoutOK && maxTimeoutOK && turnTimeoutSec > maxTimeoutSec {
		l.errf("LLM_TURN_TIMEOUT_SEC (%d) must be <= JOB_MAX_TIMEOUT_SEC (%d)", turnTimeoutSec, maxTimeoutSec)
	}

	if err := errors.Join(l.errs...); err != nil {
		return WorkerConfig{}, fmt.Errorf("invalid worker configuration: %w", err)
	}
	return cfg, nil
}

type envLoader struct {
	lookup LookupFunc
	errs   []error
}

func (l *envLoader) err(err error) {
	l.errs = append(l.errs, err)
}

func (l *envLoader) errf(format string, args ...any) {
	l.errs = append(l.errs, fmt.Errorf(format, args...))
}

func (l *envLoader) get(key string) string {
	v, ok := l.lookup(key)
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

func (l *envLoader) getDefault(key, fallback string) string {
	if v := l.get(key); v != "" {
		return v
	}
	return fallback
}

func (l *envLoader) intDefault(key string, fallback int) (int, bool) {
	raw := l.get(key)
	if raw == "" {
		return fallback, true
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		l.errf("%s must be a valid integer: %w", key, err)
		return 0, false
	}
	return v, true
}

func (l *envLoader) int64Default(key string, fallback int64) (int64, bool) {
	raw := l.get(key)
	if raw == "" {
		return fallback, true
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		l.errf("%s must be a valid integer: %w", key, err)
		return 0, false
	}
	return v, true
}

func (l *envLoader) float64Default(key string, fallback float64) (float64, bool) {
	raw := l.get(key)
	if raw == "" {
		return fallback, true
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		l.errf("%s must be a valid number: %w", key, err)
		return 0, false
	}
	return v, true
}

func (l *envLoader) positiveDurationSec(key string, fallback int64) (time.Duration, int64, bool) {
	sec, ok := l.int64Default(key, fallback)
	if !ok {
		return 0, 0, false
	}
	if sec <= 0 {
		l.errf("%s must be > 0, got %d", key, sec)
		return 0, 0, false
	}
	if sec > maxDurationSec {
		l.errf("%s must be <= %d, got %d", key, maxDurationSec, sec)
		return 0, 0, false
	}
	return time.Duration(sec) * time.Second, sec, true
}

func (l *envLoader) runtimeConfig() RuntimeConfig {
	var rt RuntimeConfig

	env := strings.ToLower(l.getDefault("GRAFT_ENV", DefaultEnv))
	switch env {
	case EnvDevelopment, EnvStaging, EnvProduction, EnvTest:
		rt.Env = env
	default:
		l.errf("GRAFT_ENV must be one of development, staging, production, test; got %q", env)
	}

	levelRaw := strings.ToLower(l.getDefault("GRAFT_LOG_LEVEL", "info"))
	switch levelRaw {
	case "debug":
		rt.LogLevel = slog.LevelDebug
	case "info":
		rt.LogLevel = slog.LevelInfo
	case "warn", "warning":
		rt.LogLevel = slog.LevelWarn
	case "error":
		rt.LogLevel = slog.LevelError
	default:
		l.errf("GRAFT_LOG_LEVEL must be one of debug, info, warn, error; got %q", levelRaw)
	}

	return rt
}

func (l *envLoader) databaseURL() DSN {
	raw := l.get("DATABASE_URL")
	if raw == "" {
		l.err(errors.New("DATABASE_URL is required"))
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		l.err(errors.New("DATABASE_URL must be a valid PostgreSQL URL"))
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "postgres" && scheme != "postgresql") || u.Opaque != "" || u.Hostname() == "" {
		l.err(errors.New("DATABASE_URL must use postgres:// or postgresql:// scheme with a non-empty host"))
		return ""
	}
	if u.Fragment != "" || strings.Contains(u.Path, "@") || strings.Contains(u.RawQuery, "@") || strings.Contains(u.Host, "@") {
		l.err(errors.New("DATABASE_URL must not contain unencoded fragments or '@' outside userinfo"))
		return ""
	}
	if port := u.Port(); port != "" {
		if err := validatePort(port, 1); err != nil {
			l.errf("DATABASE_URL has invalid port: %w", err)
			return ""
		}
	}
	if u.RawQuery != "" {
		if _, err := url.ParseQuery(u.RawQuery); err != nil {
			l.err(errors.New("DATABASE_URL has invalid query parameters"))
			return ""
		}
	}
	return DSN(raw)
}

func (l *envLoader) redisConfig() RedisConfig {
	addr := l.getDefault("REDIS_ADDR", DefaultRedisAddr)
	if strings.Contains(addr, "://") {
		l.err(errors.New("REDIS_ADDR must be in host:port format without a URL scheme"))
		addr = ""
	} else {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || host == "" || strings.ContainsAny(host, "@/?# \t") {
			l.err(errors.New("REDIS_ADDR must be a valid host:port address"))
			addr = ""
		} else if err := validatePort(port, 1); err != nil {
			l.errf("REDIS_ADDR has invalid port: %w", err)
			addr = ""
		}
	}
	return RedisConfig{
		Addr:     addr,
		Password: Secret(l.get("REDIS_PASSWORD")),
	}
}

func (l *envLoader) githubAppConfig() GitHubAppConfig {
	var gh GitHubAppConfig

	appIDRaw := l.get("GITHUB_APP_ID")
	if appIDRaw == "" {
		l.err(errors.New("GITHUB_APP_ID is required"))
	} else {
		appID, err := strconv.ParseInt(appIDRaw, 10, 64)
		if err != nil {
			l.errf("GITHUB_APP_ID must be a valid integer: %w", err)
		} else if appID <= 0 {
			l.errf("GITHUB_APP_ID must be > 0, got %d", appID)
		} else {
			gh.AppID = appID
		}
	}

	gh.PrivateKeyPath = l.get("GITHUB_PRIVATE_KEY_PATH")
	if gh.PrivateKeyPath == "" {
		l.err(errors.New("GITHUB_PRIVATE_KEY_PATH is required"))
	}

	return gh
}

func (l *envLoader) llmConfig() (LLMConfig, int64, bool) {
	var llm LLMConfig

	providerRaw := strings.ToLower(l.getDefault("LLM_PROVIDER", string(DefaultLLMProvider)))
	switch LLMProvider(providerRaw) {
	case LLMProviderOllama, LLMProviderOpenAI:
		llm.Provider = LLMProvider(providerRaw)
	default:
		l.errf("LLM_PROVIDER must be %q or %q, got %q", LLMProviderOllama, LLMProviderOpenAI, providerRaw)
	}

	defaultBaseURL := DefaultOllamaBaseURL
	if llm.Provider == LLMProviderOpenAI {
		defaultBaseURL = DefaultOpenAIBaseURL
	}
	llm.BaseURL = l.getDefault("LLM_BASE_URL", defaultBaseURL)
	if err := validateHTTPURL(llm.BaseURL); err != nil {
		l.errf("LLM_BASE_URL invalid: %w", err)
	}

	llm.APIKey = Secret(l.get("LLM_API_KEY"))
	if llm.Provider == LLMProviderOpenAI && llm.APIKey.IsEmpty() {
		l.err(errors.New("LLM_API_KEY is required when LLM_PROVIDER=openai"))
	}

	modelRaw := l.get("LLM_MODEL")
	switch {
	case modelRaw != "":
		llm.Model = modelRaw
	case llm.Provider == LLMProviderOllama:
		llm.Model = DefaultOllamaModel
	case llm.Provider == LLMProviderOpenAI:
		l.err(errors.New("LLM_MODEL is required when LLM_PROVIDER=openai"))
	}

	numCtx, numCtxOK := l.intDefault("LLM_NUM_CTX", DefaultLLMNumCtx)
	if numCtxOK && numCtx < MinLLMNumCtx {
		l.errf("LLM_NUM_CTX must be >= %d, got %d", MinLLMNumCtx, numCtx)
	}
	llm.NumCtx = numCtx

	turnDur, turnSec, turnOK := l.positiveDurationSec("LLM_TURN_TIMEOUT_SEC", DefaultLLMTurnTimeoutSec)
	llm.TurnTimeout = turnDur

	return llm, turnSec, turnOK
}

func (l *envLoader) sandboxConfig() SandboxConfig {
	var sbx SandboxConfig

	sbx.DockerHost = l.get("DOCKER_HOST")

	cpuCores, cpuOK := l.float64Default("SANDBOX_CPU_CORES", DefaultSandboxCPUCores)
	if cpuOK {
		switch {
		case math.IsNaN(cpuCores) || math.IsInf(cpuCores, 0):
			l.errf("SANDBOX_CPU_CORES must be finite, got %v", cpuCores)
		case cpuCores <= 0:
			l.errf("SANDBOX_CPU_CORES must be > 0, got %v", cpuCores)
		case cpuCores < MinSandboxCPUCores:
			l.errf("SANDBOX_CPU_CORES must be >= %.2f (Docker minimum NanoCPUs), got %v", MinSandboxCPUCores, cpuCores)
		case cpuCores > MaxSandboxCPUCores:
			l.errf("SANDBOX_CPU_CORES must be <= %.0f, got %v", MaxSandboxCPUCores, cpuCores)
		}
	}
	sbx.CPUCores = cpuCores

	memMB, memOK := l.int64Default("SANDBOX_MEMORY_MB", DefaultSandboxMemoryMB)
	if memOK {
		if memMB < MinSandboxMemoryMB {
			l.errf("SANDBOX_MEMORY_MB must be >= %d, got %d", MinSandboxMemoryMB, memMB)
		} else if memMB > MaxSandboxMemoryMB {
			l.errf("SANDBOX_MEMORY_MB must be <= %d, got %d", MaxSandboxMemoryMB, memMB)
		}
	}
	sbx.MemoryMB = memMB

	pidsLimit, pidsOK := l.int64Default("SANDBOX_PIDS_LIMIT", DefaultSandboxPidsLimit)
	if pidsOK && pidsLimit <= 0 {
		l.errf("SANDBOX_PIDS_LIMIT must be > 0, got %d", pidsLimit)
	}
	sbx.PidsLimit = pidsLimit

	maxRetries, retriesOK := l.intDefault("SANDBOX_MAX_RETRIES", DefaultSandboxMaxRetries)
	if retriesOK && maxRetries < 1 {
		l.errf("SANDBOX_MAX_RETRIES must be >= 1, got %d", maxRetries)
	}
	sbx.MaxRetries = maxRetries

	return sbx
}

func validateListenAddr(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return errors.New("must be a valid [host]:port address")
	}
	return validatePort(port, 0)
}

func validateHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("must be a valid HTTP/HTTPS URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Opaque != "" || u.Hostname() == "" {
		return errors.New("must use http:// or https:// scheme with a non-empty host")
	}
	if u.User != nil {
		return errors.New("must not contain embedded credentials; use LLM_API_KEY instead")
	}
	if port := u.Port(); port != "" {
		if err := validatePort(port, 1); err != nil {
			return fmt.Errorf("invalid port: %w", err)
		}
	}
	return nil
}

func validatePort(raw string, minPort int) error {
	port, err := strconv.Atoi(raw)
	if err != nil || port < minPort || port > maxTCPPort {
		return fmt.Errorf("port must be an integer between %d and %d", minPort, maxTCPPort)
	}
	return nil
}
