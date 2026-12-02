package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/store/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// MaxAllowedJobTimeoutSec caps per-repository job timeout overrides at 24 hours.
	MaxAllowedJobTimeoutSec = int32(86400)

	defaultReapBatchLimit    = int32(500)
	defaultMaxReapBatches    = 20
	reapErrorCode            = "REAPED_TIMEOUT"
	defaultMaxConnLifetime   = 30 * time.Minute
	defaultMaxConnIdleTime   = 5 * time.Minute
	defaultHealthCheckPeriod = time.Minute
	txRollbackTimeout        = 5 * time.Second
	maxPayloadBytes          = 256 * 1024
	maxErrorMessageBytes     = 8 * 1024
	defaultListEventsLimit   = int32(500)
	maxListEventsLimit       = int32(2000)

	constraintRepoFullName  = "repositories_full_name_key"
	constraintJobDeliveryID = "jobs_delivery_id_key"
	constraintJobRepoFK     = "jobs_repository_id_fkey"
)

// Store provides transactional PostgreSQL persistence backed by pgxpool and sqlc.
type Store struct {
	pool           *pgxpool.Pool
	queries        *db.Queries
	redactedDSN    string
	scrubSecrets   []string
	reapBatchLimit int32
	maxReapBatches int
}

// Open parses dsn, establishes a verified pgxpool connection pool, and returns a Store.
// Any configuration or connection error is sanitized so credentials never leak (T-03).
func Open(ctx context.Context, dsn config.DSN) (*Store, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidInput)
	}
	if dsn.IsEmpty() {
		return nil, fmt.Errorf("%w: database DSN is required", ErrInvalidInput)
	}

	poolCfg, err := buildPoolConfig(dsn)
	if err != nil {
		return nil, err
	}

	var parsedPassword string
	if poolCfg.ConnConfig != nil {
		parsedPassword = poolCfg.ConnConfig.Password
	}

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, sanitizeConnError(err, dsn, parsedPassword)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, sanitizeConnError(err, dsn, parsedPassword)
	}

	return &Store{
		pool:           pool,
		queries:        db.New(pool),
		redactedDSN:    dsn.String(),
		scrubSecrets:   collectSecretsToScrub(dsn.Value(), parsedPassword),
		reapBatchLimit: defaultReapBatchLimit,
		maxReapBatches: defaultMaxReapBatches,
	}, nil
}

func buildPoolConfig(dsn config.DSN) (*pgxpool.Config, error) {
	raw := dsn.Value()
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Fragment != "" || strings.Contains(u.Path, "@") || strings.Contains(u.RawQuery, "@") || strings.Contains(u.Host, "@") {
			return nil, fmt.Errorf("%w: invalid database DSN (%s)", ErrInvalidInput, dsn.String())
		}
	}

	poolCfg, err := pgxpool.ParseConfig(raw)
	if err != nil {
		// Never wrap ParseConfig's raw error because it may echo embedded credentials.
		return nil, fmt.Errorf("%w: invalid database DSN (%s)", ErrInvalidInput, dsn.String())
	}

	explicit := detectExplicitPoolParams(dsn.Value())
	if !explicit.maxConnLifetime {
		poolCfg.MaxConnLifetime = defaultMaxConnLifetime
	}
	if !explicit.maxConnIdleTime {
		poolCfg.MaxConnIdleTime = defaultMaxConnIdleTime
	}
	if !explicit.healthCheckPeriod {
		poolCfg.HealthCheckPeriod = defaultHealthCheckPeriod
	}
	return poolCfg, nil
}

type explicitPoolParams struct {
	maxConnLifetime   bool
	maxConnIdleTime   bool
	healthCheckPeriod bool
}

func detectExplicitPoolParams(rawDSN string) explicitPoolParams {
	var res explicitPoolParams
	mark := func(key string) {
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "pool_max_conn_lifetime":
			res.maxConnLifetime = true
		case "pool_max_conn_idle_time":
			res.maxConnIdleTime = true
		case "pool_health_check_period":
			res.healthCheckPeriod = true
		}
	}

	if qIdx := strings.Index(rawDSN, "?"); qIdx != -1 {
		rawQuery := rawDSN[qIdx+1:]
		if fragIdx := strings.Index(rawQuery, "#"); fragIdx != -1 {
			rawQuery = rawQuery[:fragIdx]
		}
		for _, seg := range strings.Split(rawQuery, "&") {
			if seg == "" {
				continue
			}
			key, _, hasEq := strings.Cut(seg, "=")
			if hasEq {
				if decoded, err := url.QueryUnescape(key); err == nil {
					key = decoded
				}
				mark(key)
			}
		}
		return res
	}

	for _, key := range extractKVKeys(rawDSN) {
		mark(key)
	}
	return res
}

