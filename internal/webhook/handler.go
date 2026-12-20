// Package webhook implements the Control Plane HTTP router, health check
// endpoint, and idempotent GitHub App webhook ingestion handler (FR-01, T-11).
package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	maxLogPanicLen = 512
)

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

	req, ok := h.verifyAndReadRequest(ctx, w, r)
	if !ok {
		return
	}

	trigger, err := parseTrigger(req.event, req.body, h.cfg.TriggerLabel)
	if err != nil {
		h.logger.WarnContext(ctx, "webhook rejected: invalid payload",
			"event", req.event,
			"delivery_id", req.deliveryID,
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
			"event", req.event,
			"delivery_id", req.deliveryID,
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

	repo, ok := h.lookupAuthorizedRepo(opCtx, w, req.event, req.deliveryID, trigger)
	if !ok {
		return
	}

	h.persistAndEnqueueJob(opCtx, w, req.event, req.deliveryID, trigger, repo)
}

func writeJSON(w http.ResponseWriter, statusCode int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(body)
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
