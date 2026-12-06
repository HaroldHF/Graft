package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/queue"
	"github.com/HaroldHF/Graft/internal/store"
	"github.com/HaroldHF/Graft/internal/webhook"
	"github.com/google/uuid"
)

func mapLookup(values map[string]string) config.LookupFunc {
	return func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	}
}

func validAPIEnv() map[string]string {
	// Low-entropy dummy secrets so gitleaks does not false-positive.
	return map[string]string{
		"GRAFT_HTTP_ADDR":       "127.0.0.1:0",
		"DATABASE_URL":          "postgres://graft:dummy-db-pass-0000@localhost:5432/graft?sslmode=disable",
		"REDIS_PASSWORD":        "dummy-redis-pass-0000",
		"GITHUB_WEBHOOK_SECRET": "dummy-webhook-key-0000",
	}
}

type fakeAPIStore struct {
	migrateErr error
	pingErr    error
	migrated   atomic.Bool
	closed     atomic.Bool
	reapCalls  atomic.Int32
	repo       store.Repository
}

func (f *fakeAPIStore) Migrate(_ context.Context) error {
	f.migrated.Store(true)
	return f.migrateErr
}

func (f *fakeAPIStore) Close() {
	f.closed.Store(true)
}

func (f *fakeAPIStore) Ping(_ context.Context) error {
	return f.pingErr
}

func (f *fakeAPIStore) GetRepositoryByGitHubID(_ context.Context, githubRepoID int64) (store.Repository, error) {
	if f.repo.GitHubRepoID == githubRepoID {
		return f.repo, nil
	}
	return store.Repository{}, store.ErrNotFound
}

func (f *fakeAPIStore) RegisterWebhookAndCreateJob(_ context.Context, params store.RegisterWebhookJobParams) (store.Job, error) {
	return store.Job{
		ID:           uuid.New(),
		RepositoryID: params.RepositoryID,
		DeliveryID:   params.DeliveryID,
		TriggerType:  params.TriggerType,
		IssueNumber:  params.IssueNumber,
		Status:       store.JobStatusQueued,
	}, nil
}

func (f *fakeAPIStore) TransitionJobStatus(_ context.Context, params store.TransitionJobParams) (store.Job, error) {
	return store.Job{ID: params.JobID, Status: params.ToStatus}, nil
}

func (f *fakeAPIStore) ReapStaleJobs(_ context.Context, _, _, _ time.Time) ([]store.Job, error) {
	f.reapCalls.Add(1)
	return nil, nil
}

type fakeAPIQueue struct {
	pingErr   error
	onEnqueue func(ctx context.Context, msg queue.JobMessage) error
	closed    atomic.Bool
	enqueued  atomic.Int32
}

func (f *fakeAPIQueue) Enqueue(ctx context.Context, msg queue.JobMessage) (string, error) {
	if f.onEnqueue != nil {
		if err := f.onEnqueue(ctx, msg); err != nil {
			return "", err
		}
	}
	f.enqueued.Add(1)
	return "1700000000-0", nil
}

func (f *fakeAPIQueue) Ping(_ context.Context) error {
	return f.pingErr
}

func (f *fakeAPIQueue) Close() error {
	f.closed.Store(true)
	return nil
}

func TestRunCLIAndStartupErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		nilCtx        bool
		canceled      bool
		nilStdout     bool
		args          []string
		env           map[string]string
		buildDeps     func() (runtimeDeps, func(t *testing.T))
		wantSubstr    string
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name:          "rejects nil context",
			nilCtx:        true,
			env:           validAPIEnv(),
			wantErr:       true,
			wantErrSubstr: "nil context",
		},
		{
			name:       "prints version summary without env vars",
			args:       []string{"-version"},
			env:        map[string]string{},
			wantSubstr: "graft-api version=",
		},
		{
			name:      "handles nil stdout safely with -version",
			nilStdout: true,
			args:      []string{"-version"},
			env:       map[string]string{},
		},
		{
			name:       "prints help and exits cleanly without env vars",
			args:       []string{"-h"},
			env:        map[string]string{},
			wantSubstr: "-version",
		},
		{
			name:          "fails fast when required env vars are missing",
			args:          nil,
			env:           map[string]string{},
			wantErr:       true,
			wantErrSubstr: "load config:",
		},
		{
			name:          "rejects unknown flag",
			args:          []string{"-unknown-flag"},
			env:           validAPIEnv(),
			wantErr:       true,
			wantErrSubstr: "parse flags:",
		},
		{
			name:          "rejects unexpected positional arguments",
			args:          []string{"version"},
			env:           validAPIEnv(),
			wantErr:       true,
			wantErrSubstr: "unexpected positional arguments:",
		},
		{
			name:          "honors canceled context",
			canceled:      true,
			env:           validAPIEnv(),
			wantErr:       true,
			wantErrSubstr: "context canceled before startup:",
		},
		{
			name: "fails fast when store open fails",
			env:  validAPIEnv(),
			buildDeps: func() (runtimeDeps, func(t *testing.T)) {
				return runtimeDeps{
					openStore: func(context.Context, config.DSN) (apiStore, error) {
						return nil, errors.New("db unreachable")
					},
				}, nil
			},
			wantErr:       true,
			wantErrSubstr: "open store:",
		},
		{
			name: "fails fast when database migration fails and closes store",
			env:  validAPIEnv(),
			buildDeps: func() (runtimeDeps, func(t *testing.T)) {
				st := &fakeAPIStore{migrateErr: errors.New("migration boom")}
				deps := runtimeDeps{
					openStore: func(context.Context, config.DSN) (apiStore, error) {
						return st, nil
					},
				}
				verify := func(t *testing.T) {
					t.Helper()
					if !st.closed.Load() {
						t.Fatal("expected store to be closed after migration failure")
					}
				}
				return deps, verify
			},
			wantErr:       true,
			wantErrSubstr: "run database migrations:",
		},
		{
			name: "fails fast when queue open fails and closes store",
			env:  validAPIEnv(),
			buildDeps: func() (runtimeDeps, func(t *testing.T)) {
				st := &fakeAPIStore{}
				deps := runtimeDeps{
					openStore: func(context.Context, config.DSN) (apiStore, error) {
						return st, nil
					},
					openQueue: func(context.Context, config.RedisConfig) (apiQueue, error) {
						return nil, errors.New("redis unreachable")
					},
				}
				verify := func(t *testing.T) {
					t.Helper()
					if !st.closed.Load() {
						t.Fatal("expected store to be closed after queue open failure")
					}
				}
				return deps, verify
			},
			wantErr:       true,
			wantErrSubstr: "open queue:",
		},
		{
			name: "fails fast when listen fails and closes store and queue",
			env:  validAPIEnv(),
			buildDeps: func() (runtimeDeps, func(t *testing.T)) {
				st := &fakeAPIStore{}
				q := &fakeAPIQueue{}
				deps := runtimeDeps{
					openStore: func(context.Context, config.DSN) (apiStore, error) {
						return st, nil
					},
					openQueue: func(context.Context, config.RedisConfig) (apiQueue, error) {
						return q, nil
					},
					listen: func(context.Context, string, string) (net.Listener, error) {
						return nil, errors.New("bind failed")
					},
				}
				verify := func(t *testing.T) {
					t.Helper()
					if !st.closed.Load() {
						t.Fatal("expected store to be closed after listen failure")
					}
					if !q.closed.Load() {
						t.Fatal("expected queue to be closed after listen failure")
					}
				}
				return deps, verify
			},
			wantErr:       true,
			wantErrSubstr: "listen on",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var ctx context.Context
			if !tc.nilCtx {
				ctx = context.Background()
				if tc.canceled {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					cancel()
				}
			}

			var deps runtimeDeps
			var verify func(t *testing.T)
			if tc.buildDeps != nil {
				deps, verify = tc.buildDeps()
			}

			var out bytes.Buffer
			var err error
			if tc.nilStdout {
				err = runWithDeps(ctx, tc.args, mapLookup(tc.env), nil, deps)
			} else {
				err = runWithDeps(ctx, tc.args, mapLookup(tc.env), &out, deps)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("run(%v) expected error, got nil", tc.args)
				}
				if tc.wantErrSubstr != "" && !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("run(%v) error = %q, want substring %q", tc.args, err.Error(), tc.wantErrSubstr)
				}
				if verify != nil {
					verify(t)
				}
				return
			}
			if err != nil {
				t.Fatalf("run(%v) unexpected error: %v", tc.args, err)
			}
			if tc.wantSubstr != "" && !strings.Contains(out.String(), tc.wantSubstr) {
				t.Fatalf("run(%v) output = %q, want substring %q", tc.args, out.String(), tc.wantSubstr)
			}
			if verify != nil {
				verify(t)
			}
		})
	}
}

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

