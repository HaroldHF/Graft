package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/queue"
	"github.com/HaroldHF/Graft/internal/store"
	"github.com/google/uuid"
)

// Low-entropy dummy secret so gitleaks does not false-positive.
const testWebhookSecret = "dummy-webhook-secret-0000"

func signPayload(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

type mockWebhookStore struct {
	mu          sync.Mutex
	repos       map[int64]store.Repository
	getRepoErr  error
	onGetRepo   func(ctx context.Context) error
	deliveries  map[string]store.Job
	registerErr error
	transitions []store.TransitionJobParams
	transErr    error
	pingErr     error
}

func newMockWebhookStore(repos ...store.Repository) *mockWebhookStore {
	m := &mockWebhookStore{
		repos:      make(map[int64]store.Repository, len(repos)),
		deliveries: make(map[string]store.Job),
	}
	for _, r := range repos {
		m.repos[r.GitHubRepoID] = r
	}
	return m
}

func (m *mockWebhookStore) GetRepositoryByGitHubID(ctx context.Context, githubRepoID int64) (store.Repository, error) {
	m.mu.Lock()
	hook := m.onGetRepo
	m.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return store.Repository{}, err
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getRepoErr != nil {
		return store.Repository{}, m.getRepoErr
	}
	r, ok := m.repos[githubRepoID]
	if !ok {
		return store.Repository{}, store.ErrNotFound
	}
	return r, nil
}

func (m *mockWebhookStore) RegisterWebhookAndCreateJob(_ context.Context, params store.RegisterWebhookJobParams) (store.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.registerErr != nil {
		return store.Job{}, m.registerErr
	}
	if _, exists := m.deliveries[params.DeliveryID]; exists {
		return store.Job{}, fmt.Errorf("%w: delivery_id=%s", store.ErrDuplicateDelivery, params.DeliveryID)
	}
	job := store.Job{
		ID:            uuid.New(),
		RepositoryID:  params.RepositoryID,
		DeliveryID:    params.DeliveryID,
		TriggerType:   params.TriggerType,
		IssueNumber:   params.IssueNumber,
		WorkflowRunID: params.WorkflowRunID,
		BaseSHA:       params.BaseSHA,
		Status:        store.JobStatusQueued,
		Attempt:       1,
		CreatedAt:     params.Now,
		UpdatedAt:     params.Now,
	}
	m.deliveries[params.DeliveryID] = job
	return job, nil
}

func (m *mockWebhookStore) TransitionJobStatus(_ context.Context, params store.TransitionJobParams) (store.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.transitions = append(m.transitions, params)
	if m.transErr != nil {
		return store.Job{}, m.transErr
	}
	return store.Job{
		ID:        params.JobID,
		Status:    params.ToStatus,
		ErrorCode: params.ErrorCode,
	}, nil
}

func (m *mockWebhookStore) Ping(_ context.Context) error {
	return m.pingErr
}

type mockEnqueuer struct {
	mu       sync.Mutex
	messages []queue.JobMessage
	err      error
	pingErr  error
}

func (m *mockEnqueuer) Enqueue(_ context.Context, msg queue.JobMessage) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return "", m.err
	}
	m.messages = append(m.messages, msg)
	return fmt.Sprintf("1700000000-%d", len(m.messages)), nil
}

func (m *mockEnqueuer) Ping(_ context.Context) error {
	return m.pingErr
}

func sampleRepo() store.Repository {
	return store.Repository{
		ID:             uuid.MustParse("11111111-1111-1111-1111-111111111111"),
		GitHubRepoID:   1001,
		FullName:       "HaroldHF/Graft",
		InstallationID: 555,
		DefaultBranch:  "main",
		TestCmd:        "go test ./...",
		Enabled:        true,
	}
}

func newTestRouter(t *testing.T, st *mockWebhookStore, q *mockEnqueuer, opts ...func(*Dependencies)) http.Handler {
	t.Helper()
	deps := Dependencies{
		Config: config.WebhookConfig{
			Secret:       config.Secret(testWebhookSecret),
			TriggerLabel: "graft-fix",
		},
		Store:       st,
		Queue:       q,
		DBPinger:    st,
		QueuePinger: q,
		Now:         func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) },
	}
	for _, opt := range opts {
		opt(&deps)
	}
	h, err := NewHandler(deps)
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}
	return h.Router()
}

func issueLabeledPayload(repoID int64, labelName string, issueNum int64) []byte {
	raw, _ := json.Marshal(map[string]any{
		"action": "labeled",
		"label":  map[string]any{"name": labelName},
		"issue":  map[string]any{"number": issueNum},
		"repository": map[string]any{
			"id":        repoID,
			"full_name": "HaroldHF/Graft",
		},
		"installation": map[string]any{"id": 555},
	})
	return raw
}

func workflowRunPayload(action, conclusion string, baseRepoID int64, headRepoID *int64, runID int64, sha string) []byte {
	wf := map[string]any{
		"id":         runID,
		"conclusion": conclusion,
		"head_sha":   sha,
	}
	if headRepoID != nil {
		wf["head_repository"] = map[string]any{
			"id":        *headRepoID,
			"full_name": "forker/Graft",
		}
	}
	raw, _ := json.Marshal(map[string]any{
		"action":       action,
		"workflow_run": wf,
		"repository": map[string]any{
			"id":        baseRepoID,
			"full_name": "HaroldHF/Graft",
		},
		"installation": map[string]any{"id": 555},
	})
	return raw
}

