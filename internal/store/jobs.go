package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/HaroldHF/Graft/internal/store/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	defaultListEventsLimit = int32(500)
	maxListEventsLimit     = int32(2000)

	constraintJobDeliveryID = "jobs_delivery_id_key"
	constraintJobRepoFK     = "jobs_repository_id_fkey"
)

// RegisterWebhookAndCreateJob atomically records an X-GitHub-Delivery UUID,
// creates a QUEUED job, and writes the initial job_events audit entry.
// Duplicate deliveries return ErrDuplicateDelivery without creating a job.
func (s *Store) RegisterWebhookAndCreateJob(ctx context.Context, params RegisterWebhookJobParams) (Job, error) {
	if err := s.validateReady(ctx); err != nil {
		return Job{}, err
	}
	deliveryID, eventType, baseSHA, payload, err := validateRegisterWebhookJobParams(params)
	if err != nil {
		return Job{}, err
	}

	now := resolveTime(params.Now)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Job{}, fmt.Errorf("begin webhook job transaction: %w", s.sanitizeErr(err))
	}
	committed := false
	defer rollbackTx(ctx, tx, &committed)

	q := s.queries.WithTx(tx)

	if _, err := q.InsertWebhookDelivery(ctx, db.InsertWebhookDeliveryParams{
		DeliveryID: deliveryID,
		EventType:  eventType,
	}); err != nil {
		err = s.sanitizeErr(err)
		if errors.Is(err, pgx.ErrNoRows) {
			return Job{}, fmt.Errorf("%w: delivery_id=%s", ErrDuplicateDelivery, deliveryID)
		}
		return Job{}, fmt.Errorf("insert webhook delivery: %w", err)
	}

	dbJob, err := q.CreateJob(ctx, db.CreateJobParams{
		RepositoryID:  params.RepositoryID,
		DeliveryID:    deliveryID,
		TriggerType:   string(params.TriggerType),
		IssueNumber:   params.IssueNumber,
		WorkflowRunID: params.WorkflowRunID,
		BaseSha:       baseSHA,
		CreatedAt:     now,
		UpdatedAt:     now,
	})
	if err != nil {
		err = s.sanitizeErr(err)
		if isPgConstraint(err, pgCodeForeignKeyViolation, constraintJobRepoFK) {
			return Job{}, fmt.Errorf("%w: repository id=%s", ErrNotFound, params.RepositoryID)
		}
		if isPgConstraint(err, pgCodeUniqueViolation, constraintJobDeliveryID) {
			return Job{}, fmt.Errorf("%w: delivery_id=%s", ErrDuplicateDelivery, deliveryID)
		}
		return Job{}, fmt.Errorf("create job: %w", err)
	}

	if _, err := q.InsertJobEvent(ctx, db.InsertJobEventParams{
		JobID:      dbJob.ID,
		FromStatus: nil,
		ToStatus:   string(JobStatusQueued),
		EventType:  "job.created",
		Payload:    payload,
		CreatedAt:  now,
	}); err != nil {
		return Job{}, fmt.Errorf("insert initial job event: %w", s.sanitizeErr(err))
	}

	if err := tx.Commit(ctx); err != nil {
		return Job{}, fmt.Errorf("commit webhook job transaction: %w", s.sanitizeErr(err))
	}
	committed = true

	return fromDBJob(dbJob), nil
}