type pipeListener struct {
	addr   pipeAddr
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener(addr string) *pipeListener {
	return &pipeListener{
		addr:   pipeAddr(addr),
		conns:  make(chan net.Conn),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return l.addr
}

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	clientConn, serverConn := net.Pipe()
	select {
	case l.conns <- serverConn:
		return clientConn, nil
	case <-l.closed:
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, ctx.Err()
	}
}

func TestRunHTTPServerReaperAndGracefulShutdown(t *testing.T) {
	t.Parallel()

	st := &fakeAPIStore{
		repo: store.Repository{
			ID:             uuid.New(),
			GitHubRepoID:   1001,
			FullName:       "HaroldHF/Graft",
			InstallationID: 555,
			Enabled:        true,
		},
	}
	q := &fakeAPIQueue{}
	ln := newPipeListener("in-memory:8080")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan string, 1)
	var out bytes.Buffer
	errCh := make(chan error, 1)

	deps := runtimeDeps{
		openStore: func(context.Context, config.DSN) (apiStore, error) { return st, nil },
		openQueue: func(context.Context, config.RedisConfig) (apiQueue, error) { return q, nil },
		listen:    func(context.Context, string, string) (net.Listener, error) { return ln, nil },
		onReady: func(addr string) {
			readyCh <- addr
		},
		reaperInterval:  15 * time.Millisecond,
		shutdownTimeout: 2 * time.Second,
	}

	go func() {
		errCh <- runWithDeps(ctx, nil, mapLookup(validAPIEnv()), &out, deps)
	}()

	select {
	case <-readyCh:
	case err := <-errCh:
		t.Fatalf("server exited prematurely: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for graft-api to start listening")
	}

	transport := &http.Transport{DialContext: ln.DialContext}
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: 2 * time.Second, Transport: transport}

	// Verify GET /healthz returns 200 OK.
	healthReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://graft.local/healthz", nil)
	if err != nil {
		t.Fatalf("new healthz request: %v", err)
	}
	healthResp, err := client.Do(healthReq)
	if err != nil {
		t.Fatalf("GET /healthz error = %v", err)
	}
	_ = healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", healthResp.StatusCode)
	}

	// Verify signed webhook request returns 202 Accepted and enqueues a job.
	payload := []byte(`{"action":"labeled","label":{"name":"graft-fix"},"issue":{"number":13},"repository":{"id":1001,"full_name":"HaroldHF/Graft"},"installation":{"id":555}}`)
	mac := hmac.New(sha256.New, []byte("dummy-webhook-key-0000"))
	_, _ = mac.Write(payload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	whReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://graft.local/api/v1/webhooks/github", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("new webhook request: %v", err)
	}
	whReq.Header.Set(webhook.HeaderEvent, "issues")
	whReq.Header.Set(webhook.HeaderDelivery, uuid.NewString())
	whReq.Header.Set(webhook.HeaderSignature256, sig)

	whResp, err := client.Do(whReq)
	if err != nil {
		t.Fatalf("POST webhook error = %v", err)
	}
	_ = whResp.Body.Close()
	if whResp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST webhook status = %d, want 202", whResp.StatusCode)
	}

	// Allow at least one background reaper tick before initiating graceful shutdown.
	deadline := time.Now().Add(time.Second)
	for st.reapCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if st.reapCalls.Load() == 0 {
		t.Fatal("expected background reaper to tick at least once")
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("graft-api graceful shutdown returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for graft-api graceful shutdown")
	}

	if !st.migrated.Load() {
		t.Fatal("expected database migrations to run on startup")
	}
	if !st.closed.Load() || !q.closed.Load() {
		t.Fatalf("expected store and queue to close cleanly (store=%v queue=%v)", st.closed.Load(), q.closed.Load())
	}
	if q.enqueued.Load() != 1 {
		t.Fatalf("expected 1 enqueued job, got %d", q.enqueued.Load())
	}

	logs := out.String()
	for _, secret := range []string{"dummy-db-pass-0000", "dummy-redis-pass-0000", "dummy-webhook-key-0000"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("startup/shutdown logs leaked secret %q: %s", secret, logs)
		}
	}
}

func newSignedWebhookRequest(t *testing.T) *http.Request {
	t.Helper()

	payload := []byte(`{"action":"labeled","label":{"name":"graft-fix"},"issue":{"number":13},"repository":{"id":1001,"full_name":"HaroldHF/Graft"},"installation":{"id":555}}`)
	mac := hmac.New(sha256.New, []byte("dummy-webhook-key-0000"))
	_, _ = mac.Write(payload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://graft.local/api/v1/webhooks/github", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("new webhook request: %v", err)
	}
	req.Header.Set(webhook.HeaderEvent, "issues")
	req.Header.Set(webhook.HeaderDelivery, uuid.NewString())
	req.Header.Set(webhook.HeaderSignature256, sig)
	return req
}

type errListener struct {
	addr pipeAddr
	err  error
}

