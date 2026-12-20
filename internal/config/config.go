// Package config loads and validates environment configuration for Graft
// binaries using 12-Factor environment variables with fail-fast startup checks.
package config

import (
	"fmt"
	"io"
	"log/slog"
	"math"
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
