package config_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
)

func mapLookup(values map[string]string) config.LookupFunc {
	return func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	}
}

func baseAPIEnv() map[string]string {
	return map[string]string{
		"DATABASE_URL":          "postgres://graft:pg-pass-123@localhost:5432/graft?sslmode=disable",
		"GITHUB_WEBHOOK_SECRET": "whsec_unit_test_secret",
	}
}

func baseWorkerEnv() map[string]string {
	return map[string]string{
		"DATABASE_URL":            "postgres://graft:pg-pass-123@localhost:5432/graft?sslmode=disable",
		"GITHUB_APP_ID":           "123456",
		"GITHUB_PRIVATE_KEY_PATH": "./secrets/github-app.private-key.pem",
	}
}

func mergeEnv(base, overrides map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(overrides))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overrides {
		if v == "__UNSET__" {
			delete(out, k)
			continue
		}
		out[k] = v
	}
	return out
}

func TestLoadAPIFrom(t *testing.T) {
	t.Parallel()

	t.Run("nil lookup rejected", func(t *testing.T) {
		t.Parallel()
		if _, err := config.LoadAPIFrom(nil); err == nil {
			t.Fatal("LoadAPIFrom(nil) expected error, got nil")
		}
	})

	t.Run("defaults aligned with Phase 0 baseline", func(t *testing.T) {
		t.Parallel()
		cfg, err := config.LoadAPIFrom(mapLookup(baseAPIEnv()))
		if err != nil {
			t.Fatalf("LoadAPIFrom() unexpected error: %v", err)
		}

		if cfg.Env != config.EnvDevelopment {
			t.Errorf("Env = %q, want %q", cfg.Env, config.EnvDevelopment)
		}
		if cfg.HTTPAddr != config.DefaultHTTPAddr {
			t.Errorf("HTTPAddr = %q, want %q", cfg.HTTPAddr, config.DefaultHTTPAddr)
		}
		if cfg.LogLevel != slog.LevelInfo {
			t.Errorf("LogLevel = %v, want %v", cfg.LogLevel, slog.LevelInfo)
		}
		if cfg.Redis.Addr != config.DefaultRedisAddr {
			t.Errorf("Redis.Addr = %q, want %q", cfg.Redis.Addr, config.DefaultRedisAddr)
		}
		if !cfg.Redis.Password.IsEmpty() {
			t.Errorf("Redis.Password expected empty")
		}
		if cfg.Webhook.TriggerLabel != config.DefaultGitHubTriggerLabel {
			t.Errorf("Webhook.TriggerLabel = %q, want %q", cfg.Webhook.TriggerLabel, config.DefaultGitHubTriggerLabel)
		}
		if cfg.JobStaleHeartbeat != 120*time.Second {
			t.Errorf("JobStaleHeartbeat = %v, want 120s", cfg.JobStaleHeartbeat)
		}
		if cfg.JobMaxTimeout != 1200*time.Second {
			t.Errorf("JobMaxTimeout = %v, want 1200s", cfg.JobMaxTimeout)
		}
		if cfg.Webhook.Secret.Value() != "whsec_unit_test_secret" {
			t.Errorf("Webhook.Secret.Value() mismatch")
		}
	})

	t.Run("custom values including ephemeral port and IPv6 redis", func(t *testing.T) {
		t.Parallel()
		env := mergeEnv(baseAPIEnv(), map[string]string{
			"GRAFT_ENV":               "production",
			"GRAFT_HTTP_ADDR":         ":0",
			"GRAFT_LOG_LEVEL":         "warn",
			"DATABASE_URL":            "postgresql://user:pass@db.internal:5432/graft_prod?sslmode=require",
			"REDIS_ADDR":              "[::1]:6380",
			"REDIS_PASSWORD":          "redis-secret",
			"GITHUB_TRIGGER_LABEL":    "auto-patch",
			"JOB_STALE_HEARTBEAT_SEC": "90",
			"JOB_MAX_TIMEOUT_SEC":     "600",
		})
		cfg, err := config.LoadAPIFrom(mapLookup(env))
		if err != nil {
			t.Fatalf("LoadAPIFrom() unexpected error: %v", err)
		}
		if cfg.Env != config.EnvProduction || cfg.HTTPAddr != ":0" || cfg.LogLevel != slog.LevelWarn {
			t.Errorf("unexpected runtime/http values: %+v", cfg)
		}
		if cfg.Redis.Addr != "[::1]:6380" || cfg.Redis.Password.Value() != "redis-secret" {
			t.Errorf("unexpected redis config")
		}
		if cfg.Webhook.TriggerLabel != "auto-patch" || cfg.JobStaleHeartbeat != 90*time.Second || cfg.JobMaxTimeout != 600*time.Second {
			t.Errorf("unexpected label/timeout config")
		}
	})

	errorCases := []struct {
		name      string
		overrides map[string]string
		wantSub   string
		noLeak    string
	}{
		{
			name:      "missing DATABASE_URL",
			overrides: map[string]string{"DATABASE_URL": "__UNSET__"},
			wantSub:   "DATABASE_URL is required",
		},
		{
			name:      "invalid DATABASE_URL scheme",
			overrides: map[string]string{"DATABASE_URL": "mysql://user:pass@localhost:3306/db"},
			wantSub:   "postgres://",
		},
		{
			name:      "missing DATABASE_URL host",
			overrides: map[string]string{"DATABASE_URL": "postgres:///graft"},
			wantSub:   "non-empty host",
		},
		{
			name:      "empty DATABASE_URL hostname with port",
			overrides: map[string]string{"DATABASE_URL": "postgres://:5432/graft"},
			wantSub:   "non-empty host",
		},
		{
			name:      "DATABASE_URL port out of range",
			overrides: map[string]string{"DATABASE_URL": "postgres://localhost:99999/graft"},
			wantSub:   "DATABASE_URL has invalid port",
		},
		{
			name:      "DATABASE_URL port zero",
			overrides: map[string]string{"DATABASE_URL": "postgres://localhost:0/graft"},
			wantSub:   "DATABASE_URL has invalid port",
		},
		{
			name:      "DATABASE_URL invalid percent escape in query does not leak secret",
			overrides: map[string]string{"DATABASE_URL": "postgres://graft@localhost:5432/graft?password=raw%ZZsecret&sslmode=disable"},
			wantSub:   "DATABASE_URL has invalid query parameters",
			noLeak:    "raw%ZZsecret",
		},
		{
			name:      "DATABASE_URL semicolon query separator rejected without leak",
			overrides: map[string]string{"DATABASE_URL": "postgres://graft@localhost:5432/graft?sslmode=disable;password=semi-secret"},
			wantSub:   "DATABASE_URL has invalid query parameters",
			noLeak:    "semi-secret",
		},
		{
			name:      "DATABASE_URL unencoded fragment password bypass rejected without leak",
			overrides: map[string]string{"DATABASE_URL": "postgres://graft:5432#frag-secret@localhost:5432/graft"},
			wantSub:   "DATABASE_URL must not contain unencoded fragments",
			noLeak:    "frag-secret",
		},
		{
			name:      "DATABASE_URL @ in path rejected without leak",
			overrides: map[string]string{"DATABASE_URL": "postgres://graft:path-secret@localhost:5432/db@evil"},
			wantSub:   "DATABASE_URL must not contain unencoded fragments or '@' outside userinfo",
			noLeak:    "path-secret",
		},
		{
			name:      "DATABASE_URL slash before @ rejected without leak",
			overrides: map[string]string{"DATABASE_URL": "postgres://graft:slash-secret/db@localhost:5432/graft"},
			wantSub:   "DATABASE_URL must be a valid PostgreSQL URL",
			noLeak:    "slash-secret",
		},
		{
			name:      "invalid GRAFT_HTTP_ADDR",
			overrides: map[string]string{"GRAFT_HTTP_ADDR": "not-an-addr"},
			wantSub:   "GRAFT_HTTP_ADDR invalid",
		},
		{
			name:      "GRAFT_HTTP_ADDR port out of range",
			overrides: map[string]string{"GRAFT_HTTP_ADDR": "localhost:99999"},
			wantSub:   "GRAFT_HTTP_ADDR invalid",
		},
		{
			name:      "REDIS_ADDR with URL scheme rejected without leaking secret",
			overrides: map[string]string{"REDIS_ADDR": "redis://:redis-url-secret@localhost:6379"},
			wantSub:   "REDIS_ADDR must be in host:port format",
			noLeak:    "redis-url-secret",
		},
		{
			name:      "REDIS_ADDR with embedded user rejected without leaking secret",
			overrides: map[string]string{"REDIS_ADDR": "redis-at-secret@localhost:6379"},
			wantSub:   "REDIS_ADDR must be a valid host:port address",
			noLeak:    "redis-at-secret",
		},
		{
			name:      "REDIS_ADDR missing host",
			overrides: map[string]string{"REDIS_ADDR": ":6379"},
			wantSub:   "REDIS_ADDR must be a valid host:port address",
		},
		{
			name:      "REDIS_ADDR port out of range",
			overrides: map[string]string{"REDIS_ADDR": "localhost:99999"},
			wantSub:   "REDIS_ADDR has invalid port",
		},
		{
			name:      "REDIS_ADDR port zero",
			overrides: map[string]string{"REDIS_ADDR": "localhost:0"},
			wantSub:   "REDIS_ADDR has invalid port",
		},
		{
			name:      "missing GITHUB_WEBHOOK_SECRET",
			overrides: map[string]string{"GITHUB_WEBHOOK_SECRET": ""},
			wantSub:   "GITHUB_WEBHOOK_SECRET is required",
		},
		{
			name:      "invalid GRAFT_ENV",
			overrides: map[string]string{"GRAFT_ENV": "canary"},
			wantSub:   "GRAFT_ENV",
		},
		{
			name:      "invalid GRAFT_LOG_LEVEL",
			overrides: map[string]string{"GRAFT_LOG_LEVEL": "verbose"},
			wantSub:   "GRAFT_LOG_LEVEL",
		},
		{
			name:      "zero JOB_STALE_HEARTBEAT_SEC",
			overrides: map[string]string{"JOB_STALE_HEARTBEAT_SEC": "0"},
			wantSub:   "JOB_STALE_HEARTBEAT_SEC must be > 0",
		},
		{
			name:      "overflow JOB_STALE_HEARTBEAT_SEC",
			overrides: map[string]string{"JOB_STALE_HEARTBEAT_SEC": "9223372037"},
			wantSub:   "JOB_STALE_HEARTBEAT_SEC must be <=",
		},
		{
			name:      "non-numeric JOB_STALE_HEARTBEAT_SEC",
			overrides: map[string]string{"JOB_STALE_HEARTBEAT_SEC": "fast"},
			wantSub:   "JOB_STALE_HEARTBEAT_SEC must be a valid integer",
		},
		{
			name:      "negative JOB_MAX_TIMEOUT_SEC",
			overrides: map[string]string{"JOB_MAX_TIMEOUT_SEC": "-5"},
			wantSub:   "JOB_MAX_TIMEOUT_SEC must be > 0",
		},
		{
			name:      "overflow JOB_MAX_TIMEOUT_SEC",
			overrides: map[string]string{"JOB_MAX_TIMEOUT_SEC": "9223372037"},
			wantSub:   "JOB_MAX_TIMEOUT_SEC must be <=",
		},
		{
			name: "stale heartbeat >= max job timeout",
			overrides: map[string]string{
				"JOB_STALE_HEARTBEAT_SEC": "600",
				"JOB_MAX_TIMEOUT_SEC":     "600",
			},
			wantSub: "must be < JOB_MAX_TIMEOUT_SEC",
		},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := config.LoadAPIFrom(mapLookup(mergeEnv(baseAPIEnv(), tc.overrides)))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if tc.noLeak != "" && strings.Contains(err.Error(), tc.noLeak) {
				t.Fatalf("error leaked sensitive value %q: %q", tc.noLeak, err.Error())
			}
		})
	}
}