func (l *errListener) Accept() (net.Conn, error) { return nil, l.err }
func (l *errListener) Close() error              { return nil }
func (l *errListener) Addr() net.Addr            { return l.addr }

func TestRunServeUnexpectedError(t *testing.T) {
	t.Parallel()

	st := &fakeAPIStore{}
	q := &fakeAPIQueue{}
	ln := &errListener{addr: pipeAddr("err-listener:0"), err: errors.New("accept boom")}

	var out bytes.Buffer
	deps := runtimeDeps{
		openStore:      func(context.Context, config.DSN) (apiStore, error) { return st, nil },
		openQueue:      func(context.Context, config.RedisConfig) (apiQueue, error) { return q, nil },
		listen:         func(context.Context, string, string) (net.Listener, error) { return ln, nil },
		reaperInterval: 50 * time.Millisecond,
	}

	err := runWithDeps(context.Background(), nil, mapLookup(validAPIEnv()), &out, deps)
	if err == nil || !strings.Contains(err.Error(), "http server exited:") || !strings.Contains(err.Error(), "accept boom") {
		t.Fatalf("runWithDeps() error = %v, want http server exited with accept boom", err)
	}
	if !st.closed.Load() || !q.closed.Load() {
		t.Fatalf("expected store and queue to close after serve error (store=%v queue=%v)", st.closed.Load(), q.closed.Load())
	}
}

func TestRunGracefulShutdownDrainsInFlightWebhook(t *testing.T) {
	t.Parallel()

	st := &fakeAPIStore{
		repo: store.Repository{
			ID:             uuid.New(),
			GitHubRepoID:   1001,
			FullName:       "HaroldHF/Graft",
			InstallationID: 555,
			Enabled:        true,
		},
	}

	enqueueStarted := make(chan struct{})
	releaseEnqueue := make(chan struct{})
	var enqueueCtxErr atomic.Value

	q := &fakeAPIQueue{
		onEnqueue: func(ctx context.Context, _ queue.JobMessage) error {
			close(enqueueStarted)
			select {
			case <-releaseEnqueue:
				if err := ctx.Err(); err != nil {
					enqueueCtxErr.Store(err)
					return err
				}
				return nil
			case <-ctx.Done():
				enqueueCtxErr.Store(ctx.Err())
				return ctx.Err()
			}
		},
	}
	ln := newPipeListener("in-memory:8081")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan string, 1)
	errCh := make(chan error, 1)
	var out bytes.Buffer

	deps := runtimeDeps{
		openStore:       func(context.Context, config.DSN) (apiStore, error) { return st, nil },
		openQueue:       func(context.Context, config.RedisConfig) (apiQueue, error) { return q, nil },
		listen:          func(context.Context, string, string) (net.Listener, error) { return ln, nil },
		onReady:         func(addr string) { readyCh <- addr },
		reaperInterval:  50 * time.Millisecond,
		shutdownTimeout: 2 * time.Second,
	}

	go func() {
		errCh <- runWithDeps(ctx, nil, mapLookup(validAPIEnv()), &out, deps)
	}()

	select {
	case <-readyCh:
	case err := <-errCh:
		t.Fatalf("server exited prematurely: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for graft-api to start listening")
	}

	transport := &http.Transport{DialContext: ln.DialContext}
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: 3 * time.Second, Transport: transport}

	type httpResult struct {
		status int
		err    error
	}
	respCh := make(chan httpResult, 1)
	go func() {
		resp, err := client.Do(newSignedWebhookRequest(t))
		if resp != nil {
			_ = resp.Body.Close()
			respCh <- httpResult{status: resp.StatusCode, err: err}
			return
		}
		respCh <- httpResult{err: err}
	}()

	select {
	case <-enqueueStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for webhook request to enter Enqueue")
	}

	// Simulate SIGTERM while the webhook request is mid-flight inside Enqueue.
	cancel()

	// Wait deterministically until srv.Shutdown closes the listener.
	select {
	case <-ln.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for srv.Shutdown to close listener")
	}

	select {
	case err := <-errCh:
		t.Fatalf("server exited before in-flight request drained: %v", err)
	default:
	}

	// Release the in-flight request and verify it completes with 202 Accepted.
	close(releaseEnqueue)

	select {
	case res := <-respCh:
		if res.err != nil {
			t.Fatalf("in-flight webhook request failed during graceful shutdown: %v", res.err)
		}
		if res.status != http.StatusAccepted {
			t.Fatalf("in-flight webhook status = %d, want 202", res.status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight webhook response")
	}

	if v := enqueueCtxErr.Load(); v != nil {
		t.Fatalf("in-flight request context was canceled during graceful shutdown: %v", v)
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("graft-api graceful shutdown returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for graft-api graceful shutdown")
	}

	if !st.closed.Load() || !q.closed.Load() {
		t.Fatalf("expected store and queue to close cleanly (store=%v queue=%v)", st.closed.Load(), q.closed.Load())
	}
	if q.enqueued.Load() != 1 {
		t.Fatalf("expected 1 enqueued job, got %d", q.enqueued.Load())
	}
}

func TestRunShutdownTimeoutForcesClose(t *testing.T) {
	t.Parallel()

	st := &fakeAPIStore{
		repo: store.Repository{
			ID:             uuid.New(),
			GitHubRepoID:   1001,
			FullName:       "HaroldHF/Graft",
			InstallationID: 555,
			Enabled:        true,
		},
	}

	enqueueStarted := make(chan struct{})
	handlerExited := make(chan struct{})
	var reqCanceled atomic.Bool

	q := &fakeAPIQueue{
		onEnqueue: func(ctx context.Context, _ queue.JobMessage) error {
			defer close(handlerExited)
			close(enqueueStarted)
			<-ctx.Done()
			reqCanceled.Store(true)
			return ctx.Err()
		},
	}
	ln := newPipeListener("in-memory:8082")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan string, 1)
	errCh := make(chan error, 1)
	var out bytes.Buffer

	deps := runtimeDeps{
		openStore:       func(context.Context, config.DSN) (apiStore, error) { return st, nil },
		openQueue:       func(context.Context, config.RedisConfig) (apiQueue, error) { return q, nil },
		listen:          func(context.Context, string, string) (net.Listener, error) { return ln, nil },
		onReady:         func(addr string) { readyCh <- addr },
		reaperInterval:  50 * time.Millisecond,
		shutdownTimeout: 80 * time.Millisecond,
	}

	go func() {
		errCh <- runWithDeps(ctx, nil, mapLookup(validAPIEnv()), &out, deps)
	}()

	select {
	case <-readyCh:
	case err := <-errCh:
		t.Fatalf("server exited prematurely: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for graft-api to start listening")
	}

	transport := &http.Transport{DialContext: ln.DialContext}
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: 3 * time.Second, Transport: transport}

	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		resp, err := client.Do(newSignedWebhookRequest(t))
		if err == nil && resp != nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-enqueueStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for webhook request to enter Enqueue")
	}

	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected shutdown timeout error, got nil")
		}
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "shutdown http server:") {
			t.Fatalf("runWithDeps() error = %v, want wrapped context.DeadlineExceeded", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for graft-api shutdown timeout")
	}

	select {
	case <-handlerExited:
	case <-time.After(2 * time.Second):
		t.Fatal("lingering handler did not unblock after shutdown timeout forced cancelReqs/Close")
	}
	if !reqCanceled.Load() {
		t.Fatal("expected request context to be canceled after shutdown timeout")
	}

	select {
	case <-clientDone:
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP client hung after srv.Close()")
	}

	if !st.closed.Load() || !q.closed.Load() {
		t.Fatalf("expected store and queue to close after shutdown timeout (store=%v queue=%v)", st.closed.Load(), q.closed.Load())
	}
}

