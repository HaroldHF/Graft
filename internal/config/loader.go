package config

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	maxDurationSec = math.MaxInt64 / int64(time.Second)
	maxTCPPort     = 65535
)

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
