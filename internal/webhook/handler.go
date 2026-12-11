// Package webhook implements the Control Plane HTTP router, health check
// endpoint, and idempotent GitHub App webhook ingestion handler (FR-01, T-11).
package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/queue"
	"github.com/HaroldHF/Graft/internal/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const (
	// HeaderSignature256 is GitHub's HMAC-SHA256 webhook signature header.
	HeaderSignature256 = "X-Hub-Signature-256"
	// HeaderEvent is GitHub's webhook event name header.
	HeaderEvent = "X-GitHub-Event"
	// HeaderDelivery is GitHub's unique webhook delivery UUID header.
	HeaderDelivery = "X-GitHub-Delivery"

	// DefaultMaxBodyBytes caps incoming webhook payloads at 1 MiB.
	DefaultMaxBodyBytes int64 = 1 << 20
	// DefaultHealthTimeout bounds /healthz dependency probes.
	DefaultHealthTimeout = 2 * time.Second
	// DefaultWebhookOpTimeout bounds DB and Redis operations per webhook request.
	DefaultWebhookOpTimeout = 10 * time.Second

	enqueueCompensationTimeout = 5 * time.Second
	errorCodeEnqueueFailed     = "ENQUEUE_FAILED"
	maxEventHeaderLen          = 64
	maxDeliveryHeaderLen       = 128
	maxLogHeaderLen            = 64
	maxLogPanicLen             = 512
)

var validationPlaceholderJobID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// HealthPinger checks backend readiness for GET /healthz.
type HealthPinger interface {
	Ping(ctx context.Context) error
}

// Dependencies supplies the collaborators required by Handler.
type Dependencies struct {
	Config        config.WebhookConfig
	Store         store.WebhookStore
	Queue         queue.Enqueuer
	DBPinger      HealthPinger
	QueuePinger   HealthPinger
	Logger        *slog.Logger
	MaxBodyBytes  int64
	HealthTimeout time.Duration
	OpTimeout     time.Duration
	Now           func() time.Time
}

// Handler serves Control Plane health checks and GitHub App webhooks.
type Handler struct {
	cfg           config.WebhookConfig
	store         store.WebhookStore
	queue         queue.Enqueuer
	dbPinger      HealthPinger
	queuePinger   HealthPinger
	logger        *slog.Logger
	maxBodyBytes  int64
	healthTimeout time.Duration
	opTimeout     time.Duration
	now           func() time.Time
}

// NewHandler validates dependencies and builds a webhook Handler.
func NewHandler(deps Dependencies) (*Handler, error) {
	if deps.Config.Secret.IsEmpty() {
		return nil, errors.New("webhook secret is required")
	}
	triggerLabel := strings.TrimSpace(deps.Config.TriggerLabel)
	if triggerLabel == "" {
		triggerLabel = config.DefaultGitHubTriggerLabel
	}
	if deps.Store == nil {
		return nil, errors.New("webhook store is required")
	}
	if deps.Queue == nil {
		return nil, errors.New("job queue is required")
	}

	maxBody := deps.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = DefaultMaxBodyBytes
	}
	healthTimeout := deps.HealthTimeout
	if healthTimeout <= 0 {
		healthTimeout = DefaultHealthTimeout
	}
	opTimeout := deps.OpTimeout
	if opTimeout <= 0 {
		opTimeout = DefaultWebhookOpTimeout
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &Handler{
		cfg: config.WebhookConfig{
			Secret:       deps.Config.Secret,
			TriggerLabel: triggerLabel,
		},
		store:         deps.Store,
		queue:         deps.Queue,
		dbPinger:      deps.DBPinger,
		queuePinger:   deps.QueuePinger,
		logger:        logger,
		maxBodyBytes:  maxBody,
		healthTimeout: healthTimeout,
		opTimeout:     opTimeout,
		now:           nowFn,
	}, nil
}

// LogValue implements slog.LogValuer without exposing the webhook secret (T-03).
func (h *Handler) LogValue() slog.Value {
	if h == nil {
		return slog.StringValue("<nil>")
	}
	return slog.GroupValue(
		slog.String("trigger_label", h.cfg.TriggerLabel),
		slog.Int64("max_body_bytes", h.maxBodyBytes),
	)
}

// String implements fmt.Stringer without exposing the webhook secret.
func (h *Handler) String() string {
	if h == nil {
		return "<nil>"
	}
	return fmt.Sprintf("webhook.Handler{trigger_label:%q max_body_bytes:%d}", h.cfg.TriggerLabel, h.maxBodyBytes)
}