func TestWebhookHMACVerification(t *testing.T) {
	t.Parallel()

	validBody := issueLabeledPayload(1001, "graft-fix", 13)
	validSig := signPayload(testWebhookSecret, validBody)

	tests := []struct {
		name           string
		path           string
		body           []byte
		sigHeader      string
		maxBodyBytes   int64
		wantStatus     int
		wantBodySubstr string
		wantEnqueued   int
	}{
		{
			name:           "valid signature on canonical /api/v1/webhooks/github",
			path:           "/api/v1/webhooks/github",
			body:           validBody,
			sigHeader:      validSig,
			wantStatus:     http.StatusAccepted,
			wantBodySubstr: `"status":"queued"`,
			wantEnqueued:   1,
		},
		{
			name:           "valid signature on alias /webhooks/github",
			path:           "/webhooks/github",
			body:           validBody,
			sigHeader:      validSig,
			wantStatus:     http.StatusAccepted,
			wantBodySubstr: `"status":"queued"`,
			wantEnqueued:   1,
		},
		{
			name:           "missing signature returns 401",
			path:           "/webhooks/github",
			body:           validBody,
			sigHeader:      "",
			wantStatus:     http.StatusUnauthorized,
			wantBodySubstr: "invalid signature",
			wantEnqueued:   0,
		},
		{
			name:           "wrong signature prefix returns 401",
			path:           "/webhooks/github",
			body:           validBody,
			sigHeader:      "sha1=" + strings.Repeat("a", 64),
			wantStatus:     http.StatusUnauthorized,
			wantBodySubstr: "invalid signature",
			wantEnqueued:   0,
		},
		{
			name:           "non-hex signature returns 401",
			path:           "/webhooks/github",
			body:           validBody,
			sigHeader:      "sha256=" + strings.Repeat("z", 64),
			wantStatus:     http.StatusUnauthorized,
			wantBodySubstr: "invalid signature",
			wantEnqueued:   0,
		},
		{
			name:           "wrong HMAC secret returns 401",
			path:           "/webhooks/github",
			body:           validBody,
			sigHeader:      signPayload("wrong-secret-0000", validBody),
			wantStatus:     http.StatusUnauthorized,
			wantBodySubstr: "invalid signature",
			wantEnqueued:   0,
		},
		{
			name:           "invalid JSON with invalid signature fails HMAC 401 before JSON parse",
			path:           "/webhooks/github",
			body:           []byte("{not-json"),
			sigHeader:      "sha256=" + strings.Repeat("0", 64),
			wantStatus:     http.StatusUnauthorized,
			wantBodySubstr: "invalid signature",
			wantEnqueued:   0,
		},
		{
			name:           "body exceeding MaxBytesReader returns 413",
			path:           "/webhooks/github",
			body:           bytes.Repeat([]byte("a"), 256),
			sigHeader:      validSig,
			maxBodyBytes:   64,
			wantStatus:     http.StatusRequestEntityTooLarge,
			wantBodySubstr: "payload too large",
			wantEnqueued:   0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			st := newMockWebhookStore(sampleRepo())
			q := &mockEnqueuer{}
			router := newTestRouter(t, st, q, func(d *Dependencies) {
				if tc.maxBodyBytes > 0 {
					d.MaxBodyBytes = tc.maxBodyBytes
				}
			})

			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, tc.path, bytes.NewReader(tc.body))
			req.Header.Set(HeaderEvent, "issues")
			req.Header.Set(HeaderDelivery, uuid.NewString())
			if tc.sigHeader != "" {
				req.Header.Set(HeaderSignature256, tc.sigHeader)
			}

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantBodySubstr) {
				t.Fatalf("body = %q, want substring %q", rec.Body.String(), tc.wantBodySubstr)
			}
			if len(q.messages) != tc.wantEnqueued {
				t.Fatalf("enqueued count = %d, want %d", len(q.messages), tc.wantEnqueued)
			}
		})
	}
}

func TestWebhookDeliveryDeduplication(t *testing.T) {
	t.Parallel()

	st := newMockWebhookStore(sampleRepo())
	q := &mockEnqueuer{}
	router := newTestRouter(t, st, q)

	body := issueLabeledPayload(1001, "graft-fix", 13)
	sig := signPayload(testWebhookSecret, body)
	deliveryID := "delivery-uuid-dedup-001"

	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(body))
		req.Header.Set(HeaderEvent, "issues")
		req.Header.Set(HeaderDelivery, deliveryID)
		req.Header.Set(HeaderSignature256, sig)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	first := send()
	if first.Code != http.StatusAccepted {
		t.Fatalf("first delivery status = %d, want 202; body = %s", first.Code, first.Body.String())
	}
	if len(q.messages) != 1 {
		t.Fatalf("first delivery enqueued %d messages, want 1", len(q.messages))
	}

	second := send()
	if second.Code != http.StatusOK {
		t.Fatalf("duplicate delivery status = %d, want 200; body = %s", second.Code, second.Body.String())
	}
	if !strings.Contains(second.Body.String(), `"status":"duplicate"`) {
		t.Fatalf("duplicate delivery body = %q, want duplicate status", second.Body.String())
	}
	if len(q.messages) != 1 {
		t.Fatalf("duplicate delivery re-enqueued message: count = %d, want 1", len(q.messages))
	}
}

func TestWebhookForkRejection(t *testing.T) {
	t.Parallel()

	sameRepoID := int64(1001)
	forkRepoID := int64(9999)
	validSHA := "0123456789abcdef0123456789abcdef01234567"

	tests := []struct {
		name           string
		body           []byte
		wantStatus     int
		wantBodySubstr string
		wantEnqueued   int
	}{
		{
			name:           "external fork workflow_run failure is ignored",
			body:           workflowRunPayload("completed", "failure", sameRepoID, &forkRepoID, 500, validSHA),
			wantStatus:     http.StatusOK,
			wantBodySubstr: `"reason":"external_fork"`,
			wantEnqueued:   0,
		},
		{
			name:           "nil head_repository fails closed as external_fork",
			body:           workflowRunPayload("completed", "failure", sameRepoID, nil, 501, validSHA),
			wantStatus:     http.StatusOK,
			wantBodySubstr: `"reason":"external_fork"`,
			wantEnqueued:   0,
		},
		{
			name:           "same-repo successful workflow_run is ignored",
			body:           workflowRunPayload("completed", "success", sameRepoID, &sameRepoID, 502, validSHA),
			wantStatus:     http.StatusOK,
			wantBodySubstr: `"reason":"non_failure_conclusion"`,
			wantEnqueued:   0,
		},
		{
			name:           "same-repo non-completed workflow_run is ignored",
			body:           workflowRunPayload("requested", "failure", sameRepoID, &sameRepoID, 503, validSHA),
			wantStatus:     http.StatusOK,
			wantBodySubstr: `"reason":"unsupported_action"`,
			wantEnqueued:   0,
		},
		{
			name:           "same-repo failed workflow_run is accepted and enqueued",
			body:           workflowRunPayload("completed", "failure", sameRepoID, &sameRepoID, 504, validSHA),
			wantStatus:     http.StatusAccepted,
			wantBodySubstr: `"status":"queued"`,
			wantEnqueued:   1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			st := newMockWebhookStore(sampleRepo())
			q := &mockEnqueuer{}
			router := newTestRouter(t, st, q)

			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(tc.body))
			req.Header.Set(HeaderEvent, "workflow_run")
			req.Header.Set(HeaderDelivery, uuid.NewString())
			req.Header.Set(HeaderSignature256, signPayload(testWebhookSecret, tc.body))

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantBodySubstr) {
				t.Fatalf("body = %q, want substring %q", rec.Body.String(), tc.wantBodySubstr)
			}
			if len(q.messages) != tc.wantEnqueued {
				t.Fatalf("enqueued count = %d, want %d", len(q.messages), tc.wantEnqueued)
			}
			if tc.wantEnqueued == 1 {
				msg := q.messages[0]
				if msg.TriggerType != store.TriggerWorkflowRun || msg.WorkflowRunID == nil || *msg.WorkflowRunID != 504 || msg.BaseSHA != validSHA || msg.InstallationID != 555 {
					t.Fatalf("unexpected enqueued JobMessage: %+v", msg)
				}
			}
		})
	}
}