func TestLoadWorkerFrom(t *testing.T) {
	t.Parallel()

	t.Run("nil lookup rejected", func(t *testing.T) {
		t.Parallel()
		if _, err := config.LoadWorkerFrom(nil); err == nil {
			t.Fatal("LoadWorkerFrom(nil) expected error, got nil")
		}
	})

	t.Run("ollama defaults match Phase 0 baselines", func(t *testing.T) {
		t.Parallel()
		cfg, err := config.LoadWorkerFrom(mapLookup(baseWorkerEnv()))
		if err != nil {
			t.Fatalf("LoadWorkerFrom() unexpected error: %v", err)
		}

		if cfg.Env != config.EnvDevelopment || cfg.LogLevel != slog.LevelInfo {
			t.Errorf("unexpected runtime defaults: env=%q level=%v", cfg.Env, cfg.LogLevel)
		}
		if cfg.GitHub.AppID != 123456 {
			t.Errorf("GitHub.AppID = %d, want 123456", cfg.GitHub.AppID)
		}
		if cfg.LLM.Provider != config.LLMProviderOllama {
			t.Errorf("LLM.Provider = %q, want %q", cfg.LLM.Provider, config.LLMProviderOllama)
		}
		if cfg.LLM.BaseURL != config.DefaultOllamaBaseURL {
			t.Errorf("LLM.BaseURL = %q, want %q", cfg.LLM.BaseURL, config.DefaultOllamaBaseURL)
		}
		if !cfg.LLM.APIKey.IsEmpty() {
			t.Errorf("LLM.APIKey expected empty for ollama default")
		}
		if cfg.LLM.Model != config.DefaultOllamaModel {
			t.Errorf("LLM.Model = %q, want %q", cfg.LLM.Model, config.DefaultOllamaModel)
		}
		if cfg.LLM.NumCtx != 8192 {
			t.Errorf("LLM.NumCtx = %d, want 8192", cfg.LLM.NumCtx)
		}
		if cfg.LLM.TurnTimeout != 90*time.Second {
			t.Errorf("LLM.TurnTimeout = %v, want 90s", cfg.LLM.TurnTimeout)
		}
		if cfg.Sandbox.CPUCores != 1.0 || cfg.Sandbox.NanoCPUs() != 1_000_000_000 {
			t.Errorf("Sandbox.CPUCores=%v NanoCPUs=%d, want 1.0 / 1000000000", cfg.Sandbox.CPUCores, cfg.Sandbox.NanoCPUs())
		}
		if cfg.Sandbox.MemoryMB != 1024 || cfg.Sandbox.MemoryBytes() != 1<<30 {
			t.Errorf("Sandbox.MemoryMB=%d Bytes=%d, want 1024 / %d", cfg.Sandbox.MemoryMB, cfg.Sandbox.MemoryBytes(), int64(1<<30))
		}
		if cfg.Sandbox.PidsLimit != 256 {
			t.Errorf("Sandbox.PidsLimit = %d, want 256", cfg.Sandbox.PidsLimit)
		}
		if cfg.Sandbox.MaxRetries != 3 {
			t.Errorf("Sandbox.MaxRetries = %d, want 3", cfg.Sandbox.MaxRetries)
		}
		if cfg.JobHeartbeatInterval != 30*time.Second {
			t.Errorf("JobHeartbeatInterval = %v, want 30s", cfg.JobHeartbeatInterval)
		}
		if cfg.JobMaxTimeout != 1200*time.Second {
			t.Errorf("JobMaxTimeout = %v, want 1200s", cfg.JobMaxTimeout)
		}
	})

	t.Run("openai provider with fractional CPU cores", func(t *testing.T) {
		t.Parallel()
		env := mergeEnv(baseWorkerEnv(), map[string]string{
			"LLM_PROVIDER":      "openai",
			"LLM_API_KEY":       "sk-test-cloud-key",
			"LLM_MODEL":         "gpt-4.1-mini",
			"LLM_NUM_CTX":       "16384",
			"SANDBOX_CPU_CORES": "0.5",
			"SANDBOX_MEMORY_MB": "512",
			"DOCKER_HOST":       "unix:///var/run/docker.sock",
		})
		cfg, err := config.LoadWorkerFrom(mapLookup(env))
		if err != nil {
			t.Fatalf("LoadWorkerFrom() unexpected error: %v", err)
		}
		if cfg.LLM.Provider != config.LLMProviderOpenAI {
			t.Errorf("LLM.Provider = %q, want openai", cfg.LLM.Provider)
		}
		if cfg.LLM.BaseURL != config.DefaultOpenAIBaseURL {
			t.Errorf("LLM.BaseURL = %q, want %q", cfg.LLM.BaseURL, config.DefaultOpenAIBaseURL)
		}
		if cfg.Sandbox.NanoCPUs() != 500_000_000 {
			t.Errorf("Sandbox.NanoCPUs() = %d, want 500000000", cfg.Sandbox.NanoCPUs())
		}
		if cfg.Sandbox.MemoryBytes() != 512*1024*1024 {
			t.Errorf("Sandbox.MemoryBytes() = %d, want %d", cfg.Sandbox.MemoryBytes(), int64(512*1024*1024))
		}
		if cfg.Sandbox.DockerHost != "unix:///var/run/docker.sock" {
			t.Errorf("Sandbox.DockerHost = %q", cfg.Sandbox.DockerHost)
		}
	})

	errorCases := []struct {
		name      string
		overrides map[string]string
		wantSub   string
		noLeak    string
	}{
		{
			name:      "missing DATABASE_URL",
			overrides: map[string]string{"DATABASE_URL": "__UNSET__"},
			wantSub:   "DATABASE_URL is required",
		},
		{
			name:      "REDIS_ADDR with URL scheme rejected without leaking secret",
			overrides: map[string]string{"REDIS_ADDR": "redis://:worker-redis-secret@localhost:6379"},
			wantSub:   "REDIS_ADDR must be in host:port format",
			noLeak:    "worker-redis-secret",
		},
		{
			name:      "missing GITHUB_APP_ID",
			overrides: map[string]string{"GITHUB_APP_ID": ""},
			wantSub:   "GITHUB_APP_ID is required",
		},
		{
			name:      "non-numeric GITHUB_APP_ID",
			overrides: map[string]string{"GITHUB_APP_ID": "not-an-id"},
			wantSub:   "GITHUB_APP_ID must be a valid integer",
		},
		{
			name:      "non-positive GITHUB_APP_ID",
			overrides: map[string]string{"GITHUB_APP_ID": "0"},
			wantSub:   "GITHUB_APP_ID must be > 0",
		},
		{
			name:      "missing GITHUB_PRIVATE_KEY_PATH",
			overrides: map[string]string{"GITHUB_PRIVATE_KEY_PATH": ""},
			wantSub:   "GITHUB_PRIVATE_KEY_PATH is required",
		},
		{
			name:      "invalid LLM_PROVIDER",
			overrides: map[string]string{"LLM_PROVIDER": "anthropic"},
			wantSub:   "LLM_PROVIDER must be",
		},
		{
			name: "openai requires LLM_API_KEY",
			overrides: map[string]string{
				"LLM_PROVIDER": "openai",
				"LLM_MODEL":    "gpt-4.1",
			},
			wantSub: "LLM_API_KEY is required when LLM_PROVIDER=openai",
		},
		{
			name: "openai requires LLM_MODEL",
			overrides: map[string]string{
				"LLM_PROVIDER": "openai",
				"LLM_API_KEY":  "sk-test-key",
			},
			wantSub: "LLM_MODEL is required when LLM_PROVIDER=openai",
		},
		{
			name:      "invalid LLM_BASE_URL scheme",
			overrides: map[string]string{"LLM_BASE_URL": "ftp://localhost:11434"},
			wantSub:   "LLM_BASE_URL invalid",
		},
		{
			name:      "LLM_BASE_URL empty host with port",
			overrides: map[string]string{"LLM_BASE_URL": "http://:11434"},
			wantSub:   "non-empty host",
		},
		{
			name:      "LLM_BASE_URL port out of range",
			overrides: map[string]string{"LLM_BASE_URL": "http://localhost:99999"},
			wantSub:   "invalid port",
		},
		{
			name:      "LLM_BASE_URL port zero",
			overrides: map[string]string{"LLM_BASE_URL": "http://localhost:0"},
			wantSub:   "invalid port",
		},
		{
			name:      "LLM_BASE_URL embedded credentials rejected without leak",
			overrides: map[string]string{"LLM_BASE_URL": "https://user:llm-url-secret@llm.internal/v1"},
			wantSub:   "must not contain embedded credentials",
			noLeak:    "llm-url-secret",
		},
		{
			name:      "LLM_BASE_URL parse failure with credentials does not leak secret",
			overrides: map[string]string{"LLM_BASE_URL": "https://user:llm-badport-secret@llm.internal:badport/v1"},
			wantSub:   "LLM_BASE_URL invalid",
			noLeak:    "llm-badport-secret",
		},
		{
			name:      "LLM_NUM_CTX below 4096",
			overrides: map[string]string{"LLM_NUM_CTX": "2048"},
			wantSub:   "LLM_NUM_CTX must be >= 4096",
		},
		{
			name:      "LLM_TURN_TIMEOUT_SEC <= 0",
			overrides: map[string]string{"LLM_TURN_TIMEOUT_SEC": "0"},
			wantSub:   "LLM_TURN_TIMEOUT_SEC must be > 0",
		},
		{
			name:      "LLM_TURN_TIMEOUT_SEC duration overflow",
			overrides: map[string]string{"LLM_TURN_TIMEOUT_SEC": "9223372037"},
			wantSub:   "LLM_TURN_TIMEOUT_SEC must be <=",
		},
		{
			name:      "SANDBOX_CPU_CORES <= 0",
			overrides: map[string]string{"SANDBOX_CPU_CORES": "0"},
			wantSub:   "SANDBOX_CPU_CORES must be > 0",
		},
		{
			name:      "SANDBOX_CPU_CORES negative",
			overrides: map[string]string{"SANDBOX_CPU_CORES": "-0.5"},
			wantSub:   "SANDBOX_CPU_CORES must be > 0",
		},
		{
			name:      "SANDBOX_CPU_CORES below Docker minimum",
			overrides: map[string]string{"SANDBOX_CPU_CORES": "0.001"},
			wantSub:   "SANDBOX_CPU_CORES must be >= 0.01",
		},
		{
			name:      "SANDBOX_CPU_CORES NaN",
			overrides: map[string]string{"SANDBOX_CPU_CORES": "NaN"},
			wantSub:   "SANDBOX_CPU_CORES must be finite",
		},
		{
			name:      "SANDBOX_CPU_CORES Inf",
			overrides: map[string]string{"SANDBOX_CPU_CORES": "Inf"},
			wantSub:   "SANDBOX_CPU_CORES must be finite",
		},
		{
			name:      "SANDBOX_CPU_CORES above max",
			overrides: map[string]string{"SANDBOX_CPU_CORES": "2048"},
			wantSub:   "SANDBOX_CPU_CORES must be <= 1024",
		},
		{
			name:      "SANDBOX_MEMORY_MB < 128",
			overrides: map[string]string{"SANDBOX_MEMORY_MB": "64"},
			wantSub:   "SANDBOX_MEMORY_MB must be >= 128",
		},
		{
			name:      "SANDBOX_PIDS_LIMIT <= 0",
			overrides: map[string]string{"SANDBOX_PIDS_LIMIT": "0"},
			wantSub:   "SANDBOX_PIDS_LIMIT must be > 0",
		},
		{
			name:      "SANDBOX_MAX_RETRIES < 1",
			overrides: map[string]string{"SANDBOX_MAX_RETRIES": "0"},
			wantSub:   "SANDBOX_MAX_RETRIES must be >= 1",
		},
		{
			name:      "JOB_HEARTBEAT_INTERVAL_SEC <= 0",
			overrides: map[string]string{"JOB_HEARTBEAT_INTERVAL_SEC": "0"},
			wantSub:   "JOB_HEARTBEAT_INTERVAL_SEC must be > 0",
		},
		{
			name:      "JOB_HEARTBEAT_INTERVAL_SEC duration overflow",
			overrides: map[string]string{"JOB_HEARTBEAT_INTERVAL_SEC": "9223372037"},
			wantSub:   "JOB_HEARTBEAT_INTERVAL_SEC must be <=",
		},
		{
			name: "heartbeat >= max job timeout",
			overrides: map[string]string{
				"JOB_HEARTBEAT_INTERVAL_SEC": "120",
				"JOB_MAX_TIMEOUT_SEC":        "120",
			},
			wantSub: "JOB_HEARTBEAT_INTERVAL_SEC (120) must be < JOB_MAX_TIMEOUT_SEC (120)",
		},
		{
			name: "turn timeout > max job timeout",
			overrides: map[string]string{
				"LLM_TURN_TIMEOUT_SEC": "300",
				"JOB_MAX_TIMEOUT_SEC":  "120",
			},
			wantSub: "LLM_TURN_TIMEOUT_SEC (300) must be <= JOB_MAX_TIMEOUT_SEC (120)",
		},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := config.LoadWorkerFrom(mapLookup(mergeEnv(baseWorkerEnv(), tc.overrides)))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if tc.noLeak != "" && strings.Contains(err.Error(), tc.noLeak) {
				t.Fatalf("error leaked sensitive value %q: %q", tc.noLeak, err.Error())
			}
		})
	}
}