// GoString implements fmt.GoStringer so %#v never leaks the webhook secret (T-03).
func (h *Handler) GoString() string {
	return h.String()
}

// MarshalText implements encoding.TextMarshaler without exposing the webhook secret (T-03).
func (h *Handler) MarshalText() ([]byte, error) {
	return []byte(h.String()), nil
}

// Router returns a configured chi router exposing /healthz and GitHub webhook endpoints.
func (h *Handler) Router() chi.Router {
	r := chi.NewRouter()
	r.Use(h.recoverMiddleware)

	r.Get("/healthz", h.HandleHealthz)
	// Canonical RFC-001 path plus Phase 1 alias.
	r.Post("/api/v1/webhooks/github", h.HandleGitHubWebhook)
	r.Post("/webhooks/github", h.HandleGitHubWebhook)
	return r
}

func (h *Handler) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func(ctx context.Context) {
			rec := recover()
			if rec == nil {
				return
			}
			if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(rec) //nolint:forbidigo // net/http requires re-panicking http.ErrAbortHandler
			}
			panicSummary := fmt.Sprint(rec)
			if secret := h.cfg.Secret.Value(); secret != "" {
				panicSummary = strings.ReplaceAll(panicSummary, secret, "[REDACTED]")
			}
			panicSummary = truncateLogString(panicSummary, maxLogPanicLen)
			h.logger.ErrorContext(ctx, "panic recovered in HTTP handler",
				"method", r.Method,
				"path", r.URL.Path,
				"panic_type", fmt.Sprintf("%T", rec),
				"panic", panicSummary,
			)
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"status": "error",
				"error":  "internal server error",
			})
		}(r.Context())
		next.ServeHTTP(w, r)
	})
}