func validateRegisterWebhookJobParams(params RegisterWebhookJobParams) (deliveryID, eventType, baseSHA string, payload json.RawMessage, err error) {
	deliveryID, err = validateCleanString("delivery_id", params.DeliveryID, true)
	if err != nil {
		return "", "", "", nil, err
	}
	eventType, err = validateCleanString("event_type", params.EventType, true)
	if err != nil {
		return "", "", "", nil, err
	}
	baseSHA, err = validateCleanString("base_sha", params.BaseSHA, false)
	if err != nil {
		return "", "", "", nil, err
	}
	if params.RepositoryID == uuid.Nil {
		return "", "", "", nil, fmt.Errorf("%w: repository_id is required", ErrInvalidInput)
	}
	if !params.TriggerType.IsValid() {
		return "", "", "", nil, fmt.Errorf("%w: invalid trigger_type %q", ErrInvalidInput, params.TriggerType)
	}
	switch params.TriggerType {
	case TriggerIssueLabel:
		if params.IssueNumber == nil || *params.IssueNumber <= 0 {
			return "", "", "", nil, fmt.Errorf("%w: issue_number must be > 0 for issue_label trigger", ErrInvalidInput)
		}
		if params.WorkflowRunID != nil {
			return "", "", "", nil, fmt.Errorf("%w: workflow_run_id must be nil for issue_label trigger", ErrInvalidInput)
		}
	case TriggerWorkflowRun:
		if params.WorkflowRunID == nil || *params.WorkflowRunID <= 0 {
			return "", "", "", nil, fmt.Errorf("%w: workflow_run_id must be > 0 for workflow_run trigger", ErrInvalidInput)
		}
		if params.IssueNumber != nil {
			return "", "", "", nil, fmt.Errorf("%w: issue_number must be nil for workflow_run trigger", ErrInvalidInput)
		}
	}

	payload, err = normalizeJSONPayload(params.Payload)
	if err != nil {
		return "", "", "", nil, fmt.Errorf("%w: invalid event payload: %w", ErrInvalidInput, err)
	}
	return deliveryID, eventType, baseSHA, payload, nil
}

// TransitionJobStatus atomically locks the job row, verifies optional optimistic guards
// (ExpectedFromStatus / ExpectedAttempt) and the Phase 0 state transition,
// updates lifecycle timestamps/metadata, and records a job_events audit entry.
func (s *Store) TransitionJobStatus(ctx context.Context, params TransitionJobParams) (Job, error) {
	if err := s.validateReady(ctx); err != nil {
		return Job{}, err
	}
	cleaned, payload, err := validateTransitionJobParams(params)
	if err != nil {
		return Job{}, err
	}

	now := resolveTime(cleaned.Now)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Job{}, fmt.Errorf("begin job transition transaction: %w", s.sanitizeErr(err))
	}
	committed := false
	defer rollbackTx(ctx, tx, &committed)

	q := s.queries.WithTx(tx)

	current, err := q.GetJobForUpdate(ctx, cleaned.JobID)
	if err != nil {
		err = s.sanitizeErr(err)
		return Job{}, fmt.Errorf("lock job for transition: %w", mapNoRows(err, fmt.Sprintf("job id=%s", cleaned.JobID)))
	}

	fromStatus := JobStatus(current.Status)
	if cleaned.ExpectedFromStatus != nil && fromStatus != *cleaned.ExpectedFromStatus {
		return Job{}, fmt.Errorf("%w: expected status %s, got %s", ErrConflict, *cleaned.ExpectedFromStatus, fromStatus)
	}
	if cleaned.ExpectedAttempt != nil && current.Attempt != *cleaned.ExpectedAttempt {
		return Job{}, fmt.Errorf("%w: expected attempt %d, got %d", ErrConflict, *cleaned.ExpectedAttempt, current.Attempt)
	}

	if err := ValidateTransition(fromStatus, cleaned.ToStatus); err != nil {
		return Job{}, err
	}

	updateArgs := buildTransitionUpdateArgs(current, fromStatus, cleaned, now)

	updated, err := q.UpdateJobTransition(ctx, updateArgs)
	if err != nil {
		return Job{}, fmt.Errorf("update job transition: %w", s.sanitizeErr(err))
	}

	fromStr := string(fromStatus)
	if _, err := q.InsertJobEvent(ctx, db.InsertJobEventParams{
		JobID:      updated.ID,
		FromStatus: &fromStr,
		ToStatus:   string(cleaned.ToStatus),
		EventType:  cleaned.EventType,
		Payload:    payload,
		CreatedAt:  now,
	}); err != nil {
		return Job{}, fmt.Errorf("insert job transition event: %w", s.sanitizeErr(err))
	}

	if err := tx.Commit(ctx); err != nil {
		return Job{}, fmt.Errorf("commit job transition transaction: %w", s.sanitizeErr(err))
	}
	committed = true

	return fromDBJob(updated), nil
}