func TestSecretAndDSNRedaction(t *testing.T) {
	t.Parallel()

	const (
		pgPass        = "super-secret-pg-password"
		pgQueryPass   = "super-secret-query-pass"
		pgSSLPass     = "super-secret-ssl-pass"
		redisPass     = "super-secret-redis-password"
		webhookSecret = "whsec_live_super_secret_98765"
		llmAPIKey     = "sk-live-super-secret-api-key-12345"
	)

	dsnWithSecrets := fmt.Sprintf(
		"postgres://graft:%s@localhost:5432/graft?password=%s&sslpassword=%s&sslmode=disable",
		pgPass,
		pgQueryPass,
		pgSSLPass,
	)

	apiCfg, err := config.LoadAPIFrom(mapLookup(map[string]string{
		"DATABASE_URL":          dsnWithSecrets,
		"REDIS_PASSWORD":        redisPass,
		"GITHUB_WEBHOOK_SECRET": webhookSecret,
	}))
	if err != nil {
		t.Fatalf("LoadAPIFrom() unexpected error: %v", err)
	}

	workerCfg, err := config.LoadWorkerFrom(mapLookup(map[string]string{
		"DATABASE_URL":            dsnWithSecrets,
		"REDIS_PASSWORD":          redisPass,
		"GITHUB_APP_ID":           "42",
		"GITHUB_PRIVATE_KEY_PATH": "./secrets/app.pem",
		"LLM_PROVIDER":            "openai",
		"LLM_API_KEY":             llmAPIKey,
		"LLM_MODEL":               "gpt-4.1",
	}))
	if err != nil {
		t.Fatalf("LoadWorkerFrom() unexpected error: %v", err)
	}

	assertNoLeaks := func(t *testing.T, label, output string, forbidden ...string) {
		t.Helper()
		for _, secret := range forbidden {
			if strings.Contains(output, secret) {
				t.Errorf("%s leaked secret %q in output: %s", label, secret, output)
			}
		}
		if !strings.Contains(output, "[REDACTED]") {
			t.Errorf("%s expected [REDACTED] marker in output: %s", label, output)
		}
	}

	var apiJSONLog, apiTextLog bytes.Buffer
	slog.New(slog.NewJSONHandler(&apiJSONLog, nil)).Info("api config", "config", apiCfg)
	slog.New(slog.NewTextHandler(&apiTextLog, nil)).Info("api config", "config", apiCfg)
	apiMarshaled, err := json.Marshal(apiCfg)
	if err != nil {
		t.Fatalf("json.Marshal(apiCfg) error: %v", err)
	}

	apiOutputs := map[string]string{
		"APIConfig.String":       apiCfg.String(),
		"APIConfig.%v":           fmt.Sprintf("%v", apiCfg),
		"APIConfig.%+v":          fmt.Sprintf("%+v", apiCfg),
		"APIConfig.%#v":          fmt.Sprintf("%#v", apiCfg),
		"APIConfig.slog.JSON":    apiJSONLog.String(),
		"APIConfig.slog.Text":    apiTextLog.String(),
		"APIConfig.json.Marshal": string(apiMarshaled),
	}
	for name, out := range apiOutputs {
		assertNoLeaks(t, name, out, pgPass, pgQueryPass, pgSSLPass, redisPass, webhookSecret)
		if !strings.Contains(out, "localhost:5432/graft") {
			t.Errorf("%s should preserve non-secret DSN host/db, got: %s", name, out)
		}
	}

	var workerJSONLog, workerTextLog bytes.Buffer
	slog.New(slog.NewJSONHandler(&workerJSONLog, nil)).Info("worker config", "config", workerCfg)
	slog.New(slog.NewTextHandler(&workerTextLog, nil)).Info("worker config", "config", workerCfg)
	workerMarshaled, err := json.Marshal(workerCfg)
	if err != nil {
		t.Fatalf("json.Marshal(workerCfg) error: %v", err)
	}

	workerOutputs := map[string]string{
		"WorkerConfig.String":       workerCfg.String(),
		"WorkerConfig.%v":           fmt.Sprintf("%v", workerCfg),
		"WorkerConfig.%+v":          fmt.Sprintf("%+v", workerCfg),
		"WorkerConfig.%#v":          fmt.Sprintf("%#v", workerCfg),
		"WorkerConfig.slog.JSON":    workerJSONLog.String(),
		"WorkerConfig.slog.Text":    workerTextLog.String(),
		"WorkerConfig.json.Marshal": string(workerMarshaled),
	}
	for name, out := range workerOutputs {
		assertNoLeaks(t, name, out, pgPass, pgQueryPass, pgSSLPass, redisPass, llmAPIKey)
		if !strings.Contains(out, "localhost:5432/graft") {
			t.Errorf("%s should preserve non-secret DSN host/db, got: %s", name, out)
		}
	}

	// Explicitly exercise GoString() on Secret and DSN directly.
	assertNoLeaks(t, "Secret.%#v", fmt.Sprintf("%#v", apiCfg.Webhook.Secret), webhookSecret)
	assertNoLeaks(t, "DSN.%#v", fmt.Sprintf("%#v", apiCfg.DatabaseURL), pgPass, pgQueryPass, pgSSLPass)

	// Malformed, opaque, or unparseable-query DSNs must fail closed and never leak raw contents.
	failClosedCases := []struct {
		name   string
		dsn    config.DSN
		secret string
	}{
		{
			name:   "unparseable URL",
			dsn:    config.DSN("://broken-secret-value"),
			secret: "broken-secret-value",
		},
		{
			name:   "opaque URL without double slash",
			dsn:    config.DSN("postgres:user:opaque-secret-pass@host/db"),
			secret: "opaque-secret-pass",
		},
		{
			name:   "invalid percent escape in query",
			dsn:    config.DSN("postgres://graft@localhost:5432/graft?password=raw%ZZsecret&sslmode=disable"),
			secret: "raw%ZZsecret",
		},
		{
			name:   "semicolon query separator",
			dsn:    config.DSN("postgres://graft@localhost:5432/graft?sslmode=disable;password=semi-secret-pass"),
			secret: "semi-secret-pass",
		},
		{
			name:   "unencoded hash in password causing fragment ambiguity",
			dsn:    config.DSN("postgres://graft:5432#frag-secret@localhost:5432/graft"),
			secret: "frag-secret",
		},
		{
			name:   "unencoded slash and @ in path",
			dsn:    config.DSN("postgres://graft:path-secret/db@localhost:5432/graft"),
			secret: "path-secret",
		},
		{
			name:   "unencoded question mark and @ in query",
			dsn:    config.DSN("postgres://graft:q-secret?foo@localhost:5432/graft"),
			secret: "q-secret",
		},
	}
	for _, tc := range failClosedCases {
		for _, out := range []string{tc.dsn.String(), fmt.Sprintf("%#v", tc.dsn)} {
			if out != "[REDACTED]" {
				t.Errorf("%s: got %q, want [REDACTED]", tc.name, out)
			}
			if strings.Contains(out, tc.secret) {
				t.Errorf("%s leaked %q in %q", tc.name, tc.secret, out)
			}
		}
	}

	// Empty secret and empty DSN stay empty rather than reporting [REDACTED].
	if got := config.Secret("").String(); got != "" {
		t.Errorf("empty Secret.String() = %q, want empty", got)
	}
	if got := config.DSN("").String(); got != "" {
		t.Errorf("empty DSN.String() = %q, want empty", got)
	}
}

