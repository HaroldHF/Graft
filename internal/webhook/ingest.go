package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/HaroldHF/Graft/internal/queue"
	"github.com/HaroldHF/Graft/internal/store"
	"github.com/google/uuid"
)

const (
	enqueueCompensationTimeout = 5 * time.Second
	errorCodeEnqueueFailed     = "ENQUEUE_FAILED"
	maxEventHeaderLen          = 64
	maxDeliveryHeaderLen       = 128
	maxLogHeaderLen            = 64
)

var validationPlaceholderJobID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

type verifiedWebhookRequest struct {
	event      string
	deliveryID string
	body       []byte
}

func (h *Handler) verifyAndReadRequest(ctx context.Context, w http.ResponseWriter, r *http.Request) (verifiedWebhookRequest, bool) {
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
		return verifiedWebhookRequest{}, false
	}
	sigHeader := sigValues[0]

	if r.ContentLength > h.maxBodyBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
			"status": "error",
			"error":  "payload too large",
		})
		return verifiedWebhookRequest{}, false
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.maxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
				"status": "error",
				"error":  "payload too large",
			})
			return verifiedWebhookRequest{}, false
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"status": "error",
			"error":  "failed to read request body",
		})
		return verifiedWebhookRequest{}, false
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
		return verifiedWebhookRequest{}, false
	}

	if len(r.Header.Values(HeaderEvent)) > 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"status": "error",
			"error":  "duplicate X-GitHub-Event header",
		})
		return verifiedWebhookRequest{}, false
	}
	event, ok := parseValidatedHeader(r.Header.Get(HeaderEvent), maxEventHeaderLen)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"status": "error",
			"error":  "invalid X-GitHub-Event header",
		})
		return verifiedWebhookRequest{}, false
	}

	if len(r.Header.Values(HeaderDelivery)) > 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"status": "error",
			"error":  "duplicate X-GitHub-Delivery header",
		})
		return verifiedWebhookRequest{}, false
	}
	deliveryRaw, ok := parseValidatedHeader(r.Header.Get(HeaderDelivery), maxDeliveryHeaderLen)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"status": "error",
			"error":  "invalid X-GitHub-Delivery header",
		})
		return verifiedWebhookRequest{}, false
	}

	return verifiedWebhookRequest{
		event:      event,
		deliveryID: strings.ToLower(deliveryRaw),
		body:       body,
	}, true
}

func (h *Handler) lookupAuthorizedRepo(
	ctx context.Context,
	w http.ResponseWriter,
	event, deliveryID string,
	trigger parsedTrigger,
) (store.Repository, bool) {
	repo, err := h.store.GetRepositoryByGitHubID(ctx, trigger.githubRepoID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			h.logger.InfoContext(ctx, "webhook ignored: repository not registered",
				"event", event,
				"delivery_id", deliveryID,
				"github_repo_id", trigger.githubRepoID,
				"repo_full_name", trigger.repoFullName,
			)
			writeJSON(w, http.StatusOK, map[string]string{
				"status": "ignored",
				"reason": "repository_not_registered",
			})
			return store.Repository{}, false
		}
		h.logger.ErrorContext(ctx, "webhook repository lookup failed",
			"event", event,
			"delivery_id", deliveryID,
			"github_repo_id", trigger.githubRepoID,
			"err", err,
		)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"status": "error",
			"error":  "internal server error",
		})
		return store.Repository{}, false
	}

	if trigger.installationID <= 0 || trigger.installationID != repo.InstallationID {
		h.logger.WarnContext(ctx, "webhook ignored: installation mismatch",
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
		return store.Repository{}, false
	}

	if !repo.Enabled {
		h.logger.InfoContext(ctx, "webhook ignored: repository disabled",
			"event", event,
			"delivery_id", deliveryID,
			"repo_full_name", repo.FullName,
		)
		writeJSON(w, http.StatusOK, map[string]string{
			"status": "ignored",
			"reason": "repository_disabled",
		})
		return store.Repository{}, false
	}

	return repo, true
}

func (h *Handler) persistAndEnqueueJob(
	ctx context.Context,
	w http.ResponseWriter,
	event, deliveryID string,
	trigger parsedTrigger,
	repo store.Repository,
) {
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
		h.logger.ErrorContext(ctx, "repository record failed job message pre-validation",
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
		h.logger.ErrorContext(ctx, "failed to marshal webhook audit payload",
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
	job, err := h.store.RegisterWebhookAndCreateJob(ctx, store.RegisterWebhookJobParams{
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
			h.logger.InfoContext(ctx, "webhook duplicate delivery ignored",
				"event", event,
				"delivery_id", deliveryID,
				"repo_full_name", repo.FullName,
			)
			writeJSON(w, http.StatusOK, map[string]string{
				"status": "duplicate",
			})
			return
		}
		h.logger.ErrorContext(ctx, "failed to persist webhook job",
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

	streamID, err := h.queue.Enqueue(ctx, msg)
	if err != nil {
		h.logger.ErrorContext(ctx, "failed to enqueue job to Redis stream",
			"job_id", job.ID,
			"delivery_id", deliveryID,
			"repo_full_name", repo.FullName,
			"err", err,
		)
		h.compensateEnqueueFailure(ctx, job)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status": "error",
			"error":  "failed to enqueue job",
		})
		return
	}

	h.logger.InfoContext(ctx, "webhook accepted and job enqueued",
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