func validateTransitionJobParams(params TransitionJobParams) (TransitionJobParams, json.RawMessage, error) {
	if params.JobID == uuid.Nil {
		return TransitionJobParams{}, nil, fmt.Errorf("%w: job_id is required", ErrInvalidInput)
	}
	if params.ExpectedFromStatus != nil && !params.ExpectedFromStatus.IsValid() {
		return TransitionJobParams{}, nil, fmt.Errorf("%w: unknown expected_from_status %q", ErrInvalidInput, *params.ExpectedFromStatus)
	}
	if params.ExpectedAttempt != nil && *params.ExpectedAttempt < 1 {
		return TransitionJobParams{}, nil, fmt.Errorf("%w: expected_attempt must be >= 1", ErrInvalidInput)
	}
	if !params.ToStatus.IsValid() {
		return TransitionJobParams{}, nil, fmt.Errorf("%w: unknown target status %q", ErrInvalidInput, params.ToStatus)
	}

	eventType, err := validateCleanString("event_type", params.EventType, false)
	if err != nil {
		return TransitionJobParams{}, nil, err
	}
	if eventType == "" {
		eventType = "job.transitioned"
	}

	baseSHA, err := validateCleanString("base_sha", params.BaseSHA, false)
	if err != nil {
		return TransitionJobParams{}, nil, err
	}
	prURL, err := validateCleanString("pr_url", params.PRURL, false)
	if err != nil {
		return TransitionJobParams{}, nil, err
	}
	if params.ToStatus == JobStatusPROpened {
		if err := validatePRURL(prURL); err != nil {
			return TransitionJobParams{}, nil, err
		}
	}

	errorCode, err := validateCleanString("error_code", params.ErrorCode, false)
	if err != nil {
		return TransitionJobParams{}, nil, err
	}

	payload, err := normalizeJSONPayload(params.Payload)
	if err != nil {
		return TransitionJobParams{}, nil, fmt.Errorf("%w: invalid event payload: %w", ErrInvalidInput, err)
	}

	out := params
	out.EventType = eventType
	out.BaseSHA = baseSHA
	out.PRURL = prURL
	out.ErrorCode = errorCode
	out.ErrorMessage = sanitizeErrorMessage(params.ErrorMessage)
	return out, payload, nil
}

func validatePRURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("%w: pr_url is required when transitioning to PR_OPENED", ErrInvalidInput)
	}
	u, err := url.Parse(raw)
	if err != nil || strings.ToLower(u.Scheme) != "https" || u.Hostname() == "" || u.Opaque != "" || u.User != nil {
		return fmt.Errorf("%w: pr_url must be a valid https:// URL without credentials", ErrInvalidInput)
	}
	return nil
}

func buildTransitionUpdateArgs(current db.Job, fromStatus JobStatus, params TransitionJobParams, now time.Time) db.UpdateJobTransitionParams {
	attempt := current.Attempt
	if fromStatus == JobStatusTesting && params.ToStatus == JobStatusPatching {
		attempt++
	}

	baseSHA := current.BaseSha
	if trimmed := strings.TrimSpace(params.BaseSHA); trimmed != "" {
		baseSHA = trimmed
	}

	startedAt := current.StartedAt
	if params.ToStatus == JobStatusProvisioning && startedAt == nil {
		startedAt = &now
	}

	heartbeatAt := current.HeartbeatAt
	if params.ToStatus.IsActiveExecution() {
		heartbeatAt = maxTimePtr(heartbeatAt, now)
	}

	finishedAt := current.FinishedAt
	if params.ToStatus.IsTerminal() {
		finishedAt = &now
	}

	prURL := current.PrUrl
	if params.ToStatus == JobStatusPROpened && strings.TrimSpace(params.PRURL) != "" {
		prURL = strings.TrimSpace(params.PRURL)
	}

	errorCode := current.ErrorCode
	errorMessage := current.ErrorMessage
	switch params.ToStatus {
	case JobStatusPROpened:
		errorCode = ""
		errorMessage = ""
	case JobStatusFailed, JobStatusTimeout:
		errorCode = strings.TrimSpace(params.ErrorCode)
		errorMessage = sanitizeErrorMessage(params.ErrorMessage)
	case JobStatusPatching:
		if fromStatus == JobStatusTesting {
			errorCode = ""
			errorMessage = ""
		}
	}

	updatedAt := maxTime(current.UpdatedAt, now)

	return db.UpdateJobTransitionParams{
		ID:           current.ID,
		Status:       string(params.ToStatus),
		Attempt:      attempt,
		BaseSha:      baseSHA,
		PrUrl:        prURL,
		ErrorCode:    errorCode,
		ErrorMessage: errorMessage,
		HeartbeatAt:  heartbeatAt,
		StartedAt:    startedAt,
		FinishedAt:   finishedAt,
		UpdatedAt:    updatedAt,
	}
}

