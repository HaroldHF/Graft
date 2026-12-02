package store

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// RepositoryStore defines repository lookup and configuration persistence operations.
type RepositoryStore interface {
	UpsertRepository(ctx context.Context, params UpsertRepositoryParams) (Repository, error)
	GetRepositoryByGitHubID(ctx context.Context, githubRepoID int64) (Repository, error)
	GetRepositoryByID(ctx context.Context, id uuid.UUID) (Repository, error)
}

// WebhookStore defines the persistence contract required by the webhook ingestion handler.
type WebhookStore interface {
	GetRepositoryByGitHubID(ctx context.Context, githubRepoID int64) (Repository, error)
	RegisterWebhookAndCreateJob(ctx context.Context, params RegisterWebhookJobParams) (Job, error)
	TransitionJobStatus(ctx context.Context, params TransitionJobParams) (Job, error)
}

// JobExecutionStore defines the persistence contract required by worker execution.
type JobExecutionStore interface {
	GetRepositoryByID(ctx context.Context, id uuid.UUID) (Repository, error)
	GetJob(ctx context.Context, jobID uuid.UUID) (Job, error)
	TransitionJobStatus(ctx context.Context, params TransitionJobParams) (Job, error)
	TouchJobHeartbeat(ctx context.Context, jobID uuid.UUID, heartbeatAt time.Time) error
}

// JobReaperStore defines the persistence contract required by the stale-job reaper.
// If a later batch fails after earlier batches committed, implementations return the
// already-committed jobs alongside the error so callers can still clean up orphaned containers.
type JobReaperStore interface {
	ReapStaleJobs(ctx context.Context, staleBefore, maxTimeoutBefore, now time.Time) ([]Job, error)
}

// JobReaderStore defines read-only job and audit-event queries for API/dashboard endpoints.
type JobReaderStore interface {
	GetJob(ctx context.Context, jobID uuid.UUID) (Job, error)
	ListJobEvents(ctx context.Context, jobID uuid.UUID, limit int32) ([]JobEvent, error)
}

var (
	_ RepositoryStore   = (*Store)(nil)
	_ WebhookStore      = (*Store)(nil)
	_ JobExecutionStore = (*Store)(nil)
	_ JobReaperStore    = (*Store)(nil)
	_ JobReaderStore    = (*Store)(nil)
)