func extractKVKeys(rawDSN string) []string {
	var keys []string
	i := 0
	n := len(rawDSN)
	for i < n {
		for i < n && isASCIIWhitespace(rawDSN[i]) {
			i++
		}
		if i >= n {
			break
		}
		keyStart := i
		for i < n && rawDSN[i] != '=' && !isASCIIWhitespace(rawDSN[i]) {
			i++
		}
		key := rawDSN[keyStart:i]
		for i < n && isASCIIWhitespace(rawDSN[i]) {
			i++
		}
		if i >= n || rawDSN[i] != '=' {
			for i < n && !isASCIIWhitespace(rawDSN[i]) {
				i++
			}
			continue
		}
		keys = append(keys, key)
		i++ // consume '='
		for i < n && isASCIIWhitespace(rawDSN[i]) {
			i++
		}
		if i >= n {
			break
		}
		if rawDSN[i] == '\'' {
			i++
			for i < n {
				if rawDSN[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if rawDSN[i] == '\'' {
					if i+1 < n && rawDSN[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		} else {
			for i < n && !isASCIIWhitespace(rawDSN[i]) {
				if rawDSN[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				i++
			}
		}
	}
	return keys
}

// New wraps an existing pgxpool.Pool in a Store.
func New(pool *pgxpool.Pool) (*Store, error) {
	if pool == nil {
		return nil, fmt.Errorf("%w: nil pgxpool", ErrInvalidInput)
	}
	var redactedDSN string
	var secrets []string
	if cfg := pool.Config(); cfg != nil {
		rawConn := cfg.ConnString()
		var pass string
		if cfg.ConnConfig != nil {
			pass = cfg.ConnConfig.Password
		}
		if rawConn != "" {
			redactedDSN = config.DSN(rawConn).String()
		}
		secrets = collectSecretsToScrub(rawConn, pass)
	}
	if redactedDSN == "" {
		redactedDSN = redactedSecret
	}

	return &Store{
		pool:           pool,
		queries:        db.New(pool),
		redactedDSN:    redactedDSN,
		scrubSecrets:   secrets,
		reapBatchLimit: defaultReapBatchLimit,
		maxReapBatches: defaultMaxReapBatches,
	}, nil
}

// Close releases all pooled database connections.
func (s *Store) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

// Ping verifies database connectivity.
func (s *Store) Ping(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return fmt.Errorf("%w: store is not initialized", ErrInvalidInput)
	}
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidInput)
	}
	if err := s.pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping database: %w", s.sanitizeErr(err))
	}
	return nil
}

// UpsertRepository creates or updates a repository configuration keyed by github_repo_id.
func (s *Store) UpsertRepository(ctx context.Context, params UpsertRepositoryParams) (Repository, error) {
	if err := s.validateReady(ctx); err != nil {
		return Repository{}, err
	}
	fullName, defaultBranch, sandboxImage, testCmd, err := validateUpsertRepositoryParams(params)
	if err != nil {
		return Repository{}, err
	}

	row, err := s.queries.UpsertRepository(ctx, db.UpsertRepositoryParams{
		GithubRepoID:     params.GitHubRepoID,
		FullName:         fullName,
		InstallationID:   params.InstallationID,
		DefaultBranch:    defaultBranch,
		SandboxImage:     sandboxImage,
		TestCmd:          testCmd,
		MaxJobTimeoutSec: params.MaxJobTimeoutSec,
		Enabled:          params.Enabled,
	})
	if err != nil {
		err = s.sanitizeErr(err)
		if isPgConstraint(err, pgCodeUniqueViolation, constraintRepoFullName) {
			return Repository{}, fmt.Errorf("%w: repository full_name %q already exists for another github_repo_id", ErrConflict, fullName)
		}
		return Repository{}, fmt.Errorf("upsert repository: %w", err)
	}
	return fromDBRepository(row), nil
}

func validateUpsertRepositoryParams(params UpsertRepositoryParams) (fullName, defaultBranch, sandboxImage, testCmd string, err error) {
	if params.GitHubRepoID <= 0 {
		return "", "", "", "", fmt.Errorf("%w: github_repo_id must be > 0", ErrInvalidInput)
	}
	fullName, err = validateCleanString("full_name", params.FullName, true)
	if err != nil {
		return "", "", "", "", err
	}
	if params.InstallationID <= 0 {
		return "", "", "", "", fmt.Errorf("%w: installation_id must be > 0", ErrInvalidInput)
	}
	defaultBranch, err = validateCleanString("default_branch", params.DefaultBranch, false)
	if err != nil {
		return "", "", "", "", err
	}
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	sandboxImage, err = validateCleanString("sandbox_image", params.SandboxImage, false)
	if err != nil {
		return "", "", "", "", err
	}
	testCmd, err = validateCleanString("test_cmd", params.TestCmd, true)
	if err != nil {
		return "", "", "", "", err
	}
	if params.MaxJobTimeoutSec != nil {
		if *params.MaxJobTimeoutSec <= 0 || *params.MaxJobTimeoutSec > MaxAllowedJobTimeoutSec {
			return "", "", "", "", fmt.Errorf("%w: max_job_timeout_sec must be between 1 and %d", ErrInvalidInput, MaxAllowedJobTimeoutSec)
		}
	}
	return fullName, defaultBranch, sandboxImage, testCmd, nil
}

// GetRepositoryByGitHubID fetches a repository by its GitHub numeric repository ID.
func (s *Store) GetRepositoryByGitHubID(ctx context.Context, githubRepoID int64) (Repository, error) {
	if err := s.validateReady(ctx); err != nil {
		return Repository{}, err
	}
	if githubRepoID <= 0 {
		return Repository{}, fmt.Errorf("%w: github_repo_id must be > 0", ErrInvalidInput)
	}

	row, err := s.queries.GetRepositoryByGitHubID(ctx, githubRepoID)
	if err != nil {
		err = s.sanitizeErr(err)
		return Repository{}, fmt.Errorf("get repository by github_repo_id: %w", mapNoRows(err, fmt.Sprintf("repository github_repo_id=%d", githubRepoID)))
	}
	return fromDBRepository(row), nil
}

// GetRepositoryByID fetches a repository by its internal UUID.
func (s *Store) GetRepositoryByID(ctx context.Context, id uuid.UUID) (Repository, error) {
	if err := s.validateReady(ctx); err != nil {
		return Repository{}, err
	}
	if id == uuid.Nil {
		return Repository{}, fmt.Errorf("%w: repository id is required", ErrInvalidInput)
	}

	row, err := s.queries.GetRepositoryByID(ctx, id)
	if err != nil {
		err = s.sanitizeErr(err)
		return Repository{}, fmt.Errorf("get repository by id: %w", mapNoRows(err, fmt.Sprintf("repository id=%s", id)))
	}
	return fromDBRepository(row), nil
}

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

	return batch, int32(n) == batchLimit, nil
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

func (s *Store) validateReady(ctx context.Context) error {
	if s == nil || s.pool == nil || s.queries == nil {
		return fmt.Errorf("%w: store is not initialized", ErrInvalidInput)
	}
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidInput)
	}
	return nil
}

func resolveTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC().Truncate(time.Microsecond)
	}
	return t.UTC().Truncate(time.Microsecond)
}

func validateCleanString(field, val string, required bool) (string, error) {
	if strings.IndexByte(val, 0) >= 0 {
		return "", fmt.Errorf("%w: %s must not contain NUL bytes", ErrInvalidInput, field)
	}
	if !utf8.ValidString(val) {
		return "", fmt.Errorf("%w: %s must be valid UTF-8", ErrInvalidInput, field)
	}
	trimmed := strings.TrimSpace(val)
	if required && trimmed == "" {
		return "", fmt.Errorf("%w: %s is required", ErrInvalidInput, field)
	}
	return trimmed, nil
}

func sanitizeErrorMessage(msg string) string {
	cleaned := strings.ReplaceAll(msg, "\x00", "")
	cleaned = strings.ToValidUTF8(cleaned, "\uFFFD")
	if len(cleaned) <= maxErrorMessageBytes {
		return cleaned
	}
	cut := maxErrorMessageBytes
	for cut > 0 && !utf8.RuneStart(cleaned[cut]) {
		cut--
	}
	return cleaned[:cut]
}

func normalizeJSONPayload(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage(`{}`), nil
	}
	if len(trimmed) > maxPayloadBytes {
		return nil, fmt.Errorf("payload exceeds %d byte limit", maxPayloadBytes)
	}
	if bytes.IndexByte(trimmed, 0) >= 0 {
		return nil, errors.New("payload must not contain NUL bytes")
	}
	if !utf8.Valid(trimmed) {
		return nil, errors.New("payload must be valid UTF-8")
	}
	if !json.Valid(trimmed) {
		return nil, errors.New("payload must be valid JSON")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, errors.New("payload must be valid JSON")
		}
		if s, ok := tok.(string); ok && strings.IndexByte(s, 0) >= 0 {
			return nil, errors.New("payload must not contain NUL escapes")
		}
	}

	return json.RawMessage(trimmed), nil
}

func rollbackTx(ctx context.Context, tx pgx.Tx, committed *bool) {
	if committed != nil && *committed {
		return
	}
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), txRollbackTimeout)
	defer cancel()
	_ = tx.Rollback(rbCtx)
}