// HandleHealthz verifies configured PostgreSQL and Redis connectivity without leaking errors.
func (h *Handler) HandleHealthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), h.healthTimeout)
	defer cancel()

	if h.dbPinger != nil {
		if err := h.dbPinger.Ping(ctx); err != nil {
			h.logger.WarnContext(ctx, "healthz database ping failed", "err", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unhealthy"})
			return
		}
	}
	if h.queuePinger != nil {
		if err := h.queuePinger.Ping(ctx); err != nil {
			h.logger.WarnContext(ctx, "healthz queue ping failed", "err", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unhealthy"})
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// HandleGitHubWebhook validates HMAC-SHA256 signatures, filters supported triggers
// (rejecting external fork workflow_run events), deduplicates deliveries via PostgreSQL,
// and enqueues zero-secret JobMessages to Redis Streams (FR-01, T-03, T-11).
func (h *Handler) HandleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Pre-read security checks (FR-01, T-11): reject duplicate or syntactically
	// invalid signature headers and oversized Content-Length before allocating body memory.
	sigValues := r.Header.Values(HeaderSignature256)
	eventLog := sanitizeLogHeader(r.Header.Get(HeaderEvent))
	deliveryLog := sanitizeLogHeader(r.Header.Get(HeaderDelivery))
	if len(sigValues) != 1 || !IsValidSignatureHeader(sigValues[0]) {
		h.logger.WarnContext(ctx, "webhook rejected: invalid HMAC signature",
			"event", eventLog,
			"delivery_id", deliveryLog,
		)
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"status": "error",
			"error":  "invalid signature",
		})
		return
	}
	sigHeader := sigValues[0]

	if r.ContentLength > h.maxBodyBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
			"status": "error",
			"error":  "payload too large",
		})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.maxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
				"status": "error",
				"error":  "payload too large",
			})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"status": "error",
			"error":  "failed to read request body",
		})
		return
	}

	// Verify HMAC-SHA256 strictly before parsing JSON (FR-01, T-11).
	if !VerifySignature(h.cfg.Secret.Value(), sigHeader, body) {
		h.logger.WarnContext(ctx, "webhook rejected: invalid HMAC signature",
			"event", eventLog,
			"delivery_id", deliveryLog,
		)
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"status": "error",
			"error":  "invalid signature",
		})
		return
	}

	if len(r.Header.Values(HeaderEvent)) > 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"status": "error",
			"error":  "duplicate X-GitHub-Event header",
		})
		return
	}
	event, ok := parseValidatedHeader(r.Header.Get(HeaderEvent), maxEventHeaderLen)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"status": "error",
			"error":  "invalid X-GitHub-Event header",
		})
		return
	}

	if len(r.Header.Values(HeaderDelivery)) > 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"status": "error",
			"error":  "duplicate X-GitHub-Delivery header",
		})
		return
	}
	deliveryRaw, ok := parseValidatedHeader(r.Header.Get(HeaderDelivery), maxDeliveryHeaderLen)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"status": "error",
			"error":  "invalid X-GitHub-Delivery header",
		})
		return
	}
	deliveryID := strings.ToLower(deliveryRaw)

	trigger, err := parseTrigger(event, body, h.cfg.TriggerLabel)
	if err != nil {
		h.logger.WarnContext(ctx, "webhook rejected: invalid payload",
			"event", event,
			"delivery_id", deliveryID,
			"err", err,
		)
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"status": "error",
			"error":  "invalid webhook payload",
		})
		return
	}
	if trigger.ignored {
		h.logger.InfoContext(ctx, "webhook ignored",
			"event", event,
			"delivery_id", deliveryID,
			"reason", trigger.ignoreReason,
		)
		writeJSON(w, http.StatusOK, map[string]string{
			"status": "ignored",
			"reason": trigger.ignoreReason,
		})
		return
	}

	opCtx, cancel := context.WithTimeout(ctx, h.opTimeout)
	defer cancel()

	repo, err := h.store.GetRepositoryByGitHubID(opCtx, trigger.githubRepoID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			h.logger.InfoContext(opCtx, "webhook ignored: repository not registered",
				"event", event,
				"delivery_id", deliveryID,
				"github_repo_id", trigger.githubRepoID,
				"repo_full_name", trigger.repoFullName,
			)
			writeJSON(w, http.StatusOK, map[string]string{
				"status": "ignored",
				"reason": "repository_not_registered",
			})
			return
		}
		h.logger.ErrorContext(opCtx, "webhook repository lookup failed",
			"event", event,
			"delivery_id", deliveryID,
			"github_repo_id", trigger.githubRepoID,
			"err", err,
		)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"status": "error",
			"error":  "internal server error",
		})
		return
	}

	if trigger.installationID <= 0 || trigger.installationID != repo.InstallationID {
		h.logger.WarnContext(opCtx, "webhook ignored: installation mismatch",
			"event", event,
			"delivery_id", deliveryID,
			"github_repo_id", trigger.githubRepoID,
			"repo_full_name", repo.FullName,
			"payload_installation_id", trigger.installationID,
			"repo_installation_id", repo.InstallationID,
		)
		writeJSON(w, http.StatusOK, map[string]string{
			"status": "ignored",
			"reason": "installation_mismatch",
		})
		return
	}

	if !repo.Enabled {
		h.logger.InfoContext(opCtx, "webhook ignored: repository disabled",
			"event", event,
			"delivery_id", deliveryID,
			"repo_full_name", repo.FullName,
		)
		writeJSON(w, http.StatusOK, map[string]string{
			"status": "ignored",
			"reason": "repository_disabled",
		})
		return
	}

	// Pre-validate JobMessage invariants before persisting delivery_id so corrupt
	// repository records fail closed with 500 without locking out retries.
	candidateMsg := queue.JobMessage{
		JobID:          validationPlaceholderJobID,
		InstallationID: repo.InstallationID,
		RepoFullName:   repo.FullName,
		TriggerType:    trigger.triggerType,
		IssueNumber:    trigger.issueNumber,
		WorkflowRunID:  trigger.workflowRunID,
		BaseSHA:        trigger.baseSHA,
	}
	if _, err := candidateMsg.Validate(); err != nil {
		h.logger.ErrorContext(opCtx, "repository record failed job message pre-validation",
			"event", event,
			"delivery_id", deliveryID,
			"repository_id", repo.ID,
			"github_repo_id", trigger.githubRepoID,
			"err", err,
		)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"status": "error",
			"error":  "internal server error",
		})
		return
	}

	auditPayload, err := buildAuditPayload(deliveryID, event, trigger, repo)
	if err != nil {
		h.logger.ErrorContext(opCtx, "failed to marshal webhook audit payload",
			"delivery_id", deliveryID,
			"err", err,
		)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"status": "error",
			"error":  "internal server error",
		})
		return
	}

	now := h.now().UTC()
	job, err := h.store.RegisterWebhookAndCreateJob(opCtx, store.RegisterWebhookJobParams{
		DeliveryID:    deliveryID,
		EventType:     event,
		RepositoryID:  repo.ID,
		TriggerType:   trigger.triggerType,
		IssueNumber:   trigger.issueNumber,
		WorkflowRunID: trigger.workflowRunID,
		BaseSHA:       trigger.baseSHA,
		Payload:       auditPayload,
		Now:           now,
	})
	if err != nil {
		if errors.Is(err, store.ErrDuplicateDelivery) {
			h.logger.InfoContext(opCtx, "webhook duplicate delivery ignored",
				"event", event,
				"delivery_id", deliveryID,
				"repo_full_name", repo.FullName,
			)
			writeJSON(w, http.StatusOK, map[string]string{
				"status": "duplicate",
			})
			return
		}
		h.logger.ErrorContext(opCtx, "failed to persist webhook job",
			"event", event,
			"delivery_id", deliveryID,
			"repo_full_name", repo.FullName,
			"err", err,
		)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"status": "error",
			"error":  "internal server error",
		})
		return
	}

	msg := candidateMsg
	msg.JobID = job.ID

	streamID, err := h.queue.Enqueue(opCtx, msg)
	if err != nil {
		h.logger.ErrorContext(opCtx, "failed to enqueue job to Redis stream",
			"job_id", job.ID,
			"delivery_id", deliveryID,
			"repo_full_name", repo.FullName,
			"err", err,
		)
		h.compensateEnqueueFailure(opCtx, job)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status": "error",
			"error":  "failed to enqueue job",
		})
		return
	}

	h.logger.InfoContext(opCtx, "webhook accepted and job enqueued",
		"job_id", job.ID,
		"stream_id", streamID,
		"delivery_id", deliveryID,
		"repo_full_name", repo.FullName,
		"trigger_type", trigger.triggerType,
	)

	writeJSON(w, http.StatusAccepted, map[string]string{
		"status":    "queued",
		"job_id":    job.ID.String(),
		"stream_id": streamID,
	})
}

