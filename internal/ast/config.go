package ast

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"time"
)

// Guardrail defaults and hard bounds grounded in Spike 002, ADR-003, NFR-05, NFR-06, and T-06.
const (
	// DefaultMaxFileBytes is the default pre-parse per-file size limit (512 KiB).
	DefaultMaxFileBytes int64 = 512 << 10
	// HardMaxFileBytes is the upper bound for MaxFileBytes (1 MiB) to prevent Worker Host OOM.
	HardMaxFileBytes int64 = 1 << 20

	// DefaultMaxWorkersCap bounds default concurrency so concurrent gotreesitter arenas
	// stay within the 128 MiB VmHWM target (NFR-05) on high-core hosts.
	DefaultMaxWorkersCap = 4
	// HardMaxWorkers caps configurable worker pool concurrency.
	HardMaxWorkers = 32

	// DefaultParseTimeout is the secondary per-file parser timeout (500ms).
	// Empirically tuned above the initial 50ms-100ms NFR-06 estimate because
	// valid 50-65 KiB Go test/handler files can exceed 100ms in gotreesitter
	// while the pre-parse 512 KiB byte cap remains the primary OOM defense (T-06).
	DefaultParseTimeout = 500 * time.Millisecond
	// MinParseTimeout is the lowest allowed parser timeout (1 microsecond for SetTimeoutMicros).
	MinParseTimeout = time.Microsecond
	// MaxParseTimeout bounds per-file parser timeout to prevent hung workers.
	MaxParseTimeout = 10 * time.Second

	// DefaultMemoryBudgetBytes is the secondary gotreesitter internal arena budget (64 MiB).
	DefaultMemoryBudgetBytes int64 = 64 << 20
	// MinMemoryBudgetBytes is the lowest allowed gotreesitter internal arena budget (1 MiB).
	MinMemoryBudgetBytes int64 = 1 << 20
	// HardMemoryBudgetBytes is the upper bound for gotreesitter internal arena budget (256 MiB).
	HardMemoryBudgetBytes int64 = 256 << 20
	// HardAggregateMemoryBudgetBytes bounds MaxWorkers * MemoryBudgetBytes to 1 GiB
	// to protect the Worker Host from aggregate arena OOM (T-06).
	HardAggregateMemoryBudgetBytes int64 = 1 << 30

	// DefaultMaxFiles is the default maximum number of candidate files indexed per repository (T-06).
	DefaultMaxFiles = 10_000
	// HardMaxFiles is the hard upper bound on MaxFiles per repository.
	HardMaxFiles = 50_000

	// DefaultMaxTotalSymbols is the default maximum total symbols extracted per repository (T-06).
	DefaultMaxTotalSymbols = 200_000
	// HardMaxTotalSymbols is the hard upper bound on MaxTotalSymbols per repository.
	HardMaxTotalSymbols = 1_000_000

	// MaxOversizedPathsRecorded bounds IndexStats.OversizedPaths length while
	// keeping IndexStats.SkippedOversized exact.
	MaxOversizedPathsRecorded = 256

	// DefaultTokenBudget is the default Repo Map prompt token budget (NFR-06: 2,000-4,000).
	DefaultTokenBudget = 3000
	// HardTokenCeiling is the hard maximum Repo Map token ceiling (NFR-06: 6,000).
	HardTokenCeiling = 6000
)

// DefaultIgnoredDirs returns a fresh copy of the default directory names skipped
// pre-parse during repository indexing.
func DefaultIgnoredDirs() []string {
	return []string{".git", "node_modules", "vendor", "dist", "tmp"}
}

// Config configures the pure-Go Tree-sitter ASTIndexer and its Worker Host OOM guardrails.
type Config struct {
	// MaxFileBytes is the pre-parse byte cap per file (default 512 KiB, max 1 MiB).
	MaxFileBytes int64
	// MaxWorkers bounds concurrent file parses (default min(NumCPU, 4), max 32).
	MaxWorkers int
	// ParseTimeout is the secondary per-file timeout passed to SetTimeoutMicros (default 500ms).
	ParseTimeout time.Duration
	// MemoryBudgetBytes is the secondary per-file arena budget passed to SetMemoryBudgetBytes (default 64 MiB).
	MemoryBudgetBytes int64
	// MaxFiles bounds the number of supported source files indexed per IndexRepo call (default 10,000, max 50,000).
	MaxFiles int
	// MaxTotalSymbols bounds total extracted symbols per IndexRepo call (default 200,000, max 1,000,000).
	MaxTotalSymbols int
	// IgnoredDirs lists directory basenames skipped case-insensitively during traversal.
	// ".git" (and Windows 8.3 aliases like GIT~1) is always skipped regardless of this list.
	IgnoredDirs []string
}