func maxTimePtr(cur *time.Time, next time.Time) *time.Time {
	if cur == nil || next.After(*cur) {
		v := next
		return &v
	}
	v := *cur
	return &v
}

func maxTime(cur, next time.Time) time.Time {
	if next.After(cur) {
		return next
	}
	return cur
}

// TouchJobHeartbeat refreshes heartbeat_at monotonically for a job currently in an active execution state.
// Returns ErrNotFound if the job does not exist or ErrJobNotActive if it is queued or terminal.
func (s *Store) TouchJobHeartbeat(ctx context.Context, jobID uuid.UUID, heartbeatAt time.Time) error {
	if err := s.validateReady(ctx); err != nil {
		return err
	}
	if jobID == uuid.Nil {
		return fmt.Errorf("%w: job_id is required", ErrInvalidInput)
	}

	ts := resolveTime(heartbeatAt)
	params := db.TouchJobHeartbeatParams{
		ID:          jobID,
		HeartbeatAt: &ts,
	}
	affected, err := s.queries.TouchJobHeartbeat(ctx, params)
	if err != nil {
		return fmt.Errorf("touch job heartbeat: %w", s.sanitizeErr(err))
	}
	if affected > 0 {
		return nil
	}

	status, err := s.queries.GetJobStatusByID(ctx, jobID)
	if err != nil {
		err = s.sanitizeErr(err)
		return fmt.Errorf("check job status after heartbeat miss: %w", mapNoRows(err, fmt.Sprintf("job id=%s", jobID)))
	}

	// If another goroutine transitioned the job into an active state between the
	// UPDATE and the status read, retry the UPDATE once before reporting inactive.
	if JobStatus(status).IsActiveExecution() {
		affected, err = s.queries.TouchJobHeartbeat(ctx, params)
		if err != nil {
			return fmt.Errorf("retry touch job heartbeat: %w", s.sanitizeErr(err))
		}
		if affected > 0 {
			return nil
		}
		status, err = s.queries.GetJobStatusByID(ctx, jobID)
		if err != nil {
			err = s.sanitizeErr(err)
			return fmt.Errorf("recheck job status after heartbeat retry: %w", mapNoRows(err, fmt.Sprintf("job id=%s", jobID)))
		}
	}

	return fmt.Errorf("%w: job id=%s status=%s", ErrJobNotActive, jobID, status)
}

// GetJob retrieves a single job by its UUID.
func (s *Store) GetJob(ctx context.Context, jobID uuid.UUID) (Job, error) {
	if err := s.validateReady(ctx); err != nil {
		return Job{}, err
	}
	if jobID == uuid.Nil {
		return Job{}, fmt.Errorf("%w: job_id is required", ErrInvalidInput)
	}

	row, err := s.queries.GetJobByID(ctx, jobID)
	if err != nil {
		err = s.sanitizeErr(err)
		return Job{}, fmt.Errorf("get job: %w", mapNoRows(err, fmt.Sprintf("job id=%s", jobID)))
	}
	return fromDBJob(row), nil
}

// ListJobEvents returns up to limit audit events for jobID ordered chronologically by event ID.
// A limit <= 0 defaults to 500; limit > 2000 returns ErrInvalidInput.
func (s *Store) ListJobEvents(ctx context.Context, jobID uuid.UUID, limit int32) ([]JobEvent, error) {
	if err := s.validateReady(ctx); err != nil {
		return nil, err
	}
	if jobID == uuid.Nil {
		return nil, fmt.Errorf("%w: job_id is required", ErrInvalidInput)
	}
	resolvedLimit, err := resolveListEventsLimit(limit)
	if err != nil {
		return nil, err
	}

	rows, err := s.queries.ListJobEventsByJobID(ctx, db.ListJobEventsByJobIDParams{
		JobID:    jobID,
		RowLimit: resolvedLimit,
	})
	if err != nil {
		return nil, fmt.Errorf("list job events: %w", s.sanitizeErr(err))
	}

	events := make([]JobEvent, 0, len(rows))
	for _, r := range rows {
		events = append(events, fromDBJobEvent(r))
	}
	return events, nil
}

func resolveListEventsLimit(limit int32) (int32, error) {
	if limit <= 0 {
		return defaultListEventsLimit, nil
	}
	if limit > maxListEventsLimit {
		return 0, fmt.Errorf("%w: limit must be <= %d", ErrInvalidInput, maxListEventsLimit)
	}
	return limit, nil
}