func TestWebhookEdgeCasesAndEnqueueCompensation(t *testing.T) {
	t.Parallel()

	t.Run("ignores ping, non-matching label, unregistered repo, and disabled repo", func(t *testing.T) {
		t.Parallel()
		disabled := sampleRepo()
		disabled.GitHubRepoID = 2002
		disabled.Enabled = false

		st := newMockWebhookStore(sampleRepo(), disabled)
		q := &mockEnqueuer{}
		router := newTestRouter(t, st, q)

		cases := []struct {
			name       string
			event      string
			body       []byte
			wantReason string
		}{
			{
				name:       "ping event",
				event:      "ping",
				body:       []byte(`{"zen":"keep it logically awesome"}`),
				wantReason: "ping",
			},
			{
				name:       "unsupported event",
				event:      "push",
				body:       []byte(`{}`),
				wantReason: "unsupported_event",
			},
			{
				name:       "label mismatch",
				event:      "issues",
				body:       issueLabeledPayload(1001, "bug", 13),
				wantReason: "label_mismatch",
			},
			{
				name:       "unregistered repository",
				event:      "issues",
				body:       issueLabeledPayload(99999, "graft-fix", 13),
				wantReason: "repository_not_registered",
			},
			{
				name:       "disabled repository",
				event:      "issues",
				body:       issueLabeledPayload(2002, "graft-fix", 13),
				wantReason: "repository_disabled",
			},
		}

		for _, tc := range cases {
			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(tc.body))
			req.Header.Set(HeaderEvent, tc.event)
			req.Header.Set(HeaderDelivery, uuid.NewString())
			req.Header.Set(HeaderSignature256, signPayload(testWebhookSecret, tc.body))

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: status = %d, want 200; body = %s", tc.name, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantReason) {
				t.Fatalf("%s: body = %q, want reason %q", tc.name, rec.Body.String(), tc.wantReason)
			}
		}
		if len(q.messages) != 0 {
			t.Fatalf("expected 0 enqueued messages, got %d", len(q.messages))
		}
	})

	t.Run("compensates job to FAILED ENQUEUE_FAILED when Redis Enqueue fails", func(t *testing.T) {
		t.Parallel()
		st := newMockWebhookStore(sampleRepo())
		q := &mockEnqueuer{err: errors.New("redis unavailable")}
		router := newTestRouter(t, st, q)

		body := issueLabeledPayload(1001, "graft-fix", 13)
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(body))
		req.Header.Set(HeaderEvent, "issues")
		req.Header.Set(HeaderDelivery, uuid.NewString())
		req.Header.Set(HeaderSignature256, signPayload(testWebhookSecret, body))

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body = %s", rec.Code, rec.Body.String())
		}
		if len(st.transitions) != 1 {
			t.Fatalf("expected 1 compensation transition, got %d", len(st.transitions))
		}
		tr := st.transitions[0]
		if tr.ToStatus != store.JobStatusFailed || tr.ErrorCode != errorCodeEnqueueFailed {
			t.Fatalf("unexpected compensation transition: %+v", tr)
		}
	})

	t.Run("rejects malformed JSON with valid HMAC as 400", func(t *testing.T) {
		t.Parallel()
		st := newMockWebhookStore(sampleRepo())
		q := &mockEnqueuer{}
		router := newTestRouter(t, st, q)

		body := []byte("{bad-json")
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(body))
		req.Header.Set(HeaderEvent, "issues")
		req.Header.Set(HeaderDelivery, uuid.NewString())
		req.Header.Set(HeaderSignature256, signPayload(testWebhookSecret, body))

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("rejects workflow_run with malformed head_sha before persistence", func(t *testing.T) {
		t.Parallel()
		sameRepoID := int64(1001)
		st := newMockWebhookStore(sampleRepo())
		q := &mockEnqueuer{}
		router := newTestRouter(t, st, q)

		body := workflowRunPayload("completed", "failure", sameRepoID, &sameRepoID, 505, "not-a-hex-sha!!")
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(body))
		req.Header.Set(HeaderEvent, "workflow_run")
		req.Header.Set(HeaderDelivery, uuid.NewString())
		req.Header.Set(HeaderSignature256, signPayload(testWebhookSecret, body))

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
		}
		if len(st.deliveries) != 0 || len(q.messages) != 0 {
			t.Fatalf("malformed head_sha must not persist or enqueue (deliveries=%d enqueued=%d)", len(st.deliveries), len(q.messages))
		}
	})
}

