package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/HaroldHF/Graft/internal/store/db"
	"github.com/google/uuid"
)

const reapErrorCode = "REAPED_TIMEOUT"

// ReapStaleJobs selects non-terminal jobs whose heartbeat is older than staleBefore
// or whose age exceeds maxTimeoutBefore (or per-repository max_job_timeout_sec relative to now),
// transitions them directly to TIMEOUT with error_code='REAPED_TIMEOUT', and records job_events
// in bounded per-batch transactions so row locks are released promptly.
// If a later batch fails after earlier batches committed, the already-committed jobs are returned
// alongside the error so callers can still clean up any orphaned sandbox containers.
func (s *Store) ReapStaleJobs(ctx context.Context, staleBefore, maxTimeoutBefore, now time.Time) ([]Job, error) {
	if err := s.validateReady(ctx); err != nil {
		return nil, err
	}
	staleUTC, maxTimeoutUTC, nowUTC, err := validateReapParams(staleBefore, maxTimeoutBefore, now)
	if err != nil {
		return nil, err
	}

	batchLimit := s.reapBatchLimit
	if batchLimit <= 0 {
		batchLimit = defaultReapBatchLimit
	}
	maxBatches := s.maxReapBatches
	if maxBatches <= 0 {
		maxBatches = defaultMaxReapBatches
	}

	reaped := make([]Job, 0)
	for range maxBatches {
		batch, hasMore, err := s.reapStaleBatch(ctx, staleUTC, maxTimeoutUTC, nowUTC, batchLimit)
		if err != nil {
			return reaped, err
		}
		reaped = append(reaped, batch...)
		if !hasMore {
			break
		}
	}
	return reaped, nil
}

func validateReapParams(staleBefore, maxTimeoutBefore, now time.Time) (staleUTC, maxTimeoutUTC, nowUTC time.Time, err error) {
	if staleBefore.IsZero() || maxTimeoutBefore.IsZero() || now.IsZero() {
		return time.Time{}, time.Time{}, time.Time{}, fmt.Errorf("%w: staleBefore, maxTimeoutBefore, and now must be non-zero", ErrInvalidInput)
	}
	staleUTC = staleBefore.UTC().Truncate(time.Microsecond)
	maxTimeoutUTC = maxTimeoutBefore.UTC().Truncate(time.Microsecond)
	nowUTC = now.UTC().Truncate(time.Microsecond)
	if staleUTC.After(nowUTC) {
		return time.Time{}, time.Time{}, time.Time{}, fmt.Errorf("%w: staleBefore must not be after now", ErrInvalidInput)
	}
	if maxTimeoutUTC.After(nowUTC) {
		return time.Time{}, time.Time{}, time.Time{}, fmt.Errorf("%w: maxTimeoutBefore must not be after now", ErrInvalidInput)
	}
	return staleUTC, maxTimeoutUTC, nowUTC, nil
}

func (s *Store) reapStaleBatch(ctx context.Context, staleUTC, maxTimeoutUTC, nowUTC time.Time, batchLimit int32) ([]Job, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("begin reap transaction: %w", s.sanitizeErr(err))
	}
	committed := false
	defer rollbackTx(ctx, tx, &committed)

	q := s.queries.WithTx(tx)
	candidates, err := q.SelectStaleOrTimedOutJobsForUpdate(ctx, db.SelectStaleOrTimedOutJobsForUpdateParams{
		StaleBefore:      &staleUTC,
		Now:              nowUTC,
		MaxTimeoutBefore: maxTimeoutUTC,
		BatchLimit:       batchLimit,
	})
	if err != nil {
		return nil, false, fmt.Errorf("select stale or timed-out jobs: %w", s.sanitizeErr(err))
	}
	if len(candidates) == 0 {
		return nil, false, nil
	}

	n := len(candidates)
	ids := make([]uuid.UUID, n)
	errMessages := make([]string, n)
	fromStatuses := make([]string, n)
	toStatuses := make([]string, n)
	eventTypes := make([]string, n)
	payloads := make([]json.RawMessage, n)

	for i, cand := range candidates {
		reason, errMsg := classifyReapReason(cand, staleUTC)
		payload, marshalErr := json.Marshal(struct {
			ErrorCode string `json:"error_code"`
			Reason    string `json:"reason"`
		}{
			ErrorCode: reapErrorCode,
			Reason:    reason,
		})
		if marshalErr != nil {
			return nil, false, fmt.Errorf("marshal reap event payload: %w", marshalErr)
		}

		ids[i] = cand.ID
		errMessages[i] = sanitizeErrorMessage(errMsg)
		fromStatuses[i] = cand.Status
		toStatuses[i] = string(JobStatusTimeout)
		eventTypes[i] = "job.reaped_timeout"
		payloads[i] = payload
	}

	updatedRows, err := q.MarkJobsReapedTimeoutBulk(ctx, db.MarkJobsReapedTimeoutBulkParams{
		FinishedAt:    &nowUTC,
		Ids:           ids,
		ErrorMessages: errMessages,
	})
	if err != nil {
		return nil, false, fmt.Errorf("mark reaped timeout jobs: %w", s.sanitizeErr(err))
	}
	if len(updatedRows) != n {
		return nil, false, fmt.Errorf("mark reaped timeout jobs: expected %d updated rows, got %d", n, len(updatedRows))
	}

	if err := q.InsertJobEventsBulk(ctx, db.InsertJobEventsBulkParams{
		CreatedAt:    nowUTC,
		JobIds:       ids,
		FromStatuses: fromStatuses,
		ToStatuses:   toStatuses,
		EventTypes:   eventTypes,
		Payloads:     payloads,
	}); err != nil {
		return nil, false, fmt.Errorf("insert reap audit events: %w", s.sanitizeErr(err))
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("commit reap transaction: %w", s.sanitizeErr(err))
	}
	committed = true

	byID := make(map[uuid.UUID]Job, n)
	for _, row := range updatedRows {
		byID[row.ID] = fromDBJob(row)
	}
	batch := make([]Job, 0, n)
	for _, id := range ids {
		if j, ok := byID[id]; ok {
			batch = append(batch, j)
		}
	}

	return batch, n == int(batchLimit), nil
}

func classifyReapReason(cand db.Job, staleBefore time.Time) (reason, message string) {
	if JobStatus(cand.Status).IsActiveExecution() {
		var hbRef time.Time
		switch {
		case cand.HeartbeatAt != nil:
			hbRef = *cand.HeartbeatAt
		case cand.StartedAt != nil:
			hbRef = *cand.StartedAt
		default:
			hbRef = cand.CreatedAt
		}
		if hbRef.Before(staleBefore) {
			return "stale_heartbeat", "job reaped due to stale worker heartbeat"
		}
	}
	return "max_timeout", "job reaped due to exceeded maximum job timeout"
}