func TestRuntimeConfigNewLogger(t *testing.T) {
	t.Parallel()

	var prodBuf bytes.Buffer
	prodLogger := (config.RuntimeConfig{Env: config.EnvProduction, LogLevel: slog.LevelWarn}).NewLogger(&prodBuf)
	prodLogger.Info("filtered-out")
	prodLogger.Warn("visible-warning", "key", "value")
	if strings.Contains(prodBuf.String(), "filtered-out") {
		t.Errorf("expected info log to be filtered at warn level: %s", prodBuf.String())
	}
	if !strings.HasPrefix(strings.TrimSpace(prodBuf.String()), "{") {
		t.Errorf("expected JSON output in production, got: %s", prodBuf.String())
	}

	var devBuf bytes.Buffer
	devLogger := (config.RuntimeConfig{Env: config.EnvDevelopment, LogLevel: slog.LevelDebug}).NewLogger(&devBuf)
	devLogger.Debug("dev-debug")
	if !strings.Contains(devBuf.String(), "msg=dev-debug") {
		t.Errorf("expected text log in development, got: %s", devBuf.String())
	}
}

func TestEnvExampleCompatibility(t *testing.T) {
	t.Parallel()

	f, err := os.Open(filepath.Join("..", "..", ".env.example"))
	if err != nil {
		t.Fatalf("open .env.example: %v", err)
	}
	defer func() {
		_ = f.Close()
	}()

	env := make(map[string]string)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		env[strings.TrimSpace(key)] = strings.TrimSpace(val)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan .env.example: %v", err)
	}

	// Populate only the intentionally blank required credentials in .env.example.
	env["GITHUB_WEBHOOK_SECRET"] = "whsec_from_env_example_test"
	env["GITHUB_APP_ID"] = "999999"

	apiCfg, err := config.LoadAPIFrom(mapLookup(env))
	if err != nil {
		t.Fatalf("LoadAPIFrom(.env.example) failed: %v", err)
	}
	if apiCfg.HTTPAddr != ":8080" || apiCfg.JobMaxTimeout != 1200*time.Second {
		t.Errorf("unexpected API config parsed from .env.example: %s", apiCfg.String())
	}

	workerCfg, err := config.LoadWorkerFrom(mapLookup(env))
	if err != nil {
		t.Fatalf("LoadWorkerFrom(.env.example) failed: %v", err)
	}
	if workerCfg.LLM.NumCtx != 8192 || workerCfg.LLM.TurnTimeout != 90*time.Second ||
		workerCfg.Sandbox.CPUCores != 1.0 || workerCfg.Sandbox.MemoryMB != 1024 ||
		workerCfg.Sandbox.PidsLimit != 256 || workerCfg.Sandbox.MaxRetries != 3 {
		t.Errorf("unexpected Worker config parsed from .env.example: %s", workerCfg.String())
	}
}