func TestRunRejectsOversizedHeaders(t *testing.T) {
	t.Parallel()

	st := &fakeAPIStore{}
	q := &fakeAPIQueue{}
	ln := newPipeListener("in-memory:8083")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan string, 1)
	errCh := make(chan error, 1)
	var out bytes.Buffer

	deps := runtimeDeps{
		openStore:       func(context.Context, config.DSN) (apiStore, error) { return st, nil },
		openQueue:       func(context.Context, config.RedisConfig) (apiQueue, error) { return q, nil },
		listen:          func(context.Context, string, string) (net.Listener, error) { return ln, nil },
		onReady:         func(addr string) { readyCh <- addr },
		reaperInterval:  50 * time.Millisecond,
		shutdownTimeout: 2 * time.Second,
	}

	go func() {
		errCh <- runWithDeps(ctx, nil, mapLookup(validAPIEnv()), &out, deps)
	}()

	select {
	case <-readyCh:
	case err := <-errCh:
		t.Fatalf("server exited prematurely: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for graft-api to start listening")
	}

	transport := &http.Transport{DialContext: ln.DialContext}
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: 2 * time.Second, Transport: transport}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://graft.local/healthz", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("X-Oversized", strings.Repeat("a", 72<<10))

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("oversized header request error = %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("oversized header status = %d, want 431", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("graceful shutdown returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for graceful shutdown")
	}
}
