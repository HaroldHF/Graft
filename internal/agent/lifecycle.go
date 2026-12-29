package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/HaroldHF/Graft/internal/store"
	"github.com/google/uuid"
)

func (r *Runner) handleJobError(
	parentCtx, jobCtx context.Context,
	job store.Job,
	repo *store.Repository,
	issue *IssueContext,
	currentPhase store.JobStatus,
	hbMu *sync.Mutex,
	lostOwnership *bool,
	err error,
	outcome JobOutcome,
) (JobOutcome, error) {
	hbMu.Lock()
	lost := *lostOwnership
	hbMu.Unlock()
	if lost {
		outcome.FinalStatus = store.JobStatusTimeout
		outcome.ErrorCode = ErrorCodeJobInactive
		outcome.ErrorMessage = "job ownership lost while executing (reaped externally)"
		return outcome, ErrJobInactive
	}

	// Worker process shutdown (parentCtx canceled) without a job timeout: leave DB
	// status active and skip XACK so the Control Plane reaper recovers the job cleanly.
	if parentCtx.Err() != nil && !errors.Is(err, ErrJobTimeout) {
		return outcome, parentCtx.Err()
	}

	// Job-level wall-clock timeout expired.
	if errors.Is(jobCtx.Err(), context.DeadlineExceeded) && !errors.Is(err, ErrJobTimeout) {
		err = fmt.Errorf("%w: %w", ErrJobTimeout, err)
	}

	return r.finalizeFailure(parentCtx, job, repo, issue, currentPhase, err, outcome)
}

func (r *Runner) finalizeFailure(
	parentCtx context.Context,
	job store.Job,
	repo *store.Repository,
	_ *IssueContext,
	currentPhase store.JobStatus,
	cause error,
	outcome JobOutcome,
) (JobOutcome, error) {
	terminalStatus, errCode, errMsg := classifyTerminalError(cause, currentPhase)

	// Best-effort diagnostic comment on GitHub issue (FR-10, T-03).
	if repo != nil && repo.FullName != "" && repo.InstallationID > 0 && job.TriggerType == store.TriggerIssueLabel && job.IssueNumber != nil && *job.IssueNumber > 0 {
		commentCtx, cancelComment := context.WithTimeout(context.WithoutCancel(parentCtx), DefaultCommentTimeout)
		commentBody := buildFailureComment(job.ID, terminalStatus, errCode, errMsg, r.cfg.MaxCommentBytes)
		if commentErr := r.deps.GitHub.CreateIssueComment(commentCtx, repo.FullName, repo.InstallationID, *job.IssueNumber, commentBody); commentErr != nil {
			r.logger.WarnContext(commentCtx, "failed to post diagnostic failure comment on GitHub issue",
				"job_id", job.ID,
				"issue_number", *job.IssueNumber,
				"err", commentErr,
			)
		}
		cancelComment()
	}

	transCtx, cancelTrans := context.WithTimeout(context.WithoutCancel(parentCtx), DefaultDBTransitionTimeout)
	defer cancelTrans()

	eventType := "job.failed"
	if terminalStatus == store.JobStatusTimeout {
		eventType = "job.timed_out"
	}

	expectedFrom := currentPhase
	if _, transErr := r.deps.Store.TransitionJobStatus(transCtx, store.TransitionJobParams{
		JobID:              job.ID,
		ExpectedFromStatus: &expectedFrom,
		ToStatus:           terminalStatus,
		EventType:          eventType,
		ErrorCode:          errCode,
		ErrorMessage:       errMsg,
		Payload: mustMarshalPayload(map[string]any{
			"phase":         currentPhase,
			"error_code":    errCode,
			"error_message": RedactAndTruncate(errMsg, 1024),
		}),
		Now: r.now().UTC(),
	}); transErr != nil && !errors.Is(transErr, store.ErrConflict) {
		r.logger.ErrorContext(transCtx, "failed to persist terminal job failure state",
			"job_id", job.ID,
			"target_status", terminalStatus,
			"err", transErr,
		)
	}

	outcome.FinalStatus = terminalStatus
	outcome.ErrorCode = errCode
	outcome.ErrorMessage = errMsg
	r.emitTelemetry(transCtx, job.ID, terminalStatus, eventType, errMsg)
	return outcome, cause
}

func (r *Runner) transitionPhase(
	ctx context.Context,
	lc *loopContext,
	toStatus store.JobStatus,
	eventType string,
	payload map[string]any,
) error {
	expectedFrom := *lc.phase
	updated, err := r.deps.Store.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:              lc.job.ID,
		ExpectedFromStatus: &expectedFrom,
		ToStatus:           toStatus,
		EventType:          eventType,
		Payload:            mustMarshalPayload(payload),
		Now:                r.now().UTC(),
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			return fmt.Errorf("%w: transition %s -> %s rejected: %w", ErrJobInactive, expectedFrom, toStatus, err)
		}
		return fmt.Errorf("transition job %s (%s -> %s): %w", lc.job.ID, expectedFrom, toStatus, err)
	}
	lc.job = updated
	*lc.phase = toStatus
	r.emitTelemetry(ctx, lc.job.ID, toStatus, eventType, "")
	return nil
}

func (r *Runner) runHeartbeatLoop(ctx context.Context, jobID uuid.UUID, onInactive func()) {
	ticker := time.NewTicker(r.cfg.HeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			hbCallCtx, cancel := context.WithTimeout(ctx, min(r.cfg.HeartbeatInterval, DefaultDBTransitionTimeout))
			err := r.deps.Store.TouchJobHeartbeat(hbCallCtx, jobID, r.now().UTC())
			cancel()
			if err == nil {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, store.ErrJobNotActive) || errors.Is(err, store.ErrNotFound) {
				r.logger.WarnContext(ctx, "job heartbeat rejected; job is no longer active",
					"job_id", jobID,
					"err", err,
				)
				if onInactive != nil {
					onInactive()
				}
				return
			}
			r.logger.WarnContext(ctx, "job heartbeat update failed",
				"job_id", jobID,
				"err", err,
			)
		}
	}
}

func (r *Runner) resolveJobTimeout(repo store.Repository) time.Duration {
	if repo.MaxJobTimeoutSec != nil && *repo.MaxJobTimeoutSec > 0 {
		return time.Duration(*repo.MaxJobTimeoutSec) * time.Second
	}
	return r.cfg.JobMaxTimeout
}

func (r *Runner) emitTelemetry(ctx context.Context, jobID uuid.UUID, status store.JobStatus, eventType, msg string) {
	if r.deps.Telemetry == nil {
		return
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := r.deps.Telemetry.Publish(pubCtx, TelemetryEvent{
		JobID:     jobID,
		Status:    status,
		EventType: eventType,
		Message:   RedactAndTruncate(msg, 1024),
		Timestamp: r.now().UTC(),
	}); err != nil {
		r.logger.DebugContext(pubCtx, "telemetry publish failed",
			"job_id", jobID,
			"event_type", eventType,
			"err", err,
		)
	}
}

func mustMarshalPayload(fields map[string]any) json.RawMessage {
	if len(fields) == 0 {
		return json.RawMessage(`{}`)
	}
	raw, err := json.Marshal(fields)
	if err != nil || len(raw) > maxAuditPayloadBytes {
		return json.RawMessage(`{}`)
	}
	return json.RawMessage(raw)
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
