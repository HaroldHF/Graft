package ast

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestDefaultConfigValid(t *testing.T) {
	t.Parallel()

	cfg := DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() unexpected error: %v", err)
	}
	if cfg.MaxFileBytes != DefaultMaxFileBytes {
		t.Errorf("MaxFileBytes = %d, want %d", cfg.MaxFileBytes, DefaultMaxFileBytes)
	}
	if cfg.MaxWorkers < 1 || cfg.MaxWorkers > DefaultMaxWorkersCap {
		t.Errorf("MaxWorkers = %d, want in [1, %d]", cfg.MaxWorkers, DefaultMaxWorkersCap)
	}
	if cfg.ParseTimeout != DefaultParseTimeout {
		t.Errorf("ParseTimeout = %v, want %v", cfg.ParseTimeout, DefaultParseTimeout)
	}
	if cfg.MemoryBudgetBytes != DefaultMemoryBudgetBytes {
		t.Errorf("MemoryBudgetBytes = %d, want %d", cfg.MemoryBudgetBytes, DefaultMemoryBudgetBytes)
	}
	if cfg.MaxFiles != DefaultMaxFiles {
		t.Errorf("MaxFiles = %d, want %d", cfg.MaxFiles, DefaultMaxFiles)
	}
	if cfg.MaxTotalSymbols != DefaultMaxTotalSymbols {
		t.Errorf("MaxTotalSymbols = %d, want %d", cfg.MaxTotalSymbols, DefaultMaxTotalSymbols)
	}

	// DefaultIgnoredDirs must return a fresh slice so caller mutations do not leak.
	d1 := DefaultIgnoredDirs()
	d1[0] = "mutated"
	d2 := DefaultIgnoredDirs()
	if d2[0] != ".git" {
		t.Fatalf("DefaultIgnoredDirs() shared underlying slice: got %q", d2[0])
	}
}

func TestConfigValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		mutate        func(*Config)
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name:    "default config valid",
			mutate:  func(_ *Config) {},
			wantErr: false,
		},
		{
			name: "max file bytes at 1 MiB hard cap valid",
			mutate: func(c *Config) {
				c.MaxFileBytes = HardMaxFileBytes
			},
			wantErr: false,
		},
		{
			name: "max file bytes zero rejected",
			mutate: func(c *Config) {
				c.MaxFileBytes = 0
			},
			wantErr:       true,
			wantErrSubstr: "MaxFileBytes must be in",
		},
		{
			name: "max file bytes exceeding 1 MiB rejected",
			mutate: func(c *Config) {
				c.MaxFileBytes = HardMaxFileBytes + 1
			},
			wantErr:       true,
			wantErrSubstr: "MaxFileBytes must be in",
		},
		{
			name: "max workers zero rejected",
			mutate: func(c *Config) {
				c.MaxWorkers = 0
			},
			wantErr:       true,
			wantErrSubstr: "MaxWorkers must be in",
		},
		{
			name: "max workers above hard cap rejected",
			mutate: func(c *Config) {
				c.MaxWorkers = HardMaxWorkers + 1
			},
			wantErr:       true,
			wantErrSubstr: "MaxWorkers must be in",
		},
		{
			name: "parse timeout zero rejected",
			mutate: func(c *Config) {
				c.ParseTimeout = 0
			},
			wantErr:       true,
			wantErrSubstr: "ParseTimeout must be in",
		},
		{
			name: "parse timeout exceeding max rejected",
			mutate: func(c *Config) {
				c.ParseTimeout = MaxParseTimeout + time.Second
			},
			wantErr:       true,
			wantErrSubstr: "ParseTimeout must be in",
		},
		{
			name: "memory budget below min rejected",
			mutate: func(c *Config) {
				c.MemoryBudgetBytes = MinMemoryBudgetBytes - 1
			},
			wantErr:       true,
			wantErrSubstr: "MemoryBudgetBytes must be in",
		},
		{
			name: "memory budget above hard cap rejected",
			mutate: func(c *Config) {
				c.MemoryBudgetBytes = HardMemoryBudgetBytes + 1
			},
			wantErr:       true,
			wantErrSubstr: "MemoryBudgetBytes must be in",
		},
		{
			name: "aggregate worker memory budget at 1 GiB valid",
			mutate: func(c *Config) {
				c.MaxWorkers = 4
				c.MemoryBudgetBytes = HardMemoryBudgetBytes // 4 * 256 MiB = 1 GiB
			},
			wantErr: false,
		},
		{
			name: "aggregate worker memory budget exceeding 1 GiB rejected",
			mutate: func(c *Config) {
				c.MaxWorkers = 8
				c.MemoryBudgetBytes = HardMemoryBudgetBytes // 8 * 256 MiB = 2 GiB > 1 GiB
			},
			wantErr:       true,
			wantErrSubstr: "aggregate worker memory budget",
		},
		{
			name: "max files zero rejected",
			mutate: func(c *Config) {
				c.MaxFiles = 0
			},
			wantErr:       true,
			wantErrSubstr: "MaxFiles must be in",
		},
		{
			name: "max files above hard cap rejected",
			mutate: func(c *Config) {
				c.MaxFiles = HardMaxFiles + 1
			},
			wantErr:       true,
			wantErrSubstr: "MaxFiles must be in",
		},
		{
			name: "max total symbols zero rejected",
			mutate: func(c *Config) {
				c.MaxTotalSymbols = 0
			},
			wantErr:       true,
			wantErrSubstr: "MaxTotalSymbols must be in",
		},
		{
			name: "max total symbols above hard cap rejected",
			mutate: func(c *Config) {
				c.MaxTotalSymbols = HardMaxTotalSymbols + 1
			},
			wantErr:       true,
			wantErrSubstr: "MaxTotalSymbols must be in",
		},
		{
			name: "ignored dir empty rejected",
			mutate: func(c *Config) {
				c.IgnoredDirs = []string{"   "}
			},
			wantErr:       true,
			wantErrSubstr: "IgnoredDirs[0]",
		},
		{
			name: "ignored dir with slash rejected",
			mutate: func(c *Config) {
				c.IgnoredDirs = []string{"foo/bar"}
			},
			wantErr:       true,
			wantErrSubstr: "IgnoredDirs[0]",
		},
		{
			name: "ignored dir with traversal rejected",
			mutate: func(c *Config) {
				c.IgnoredDirs = []string{".."}
			},
			wantErr:       true,
			wantErrSubstr: "IgnoredDirs[0]",
		},
		{
			name: "ignored dir with NUL rejected",
			mutate: func(c *Config) {
				c.IgnoredDirs = []string{"bad\x00dir"}
			},
			wantErr:       true,
			wantErrSubstr: "IgnoredDirs[0]",
		},
		{
			name: "ignored dir with trailing dot rejected",
			mutate: func(c *Config) {
				c.IgnoredDirs = []string{"build."}
			},
			wantErr:       true,
			wantErrSubstr: "IgnoredDirs[0]",
		},
		{
			name: "ignored dir with trailing space rejected",
			mutate: func(c *Config) {
				c.IgnoredDirs = []string{"build "}
			},
			wantErr:       true,
			wantErrSubstr: "IgnoredDirs[0]",
		},
		{
			name: "ignored dir with only dots rejected",
			mutate: func(c *Config) {
				c.IgnoredDirs = []string{"..."}
			},
			wantErr:       true,
			wantErrSubstr: "IgnoredDirs[0]",
		},
		{
			name: "ignored dir with colon rejected",
			mutate: func(c *Config) {
				c.IgnoredDirs = []string{"foo:bar"}
			},
			wantErr:       true,
			wantErrSubstr: "IgnoredDirs[0]",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := DefaultConfig()
			tc.mutate(&cfg)

			_, err := NewIndexer(cfg)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("NewIndexer() expected error containing %q, got nil", tc.wantErrSubstr)
				}
				if !errors.Is(err, ErrInvalidConfig) {
					t.Errorf("NewIndexer() error = %v, want errors.Is(ErrInvalidConfig)", err)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Errorf("NewIndexer() error = %q, want substring %q", err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewIndexer() unexpected error: %v", err)
			}
		})
	}
}

func TestConfigValidateJoinsAllErrors(t *testing.T) {
	t.Parallel()

	cfg := Config{
		MaxFileBytes:      0,
		MaxWorkers:        0,
		ParseTimeout:      0,
		MemoryBudgetBytes: 0,
		MaxFiles:          0,
		MaxTotalSymbols:   0,
		IgnoredDirs:       []string{"bad/dir"},
	}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected multi-field validation error, got nil")
	}
	for _, want := range []string{"MaxFileBytes", "MaxWorkers", "ParseTimeout", "MemoryBudgetBytes", "MaxFiles", "MaxTotalSymbols", "IgnoredDirs[0]"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("expected error to mention %q, got: %v", want, err)
		}
	}
}

func TestConfigLogValue(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	logger.Info("ast_config", "cfg", DefaultConfig())

	out := buf.String()
	for _, key := range []string{"max_file_bytes", "max_workers", "parse_timeout", "memory_budget_bytes", "max_files", "max_total_symbols", "ignored_dirs_count"} {
		if !strings.Contains(out, key) {
			t.Errorf("expected slog JSON output to contain %q, got: %s", key, out)
		}
	}
}