func TestHealthz(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		dbErr      error
		queueErr   error
		wantStatus int
		wantBody   string
	}{
		{
			name:       "all dependencies healthy",
			wantStatus: http.StatusOK,
			wantBody:   `"status":"ok"`,
		},
		{
			name:       "database unhealthy returns 503 without leaking error",
			dbErr:      errors.New("secret-db-detail-0000"),
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   `"status":"unhealthy"`,
		},
		{
			name:       "redis unhealthy returns 503 without leaking error",
			queueErr:   errors.New("secret-redis-detail-0000"),
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   `"status":"unhealthy"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := newMockWebhookStore()
			st.pingErr = tc.dbErr
			q := &mockEnqueuer{pingErr: tc.queueErr}
			router := newTestRouter(t, st, q)

			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/healthz", nil)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("GET /healthz status = %d, want %d", rec.Code, tc.wantStatus)
			}
			body := rec.Body.String()
			if !strings.Contains(body, tc.wantBody) {
				t.Fatalf("GET /healthz body = %q, want substring %q", body, tc.wantBody)
			}
			if strings.Contains(body, "secret-db-detail-0000") || strings.Contains(body, "secret-redis-detail-0000") {
				t.Fatalf("GET /healthz leaked internal error detail: %q", body)
			}
		})
	}
}

func TestWebhookSecretNonLeakage(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	st := newMockWebhookStore(sampleRepo())
	q := &mockEnqueuer{}
	h, err := NewHandler(Dependencies{
		Config: config.WebhookConfig{
			Secret:       config.Secret(testWebhookSecret),
			TriggerLabel: "graft-fix",
		},
		Store:  st,
		Queue:  q,
		Logger: slog.New(slog.NewJSONHandler(&logBuf, nil)),
	})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader([]byte(`{}`)))
	req.Header.Set(HeaderEvent, "issues")
	req.Header.Set(HeaderDelivery, "del-1")
	req.Header.Set(HeaderSignature256, "sha256="+strings.Repeat("0", 64))
	rec := httptest.NewRecorder()
	h.Router().ServeHTTP(rec, req)

	checks := map[string]string{
		"String":      h.String(),
		"%v":          fmt.Sprintf("%v", h),
		"%+v":         fmt.Sprintf("%+v", h),
		"%#v":         fmt.Sprintf("%#v", h),
		"response":    rec.Body.String(),
		"logs":        logBuf.String(),
		"slog_json":   "",
		"slog_text":   "",
		"jsonMarshal": "",
		"marshalText": "",
	}

	var slogJSONBuf, slogTextBuf bytes.Buffer
	slog.New(slog.NewJSONHandler(&slogJSONBuf, nil)).Info("handler-check", "handler", h)
	slog.New(slog.NewTextHandler(&slogTextBuf, nil)).Info("handler-check", "handler", h)
	checks["slog_json"] = slogJSONBuf.String()
	checks["slog_text"] = slogTextBuf.String()

	jsonBytes, err := json.Marshal(h)
	if err != nil {
		t.Fatalf("json.Marshal(h) error = %v", err)
	}
	checks["jsonMarshal"] = string(jsonBytes)

	textBytes, err := h.MarshalText()
	if err != nil {
		t.Fatalf("h.MarshalText() error = %v", err)
	}
	checks["marshalText"] = string(textBytes)

	for label, out := range checks {
		if strings.Contains(out, testWebhookSecret) {
			t.Fatalf("%s leaked webhook secret: %q", label, out)
		}
	}

	// Verify nil receiver safety for redaction methods.
	var nilHandler *Handler
	if got := nilHandler.String(); got != "<nil>" {
		t.Fatalf("nilHandler.String() = %q, want <nil>", got)
	}
	if got := nilHandler.GoString(); got != "<nil>" {
		t.Fatalf("nilHandler.GoString() = %q, want <nil>", got)
	}
	if got := nilHandler.LogValue().String(); got != "<nil>" {
		t.Fatalf("nilHandler.LogValue() = %q, want <nil>", got)
	}
	if got, err := nilHandler.MarshalText(); err != nil || string(got) != "<nil>" {
		t.Fatalf("nilHandler.MarshalText() = (%q, %v), want (<nil>, nil)", string(got), err)
	}
}

type failOnReadCloser struct {
	readCalled atomic.Bool
}

func (f *failOnReadCloser) Read(_ []byte) (int, error) {
	f.readCalled.Store(true)
	return 0, errors.New("unexpected body read")
}

func (f *failOnReadCloser) Close() error {
	return nil
}

func TestIsValidSignatureHeader(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		header string
		want   bool
	}{
		{name: "valid lowercase hex", header: "sha256=" + strings.Repeat("a", 64), want: true},
		{name: "valid uppercase hex", header: "sha256=" + strings.Repeat("F", 64), want: true},
		{name: "valid with surrounding spaces", header: "  sha256=" + strings.Repeat("0", 64) + "  ", want: true},
		{name: "empty", header: "", want: false},
		{name: "wrong prefix", header: "sha1=" + strings.Repeat("a", 64), want: false},
		{name: "too short", header: "sha256=" + strings.Repeat("a", 63), want: false},
		{name: "too long", header: "sha256=" + strings.Repeat("a", 65), want: false},
		{name: "non-hex chars", header: "sha256=" + strings.Repeat("g", 64), want: false},
		{name: "trailing newline rejected", header: "sha256=" + strings.Repeat("a", 64) + "\n", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := IsValidSignatureHeader(tc.header); got != tc.want {
				t.Fatalf("IsValidSignatureHeader(%q) = %v, want %v", tc.header, got, tc.want)
			}
		})
	}
}

func TestWebhookPreReadGuardsAndBounded401Logs(t *testing.T) {
	t.Parallel()

	validBody := issueLabeledPayload(1001, "graft-fix", 13)
	validSig := signPayload(testWebhookSecret, validBody)

	t.Run("rejects invalid or duplicate signature before reading body", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			sigs []string
		}{
			{name: "missing signature", sigs: nil},
			{name: "bad prefix", sigs: []string{"sha1=" + strings.Repeat("a", 64)}},
			{name: "non-hex", sigs: []string{"sha256=" + strings.Repeat("z", 64)}},
			{name: "duplicate signature headers", sigs: []string{validSig, validSig}},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				st := newMockWebhookStore(sampleRepo())
				q := &mockEnqueuer{}
				router := newTestRouter(t, st, q)

				bodyReader := &failOnReadCloser{}
				req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", nil)
				req.Body = bodyReader
				req.ContentLength = 128
				req.Header.Set(HeaderEvent, "issues")
				req.Header.Set(HeaderDelivery, uuid.NewString())
				for _, s := range tc.sigs {
					req.Header.Add(HeaderSignature256, s)
				}

				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)

				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("status = %d, want 401; body = %s", rec.Code, rec.Body.String())
				}
				if bodyReader.readCalled.Load() {
					t.Fatalf("request body must not be read when signature header is missing/invalid/duplicate")
				}
			})
		}
	})

	t.Run("rejects oversized ContentLength before reading body", func(t *testing.T) {
		t.Parallel()
		st := newMockWebhookStore(sampleRepo())
		q := &mockEnqueuer{}
		router := newTestRouter(t, st, q, func(d *Dependencies) {
			d.MaxBodyBytes = 64
		})

		bodyReader := &failOnReadCloser{}
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", nil)
		req.Body = bodyReader
		req.ContentLength = 1024
		req.Header.Set(HeaderEvent, "issues")
		req.Header.Set(HeaderDelivery, uuid.NewString())
		req.Header.Set(HeaderSignature256, validSig)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413; body = %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "payload too large") {
			t.Fatalf("body = %q, want payload too large", rec.Body.String())
		}
		if bodyReader.readCalled.Load() {
			t.Fatalf("request body must not be read when ContentLength exceeds maxBodyBytes")
		}
	})

	t.Run("rejects chunked oversized body via MaxBytesReader", func(t *testing.T) {
		t.Parallel()
		st := newMockWebhookStore(sampleRepo())
		q := &mockEnqueuer{}
		router := newTestRouter(t, st, q, func(d *Dependencies) {
			d.MaxBodyBytes = 64
		})

		chunked := io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("x"), 256)))
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", nil)
		req.Body = chunked
		req.ContentLength = -1
		req.Header.Set(HeaderEvent, "issues")
		req.Header.Set(HeaderDelivery, uuid.NewString())
		req.Header.Set(HeaderSignature256, validSig)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413; body = %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "payload too large") {
			t.Fatalf("body = %q, want payload too large", rec.Body.String())
		}
	})

	t.Run("truncates and sanitizes untrusted headers in 401 logs", func(t *testing.T) {
		t.Parallel()
		var logBuf bytes.Buffer
		st := newMockWebhookStore(sampleRepo())
		q := &mockEnqueuer{}
		router := newTestRouter(t, st, q, func(d *Dependencies) {
			d.Logger = slog.New(slog.NewJSONHandler(&logBuf, nil))
		})

		hugeEvent := "ev\r\n\x00\x1b[31m" + strings.Repeat("E", 512)
		hugeDelivery := "del\r\n\t\x00\xff" + strings.Repeat("D", 512)

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader([]byte(`{}`)))
		req.Header.Set(HeaderEvent, hugeEvent)
		req.Header.Set(HeaderDelivery, hugeDelivery)
		req.Header.Set(HeaderSignature256, "sha256="+strings.Repeat("0", 64))

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}

		var entry map[string]any
		if err := json.Unmarshal(logBuf.Bytes(), &entry); err != nil {
			t.Fatalf("decode log entry %q: %v", logBuf.String(), err)
		}
		for _, key := range []string{"event", "delivery_id"} {
			val, ok := entry[key].(string)
			if !ok {
				t.Fatalf("log entry missing string field %q: %+v", key, entry)
			}
			if len(val) > maxLogHeaderLen {
				t.Fatalf("log field %q length = %d, want <= %d", key, len(val), maxLogHeaderLen)
			}
			for _, r := range val {
				if r < 0x20 || r == 0x7f || !unicode.IsPrint(r) {
					t.Fatalf("log field %q contains control/non-printable rune %q in %q", key, r, val)
				}
			}
		}
	})
}

func TestWebhookHeaderValidation(t *testing.T) {
	t.Parallel()

	validBody := issueLabeledPayload(1001, "graft-fix", 13)
	validSig := signPayload(testWebhookSecret, validBody)

	tests := []struct {
		name           string
		events         []string
		deliveries     []string
		wantBodySubstr string
	}{
		{
			name:           "duplicate X-GitHub-Event header returns 400",
			events:         []string{"issues", "ping"},
			deliveries:     []string{"del-dup-event"},
			wantBodySubstr: "duplicate X-GitHub-Event header",
		},
		{
			name:           "duplicate X-GitHub-Delivery header returns 400",
			events:         []string{"issues"},
			deliveries:     []string{"del-1", "del-2"},
			wantBodySubstr: "duplicate X-GitHub-Delivery header",
		},
		{
			name:           "missing X-GitHub-Event returns 400",
			events:         nil,
			deliveries:     []string{"del-1"},
			wantBodySubstr: "invalid X-GitHub-Event header",
		},
		{
			name:           "oversized X-GitHub-Event > 64 bytes returns 400",
			events:         []string{strings.Repeat("a", 65)},
			deliveries:     []string{"del-1"},
			wantBodySubstr: "invalid X-GitHub-Event header",
		},
		{
			name:           "non-printable X-GitHub-Event returns 400",
			events:         []string{"issues\n"},
			deliveries:     []string{"del-1"},
			wantBodySubstr: "invalid X-GitHub-Event header",
		},
		{
			name:           "invalid UTF-8 X-GitHub-Delivery returns 400",
			events:         []string{"issues"},
			deliveries:     []string{"del-\xff\xfe"},
			wantBodySubstr: "invalid X-GitHub-Delivery header",
		},
		{
			name:           "oversized X-GitHub-Delivery > 128 bytes returns 400",
			events:         []string{"issues"},
			deliveries:     []string{strings.Repeat("d", 129)},
			wantBodySubstr: "invalid X-GitHub-Delivery header",
		},
		{
			name:           "control char in X-GitHub-Delivery returns 400",
			events:         []string{"issues"},
			deliveries:     []string{"del-1\r\n"},
			wantBodySubstr: "invalid X-GitHub-Delivery header",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := newMockWebhookStore(sampleRepo())
			q := &mockEnqueuer{}
			router := newTestRouter(t, st, q)

			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(validBody))
			req.Header.Set(HeaderSignature256, validSig)
			for _, ev := range tc.events {
				req.Header.Add(HeaderEvent, ev)
			}
			for _, del := range tc.deliveries {
				req.Header.Add(HeaderDelivery, del)
			}

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantBodySubstr) {
				t.Fatalf("body = %q, want substring %q", rec.Body.String(), tc.wantBodySubstr)
			}
			if len(st.deliveries) != 0 || len(q.messages) != 0 {
				t.Fatalf("invalid header must not persist or enqueue (deliveries=%d enqueued=%d)", len(st.deliveries), len(q.messages))
			}
		})
	}
}

func TestWebhookCaseInsensitiveAndConcurrentDeduplication(t *testing.T) {
	t.Parallel()

	t.Run("case-insensitive delivery deduplication persists lowercased ID", func(t *testing.T) {
		t.Parallel()
		st := newMockWebhookStore(sampleRepo())
		q := &mockEnqueuer{}
		router := newTestRouter(t, st, q)

		body := issueLabeledPayload(1001, "graft-fix", 13)
		sig := signPayload(testWebhookSecret, body)

		send := func(deliveryID string) *httptest.ResponseRecorder {
			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(body))
			req.Header.Set(HeaderEvent, "issues")
			req.Header.Set(HeaderDelivery, deliveryID)
			req.Header.Set(HeaderSignature256, sig)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}

		first := send("550E8400-E29B-41D4-A716-446655440000")
		if first.Code != http.StatusAccepted {
			t.Fatalf("first status = %d, want 202; body = %s", first.Code, first.Body.String())
		}
		if _, ok := st.deliveries["550e8400-e29b-41d4-a716-446655440000"]; !ok {
			t.Fatalf("expected lowercased delivery ID in store, got keys: %v", st.deliveries)
		}

		second := send("550e8400-e29b-41d4-a716-446655440000")
		if second.Code != http.StatusOK || !strings.Contains(second.Body.String(), `"status":"duplicate"`) {
			t.Fatalf("second status = %d body = %s, want 200 duplicate", second.Code, second.Body.String())
		}
		if len(q.messages) != 1 {
			t.Fatalf("enqueued count = %d, want 1", len(q.messages))
		}
	})

	t.Run("concurrent duplicate deliveries enqueue exactly once", func(t *testing.T) {
		t.Parallel()
		st := newMockWebhookStore(sampleRepo())
		q := &mockEnqueuer{}
		router := newTestRouter(t, st, q)

		body := issueLabeledPayload(1001, "graft-fix", 13)
		sig := signPayload(testWebhookSecret, body)

		const workers = 20
		var accepted atomic.Int32
		var duplicates atomic.Int32
		var unexpected atomic.Int32

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := range workers {
			deliveryID := "CONCURRENT-DELIVERY-UUID-001"
			if i%2 == 0 {
				deliveryID = strings.ToLower(deliveryID)
			}
			go func(delID string) {
				defer wg.Done()
				<-start
				req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(body))
				req.Header.Set(HeaderEvent, "issues")
				req.Header.Set(HeaderDelivery, delID)
				req.Header.Set(HeaderSignature256, sig)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				switch {
				case rec.Code == http.StatusAccepted && strings.Contains(rec.Body.String(), `"status":"queued"`):
					accepted.Add(1)
				case rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), `"status":"duplicate"`):
					duplicates.Add(1)
				default:
					unexpected.Add(1)
				}
			}(deliveryID)
		}
		close(start)
		wg.Wait()

		if unexpected.Load() != 0 {
			t.Fatalf("unexpected responses = %d, want 0", unexpected.Load())
		}
		if accepted.Load() != 1 || duplicates.Load() != workers-1 {
			t.Fatalf("accepted=%d duplicates=%d, want 1 and %d", accepted.Load(), duplicates.Load(), workers-1)
		}
		q.mu.Lock()
		enqueued := len(q.messages)
		q.mu.Unlock()
		if enqueued != 1 {
			t.Fatalf("enqueued messages = %d, want 1", enqueued)
		}
	})
}

func TestWebhookHardenedForkAndInstallationGuards(t *testing.T) {
	t.Parallel()

	validSHA := "0123456789abcdef0123456789abcdef01234567"

	makeWorkflowRun := func(event string, prs []map[string]any, installID *int64) []byte {
		wf := map[string]any{
			"id":         int64(700),
			"event":      event,
			"conclusion": "failure",
			"head_sha":   validSHA,
			"head_repository": map[string]any{
				"id":        int64(1001),
				"full_name": "HaroldHF/Graft",
			},
		}
		if prs != nil {
			wf["pull_requests"] = prs
		}
		payload := map[string]any{
			"action":       "completed",
			"workflow_run": wf,
			"repository": map[string]any{
				"id":        int64(1001),
				"full_name": "HaroldHF/Graft",
			},
		}
		if installID != nil {
			payload["installation"] = map[string]any{"id": *installID}
		}
		raw, _ := json.Marshal(payload)
		return raw
	}

	makeIssueWithInstall := func(installID *int64) []byte {
		payload := map[string]any{
			"action": "labeled",
			"label":  map[string]any{"name": "graft-fix"},
			"issue":  map[string]any{"number": 42},
			"repository": map[string]any{
				"id":        int64(1001),
				"full_name": "HaroldHF/Graft",
			},
		}
		if installID != nil {
			payload["installation"] = map[string]any{"id": *installID}
		}
		raw, _ := json.Marshal(payload)
		return raw
	}

	validInstall := int64(555)
	wrongInstall := int64(999)
	zeroInstall := int64(0)

	tests := []struct {
		name           string
		event          string
		body           []byte
		wantStatus     int
		wantBodySubstr string
		wantEnqueued   int
		wantWarnLog    bool
	}{
		{
			name:           "pull_request_target workflow_run rejected as external_fork",
			event:          "workflow_run",
			body:           makeWorkflowRun("pull_request_target", nil, &validInstall),
			wantStatus:     http.StatusOK,
			wantBodySubstr: `"reason":"external_fork"`,
			wantEnqueued:   0,
		},
		{
			name:  "workflow_run pull_requests with fork head repo rejected as external_fork",
			event: "workflow_run",
			body: makeWorkflowRun("pull_request", []map[string]any{
				{"head": map[string]any{"repo": map[string]any{"id": int64(9999), "full_name": "forker/Graft"}}},
			}, &validInstall),
			wantStatus:     http.StatusOK,
			wantBodySubstr: `"reason":"external_fork"`,
			wantEnqueued:   0,
		},
		{
			name:  "workflow_run pull_requests with nil head rejected as external_fork",
			event: "workflow_run",
			body: makeWorkflowRun("pull_request", []map[string]any{
				{},
			}, &validInstall),
			wantStatus:     http.StatusOK,
			wantBodySubstr: `"reason":"external_fork"`,
			wantEnqueued:   0,
		},
		{
			name:  "workflow_run pull_requests with nil head.repo rejected as external_fork",
			event: "workflow_run",
			body: makeWorkflowRun("pull_request", []map[string]any{
				{"head": map[string]any{}},
			}, &validInstall),
			wantStatus:     http.StatusOK,
			wantBodySubstr: `"reason":"external_fork"`,
			wantEnqueued:   0,
		},
		{
			name:  "workflow_run pull_requests with same-repo head accepted",
			event: "workflow_run",
			body: makeWorkflowRun("pull_request", []map[string]any{
				{"head": map[string]any{"repo": map[string]any{"id": int64(1001), "full_name": "HaroldHF/Graft"}}},
			}, &validInstall),
			wantStatus:     http.StatusAccepted,
			wantBodySubstr: `"status":"queued"`,
			wantEnqueued:   1,
		},
		{
			name:           "issues webhook missing installation.id ignored as installation_mismatch",
			event:          "issues",
			body:           makeIssueWithInstall(nil),
			wantStatus:     http.StatusOK,
			wantBodySubstr: `"reason":"installation_mismatch"`,
			wantEnqueued:   0,
			wantWarnLog:    true,
		},
		{
			name:           "issues webhook zero installation.id ignored as installation_mismatch",
			event:          "issues",
			body:           makeIssueWithInstall(&zeroInstall),
			wantStatus:     http.StatusOK,
			wantBodySubstr: `"reason":"installation_mismatch"`,
			wantEnqueued:   0,
			wantWarnLog:    true,
		},
		{
			name:           "issues webhook mismatched installation.id ignored as installation_mismatch",
			event:          "issues",
			body:           makeIssueWithInstall(&wrongInstall),
			wantStatus:     http.StatusOK,
			wantBodySubstr: `"reason":"installation_mismatch"`,
			wantEnqueued:   0,
			wantWarnLog:    true,
		},
		{
			name:           "workflow_run mismatched installation.id ignored as installation_mismatch",
			event:          "workflow_run",
			body:           makeWorkflowRun("push", nil, &wrongInstall),
			wantStatus:     http.StatusOK,
			wantBodySubstr: `"reason":"installation_mismatch"`,
			wantEnqueued:   0,
			wantWarnLog:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var logBuf bytes.Buffer
			st := newMockWebhookStore(sampleRepo())
			q := &mockEnqueuer{}
			router := newTestRouter(t, st, q, func(d *Dependencies) {
				d.Logger = slog.New(slog.NewJSONHandler(&logBuf, nil))
			})

			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(tc.body))
			req.Header.Set(HeaderEvent, tc.event)
			req.Header.Set(HeaderDelivery, uuid.NewString())
			req.Header.Set(HeaderSignature256, signPayload(testWebhookSecret, tc.body))

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantBodySubstr) {
				t.Fatalf("body = %q, want substring %q", rec.Body.String(), tc.wantBodySubstr)
			}
			if len(q.messages) != tc.wantEnqueued {
				t.Fatalf("enqueued = %d, want %d", len(q.messages), tc.wantEnqueued)
			}
			if tc.wantWarnLog && !strings.Contains(logBuf.String(), `"level":"WARN"`) {
				t.Fatalf("expected WARN log for installation mismatch, got %q", logBuf.String())
			}
		})
	}
}

func TestWebhookPayloadValidationNullAndEmptySHA(t *testing.T) {
	t.Parallel()

	sameRepoID := int64(1001)
	tests := []struct {
		name  string
		event string
		body  []byte
	}{
		{name: "issues JSON null", event: "issues", body: []byte("null")},
		{name: "issues whitespace-padded JSON null", event: "issues", body: []byte("  null  ")},
		{name: "issues JSON array", event: "issues", body: []byte("[]")},
		{name: "workflow_run JSON null", event: "workflow_run", body: []byte("null")},
		{name: "workflow_run empty head_sha", event: "workflow_run", body: workflowRunPayload("completed", "failure", sameRepoID, &sameRepoID, 510, "")},
		{name: "workflow_run whitespace head_sha", event: "workflow_run", body: workflowRunPayload("completed", "failure", sameRepoID, &sameRepoID, 511, "   ")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := newMockWebhookStore(sampleRepo())
			q := &mockEnqueuer{}
			router := newTestRouter(t, st, q)

			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(tc.body))
			req.Header.Set(HeaderEvent, tc.event)
			req.Header.Set(HeaderDelivery, uuid.NewString())
			req.Header.Set(HeaderSignature256, signPayload(testWebhookSecret, tc.body))

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "invalid webhook payload") {
				t.Fatalf("body = %q, want invalid webhook payload", rec.Body.String())
			}
			if len(st.deliveries) != 0 || len(q.messages) != 0 {
				t.Fatalf("rejected payload must not persist or enqueue")
			}
		})
	}
}

func TestWebhookPreCommitValidationStoreErrorsAndCompensation(t *testing.T) {
	t.Parallel()

	validBody := issueLabeledPayload(1001, "graft-fix", 13)
	validSig := signPayload(testWebhookSecret, validBody)

	t.Run("corrupt repo.FullName returns 500 without consuming delivery_id", func(t *testing.T) {
		t.Parallel()
		corruptRepo := sampleRepo()
		corruptRepo.FullName = "invalid-no-slash"
		st := newMockWebhookStore(corruptRepo)
		q := &mockEnqueuer{}
		router := newTestRouter(t, st, q)

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(validBody))
		req.Header.Set(HeaderEvent, "issues")
		req.Header.Set(HeaderDelivery, "del-corrupt-repo")
		req.Header.Set(HeaderSignature256, validSig)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body = %s", rec.Code, rec.Body.String())
		}
		if len(st.deliveries) != 0 {
			t.Fatalf("corrupt repo must not consume delivery_id, got %d deliveries", len(st.deliveries))
		}
		if len(q.messages) != 0 {
			t.Fatalf("corrupt repo must not enqueue, got %d messages", len(q.messages))
		}
	})

	t.Run("GetRepositoryByGitHubID DB error returns 500 without leaking error", func(t *testing.T) {
		t.Parallel()
		st := newMockWebhookStore(sampleRepo())
		st.getRepoErr = errors.New("secret-pg-conn-error-0000")
		q := &mockEnqueuer{}
		router := newTestRouter(t, st, q)

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(validBody))
		req.Header.Set(HeaderEvent, "issues")
		req.Header.Set(HeaderDelivery, "del-getrepo-err")
		req.Header.Set(HeaderSignature256, validSig)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body = %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "secret-pg-conn-error-0000") {
			t.Fatalf("response leaked internal DB error: %q", rec.Body.String())
		}
	})

	t.Run("RegisterWebhookAndCreateJob DB error returns 500 without leaking error", func(t *testing.T) {
		t.Parallel()
		st := newMockWebhookStore(sampleRepo())
		st.registerErr = errors.New("secret-tx-error-0000")
		q := &mockEnqueuer{}
		router := newTestRouter(t, st, q)

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(validBody))
		req.Header.Set(HeaderEvent, "issues")
		req.Header.Set(HeaderDelivery, "del-register-err")
		req.Header.Set(HeaderSignature256, validSig)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body = %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "secret-tx-error-0000") {
			t.Fatalf("response leaked internal DB error: %q", rec.Body.String())
		}
		if len(q.messages) != 0 {
			t.Fatalf("enqueued = %d, want 0", len(q.messages))
		}
	})

	t.Run("compensateEnqueueFailure logs WARN on store.ErrConflict and ERROR on other DB errors", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name          string
			transErr      error
			wantLogLevel  string
			wantLogSubstr string
		}{
			{
				name:          "store.ErrConflict logs WARN",
				transErr:      fmt.Errorf("%w: already claimed", store.ErrConflict),
				wantLogLevel:  `"level":"WARN"`,
				wantLogSubstr: "job already claimed or transitioned before enqueue failure compensation",
			},
			{
				name:          "generic transition error logs ERROR",
				transErr:      errors.New("db write failed"),
				wantLogLevel:  `"level":"ERROR"`,
				wantLogSubstr: "failed to mark unqueued job as FAILED",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var logBuf bytes.Buffer
				st := newMockWebhookStore(sampleRepo())
				st.transErr = tc.transErr
				q := &mockEnqueuer{err: errors.New("redis timeout")}
				router := newTestRouter(t, st, q, func(d *Dependencies) {
					d.Logger = slog.New(slog.NewJSONHandler(&logBuf, nil))
				})

				req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(validBody))
				req.Header.Set(HeaderEvent, "issues")
				req.Header.Set(HeaderDelivery, uuid.NewString())
				req.Header.Set(HeaderSignature256, validSig)

				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)

				if rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("status = %d, want 503; body = %s", rec.Code, rec.Body.String())
				}
				logs := logBuf.String()
				if !strings.Contains(logs, tc.wantLogSubstr) {
					t.Fatalf("logs = %q, want substring %q", logs, tc.wantLogSubstr)
				}
				// Verify the specific compensation log line has the expected level.
				matchedLine := false
				for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
					if strings.Contains(line, tc.wantLogSubstr) {
						matchedLine = true
						if !strings.Contains(line, tc.wantLogLevel) {
							t.Fatalf("compensation log line = %q, want level %s", line, tc.wantLogLevel)
						}
					}
				}
				if !matchedLine {
					t.Fatalf("did not find compensation log line in %q", logs)
				}
			})
		}
	})
}

func TestWebhookOpTimeoutAndPanicRecovery(t *testing.T) {
	t.Parallel()

	validBody := issueLabeledPayload(1001, "graft-fix", 13)
	validSig := signPayload(testWebhookSecret, validBody)

	t.Run("enforces request-scoped OpTimeout on DB operations", func(t *testing.T) {
		t.Parallel()
		st := newMockWebhookStore(sampleRepo())
		var hadDeadline bool
		st.onGetRepo = func(ctx context.Context) error {
			_, hadDeadline = ctx.Deadline()
			<-ctx.Done()
			return ctx.Err()
		}
		q := &mockEnqueuer{}
		router := newTestRouter(t, st, q, func(d *Dependencies) {
			d.OpTimeout = 25 * time.Millisecond
		})

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(validBody))
		req.Header.Set(HeaderEvent, "issues")
		req.Header.Set(HeaderDelivery, uuid.NewString())
		req.Header.Set(HeaderSignature256, validSig)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if !hadDeadline {
			t.Fatalf("expected DB context to carry an operation deadline")
		}
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500 on op timeout; body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("recovers panics via structured h.logger without leaking secret", func(t *testing.T) {
		t.Parallel()
		var logBuf bytes.Buffer
		st := newMockWebhookStore(sampleRepo())
		st.onGetRepo = func(_ context.Context) error {
			panic("boom with " + testWebhookSecret)
		}
		q := &mockEnqueuer{}
		router := newTestRouter(t, st, q, func(d *Dependencies) {
			d.Logger = slog.New(slog.NewJSONHandler(&logBuf, nil))
		})

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(validBody))
		req.Header.Set(HeaderEvent, "issues")
		req.Header.Set(HeaderDelivery, uuid.NewString())
		req.Header.Set(HeaderSignature256, validSig)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body = %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"error":"internal server error"`) {
			t.Fatalf("body = %q, want internal server error JSON", rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), testWebhookSecret) {
			t.Fatalf("panic response leaked webhook secret: %q", rec.Body.String())
		}
		logs := logBuf.String()
		if !strings.Contains(logs, `"level":"ERROR"`) || !strings.Contains(logs, "panic recovered in HTTP handler") {
			t.Fatalf("expected structured ERROR panic log, got %q", logs)
		}
		if strings.Contains(logs, testWebhookSecret) {
			t.Fatalf("panic log leaked webhook secret: %q", logs)
		}
		if !strings.Contains(logs, "[REDACTED]") {
			t.Fatalf("expected scrubbed [REDACTED] marker in panic log, got %q", logs)
		}
	})
}
