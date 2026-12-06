package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/HaroldHF/Graft/internal/store"
)

const (
	defaultReaperInterval       = 30 * time.Second
	defaultReaperTickTimeout    = 30 * time.Second
	defaultReaperCleanupTimeout = 15 * time.Second
)

// StaleJobReaper periodically marks stale active jobs and timed-out jobs as
// TIMEOUT / REAPED_TIMEOUT via store.JobReaperStore (FR-02, T-08).
type StaleJobReaper struct {
	store          store.JobReaperStore
	staleHeartbeat time.Duration
	maxTimeout     time.Duration
	interval       time.Duration
	tickTimeout    time.Duration
	cleanupTimeout time.Duration
	now            func() time.Time
	logger         *slog.Logger
	onReaped       func(ctx context.Context, jobs []store.Job)
}

// NewStaleJobReaper validates reaper settings and returns a StaleJobReaper.
func NewStaleJobReaper(
	reaperStore store.JobReaperStore,
	staleHeartbeat, maxTimeout, interval time.Duration,
	logger *slog.Logger,
) (*StaleJobReaper, error) {
	if reaperStore == nil {
		return nil, errors.New("reaper store is required")
	}
	if staleHeartbeat <= 0 {
		return nil, fmt.Errorf("stale heartbeat duration must be > 0, got %s", staleHeartbeat)
	}
	if maxTimeout <= 0 {
		return nil, fmt.Errorf("max timeout duration must be > 0, got %s", maxTimeout)
	}
	if staleHeartbeat >= maxTimeout {
		return nil, fmt.Errorf("stale heartbeat (%s) must be < max timeout (%s)", staleHeartbeat, maxTimeout)
	}
	if interval <= 0 {
		interval = resolveReaperInterval(staleHeartbeat)
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	return &StaleJobReaper{
		store:          reaperStore,
		staleHeartbeat: staleHeartbeat,
		maxTimeout:     maxTimeout,
		interval:       interval,
		tickTimeout:    defaultReaperTickTimeout,
		cleanupTimeout: defaultReaperCleanupTimeout,
		now:            time.Now,
		logger:         logger,
	}, nil
}

func resolveReaperInterval(staleHeartbeat time.Duration) time.Duration {
	if staleHeartbeat <= 0 {
		return defaultReaperInterval
	}
	half := staleHeartbeat / 2
	if half > 0 && half < defaultReaperInterval {
		return half
	}
	return defaultReaperInterval
}

// RunOnce executes a single stale-job reaping pass against PostgreSQL.
// Any already-committed jobs returned alongside a partial-batch error are still
// logged and forwarded to onReaped with a fresh bounded cleanup context before
// returning the error.
func (r *StaleJobReaper) RunOnce(ctx context.Context) ([]store.Job, error) {
	if ctx == nil {
		return nil, errors.New("nil context")
	}
	tickCtx, cancel := context.WithTimeout(ctx, r.tickTimeout)
	defer cancel()

	now := r.now().UTC()
	staleBefore := now.Add(-r.staleHeartbeat)
	maxTimeoutBefore := now.Add(-r.maxTimeout)

	reaped, err := r.store.ReapStaleJobs(tickCtx, staleBefore, maxTimeoutBefore, now)
	if len(reaped) > 0 {
		cleanupTimeout := r.cleanupTimeout
		if cleanupTimeout <= 0 {
			cleanupTimeout = defaultReaperCleanupTimeout
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cleanupCancel()

		for _, job := range reaped {
			r.logger.WarnContext(cleanupCtx, "reaped stale or timed-out job",
				"job_id", job.ID,
				"repository_id", job.RepositoryID,
				"status", job.Status,
				"error_code", job.ErrorCode,
				"error_message", job.ErrorMessage,
			)
		}
		if r.onReaped != nil {
			r.onReaped(cleanupCtx, reaped)
		}
	}
	if err != nil {
		return reaped, fmt.Errorf("reap stale jobs: %w", err)
	}
	return reaped, nil
}

// Run executes the reaper on every interval tick until ctx is canceled.
func (r *StaleJobReaper) Run(ctx context.Context) {
	if ctx == nil || ctx.Err() != nil {
		return
	}
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			if _, err := r.RunOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
				r.logger.ErrorContext(ctx, "stale-job reaper pass failed", "err", err)
			}
		}
	}
}