// DefaultConfig returns a Config populated with Phase 0 validated guardrail defaults.
// MaxWorkers derives from runtime.GOMAXPROCS(0) (container-cgroup-aware in Go 1.25+)
// capped at DefaultMaxWorkersCap so 1 vCPU Linux workers stay within NFR-05 VmHWM.
func DefaultConfig() Config {
	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	if workers > DefaultMaxWorkersCap {
		workers = DefaultMaxWorkersCap
	}
	return Config{
		MaxFileBytes:      DefaultMaxFileBytes,
		MaxWorkers:        workers,
		ParseTimeout:      DefaultParseTimeout,
		MemoryBudgetBytes: DefaultMemoryBudgetBytes,
		MaxFiles:          DefaultMaxFiles,
		MaxTotalSymbols:   DefaultMaxTotalSymbols,
		IgnoredDirs:       DefaultIgnoredDirs(),
	}
}

// Validate checks all configuration fields and returns all validation failures joined.
func (c Config) Validate() error {
	var errs []error

	if c.MaxFileBytes <= 0 || c.MaxFileBytes > HardMaxFileBytes {
		errs = append(errs, fmt.Errorf("MaxFileBytes must be in [1, %d], got %d", HardMaxFileBytes, c.MaxFileBytes))
	}
	if c.MaxWorkers <= 0 || c.MaxWorkers > HardMaxWorkers {
		errs = append(errs, fmt.Errorf("MaxWorkers must be in [1, %d], got %d", HardMaxWorkers, c.MaxWorkers))
	}
	if c.ParseTimeout < MinParseTimeout || c.ParseTimeout > MaxParseTimeout {
		errs = append(errs, fmt.Errorf("ParseTimeout must be in [%s, %s], got %s", MinParseTimeout, MaxParseTimeout, c.ParseTimeout))
	}
	if c.MemoryBudgetBytes < MinMemoryBudgetBytes || c.MemoryBudgetBytes > HardMemoryBudgetBytes {
		errs = append(errs, fmt.Errorf("MemoryBudgetBytes must be in [%d, %d], got %d", MinMemoryBudgetBytes, HardMemoryBudgetBytes, c.MemoryBudgetBytes))
	}
	if c.MaxWorkers > 0 && c.MaxWorkers <= HardMaxWorkers &&
		c.MemoryBudgetBytes >= MinMemoryBudgetBytes && c.MemoryBudgetBytes <= HardMemoryBudgetBytes &&
		c.MemoryBudgetBytes > HardAggregateMemoryBudgetBytes/int64(c.MaxWorkers) {
		errs = append(errs, fmt.Errorf("aggregate worker memory budget (MaxWorkers*MemoryBudgetBytes=%d) exceeds hard limit %d",
			int64(c.MaxWorkers)*c.MemoryBudgetBytes, HardAggregateMemoryBudgetBytes))
	}
	if c.MaxFiles <= 0 || c.MaxFiles > HardMaxFiles {
		errs = append(errs, fmt.Errorf("MaxFiles must be in [1, %d], got %d", HardMaxFiles, c.MaxFiles))
	}
	if c.MaxTotalSymbols <= 0 || c.MaxTotalSymbols > HardMaxTotalSymbols {
		errs = append(errs, fmt.Errorf("MaxTotalSymbols must be in [1, %d], got %d", HardMaxTotalSymbols, c.MaxTotalSymbols))
	}
	for i, dir := range c.IgnoredDirs {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" ||
			trimmed != dir ||
			strings.ContainsAny(dir, `/\:`+"\x00") ||
			strings.HasSuffix(dir, ".") ||
			strings.TrimRight(dir, ". ") == "" ||
			dir == "." || dir == ".." {
			errs = append(errs, fmt.Errorf("IgnoredDirs[%d] (%q) must be a clean single directory name without separators, colons, or trailing dots/spaces", i, dir))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, errors.Join(errs...))
	}
	return nil
}

// LogValue implements slog.LogValuer for structured diagnostics.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Int64("max_file_bytes", c.MaxFileBytes),
		slog.Int("max_workers", c.MaxWorkers),
		slog.Duration("parse_timeout", c.ParseTimeout),
		slog.Int64("memory_budget_bytes", c.MemoryBudgetBytes),
		slog.Int("max_files", c.MaxFiles),
		slog.Int("max_total_symbols", c.MaxTotalSymbols),
		slog.Int("ignored_dirs_count", len(c.IgnoredDirs)),
	)
}