func (h *Handler) compensateEnqueueFailure(ctx context.Context, job store.Job) {
	compCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), enqueueCompensationTimeout)
	defer cancel()

	expectedFrom := store.JobStatusQueued
	if _, err := h.store.TransitionJobStatus(compCtx, store.TransitionJobParams{
		JobID:              job.ID,
		ExpectedFromStatus: &expectedFrom,
		ToStatus:           store.JobStatusFailed,
		EventType:          "job.enqueue_failed",
		ErrorCode:          errorCodeEnqueueFailed,
		ErrorMessage:       "failed to enqueue job to Redis stream",
		Now:                h.now().UTC(),
	}); err != nil {
		if errors.Is(err, store.ErrConflict) {
			h.logger.WarnContext(compCtx, "job already claimed or transitioned before enqueue failure compensation",
				"job_id", job.ID,
				"err", err,
			)
			return
		}
		h.logger.ErrorContext(compCtx, "failed to mark unqueued job as FAILED",
			"job_id", job.ID,
			"err", err,
		)
	}
}

func parseValidatedHeader(raw string, maxLen int) (string, bool) {
	trimmed := strings.Trim(raw, " ")
	if trimmed == "" || len(trimmed) > maxLen {
		return "", false
	}
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if b < 0x20 || b > 0x7e {
			return "", false
		}
	}
	return trimmed, true
}

func sanitizeLogHeader(raw string) string {
	return truncateLogString(strings.TrimSpace(raw), maxLogHeaderLen)
}

func truncateLogString(raw string, maxBytes int) string {
	if raw == "" || maxBytes <= 0 {
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRuneInString(raw[i:])
		i += size
		if r == utf8.RuneError && size == 1 {
			continue
		}
		if r < 0x20 || r == 0x7f || !unicode.IsPrint(r) {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > maxBytes {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

func buildAuditPayload(deliveryID, event string, trigger parsedTrigger, repo store.Repository) (json.RawMessage, error) {
	summary := struct {
		DeliveryID    string            `json:"delivery_id"`
		Event         string            `json:"event"`
		Action        string            `json:"action"`
		TriggerType   store.TriggerType `json:"trigger_type"`
		RepoFullName  string            `json:"repo_full_name"`
		IssueNumber   *int64            `json:"issue_number,omitempty"`
		WorkflowRunID *int64            `json:"workflow_run_id,omitempty"`
		BaseSHA       string            `json:"base_sha,omitempty"`
	}{
		DeliveryID:    deliveryID,
		Event:         event,
		Action:        trigger.action,
		TriggerType:   trigger.triggerType,
		RepoFullName:  repo.FullName,
		IssueNumber:   trigger.issueNumber,
		WorkflowRunID: trigger.workflowRunID,
		BaseSHA:       trigger.baseSHA,
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		return nil, fmt.Errorf("marshal webhook audit summary: %w", err)
	}
	return json.RawMessage(raw), nil
}

func writeJSON(w http.ResponseWriter, statusCode int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(body)
}
