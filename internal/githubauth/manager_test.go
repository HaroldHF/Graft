package githubauth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testClock struct {
	mu  sync.RWMutex
	now time.Time
}

func newTestClock(t time.Time) *testClock {
	return &testClock{now: t.UTC()}
}

func (c *testClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type stubTimeoutNetErr struct {
	msg string
}

func (e stubTimeoutNetErr) Error() string   { return e.msg }
func (e stubTimeoutNetErr) Timeout() bool   { return true }
func (e stubTimeoutNetErr) Temporary() bool { return true }

type closeNotifyReadCloser struct {
	io.Reader
	onClose func()
	once    sync.Once
}

func (c *closeNotifyReadCloser) Close() error {
	c.once.Do(func() {
		if c.onClose != nil {
			c.onClose()
		}
	})
	return nil
}

func verifyBearerJWT(authHeader string, pub *rsa.PublicKey, expectedAppID int64, expectedNow time.Time) error {
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return fmt.Errorf("expected Bearer Authorization header, got %q", authHeader)
	}
	tokenStr := strings.TrimPrefix(authHeader, "Bearer ")
	parts := strings.Split(tokenStr, ".")
	if len(parts) != 3 {
		return fmt.Errorf("expected 3 JWT parts, got %d", len(parts))
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return fmt.Errorf("decode JWT signature: %w", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		return fmt.Errorf("verify JWT signature: %w", err)
	}

	claimsJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return fmt.Errorf("decode JWT claims: %w", err)
	}
	var claims jwtClaims
	if err := json.Unmarshal(claimsJSON, &claims); err != nil {
		return fmt.Errorf("unmarshal JWT claims: %w", err)
	}
	nowUnix := expectedNow.UTC().Unix()
	if claims.Iss != strconv.FormatInt(expectedAppID, 10) {
		return fmt.Errorf("unexpected iss: got %q, want %d", claims.Iss, expectedAppID)
	}
	if claims.Iat != nowUnix-60 || claims.Exp != nowUnix+540 {
		return fmt.Errorf("unexpected JWT timestamps: iat=%d exp=%d now=%d", claims.Iat, claims.Exp, nowUnix)
	}
	return nil
}

func waitForFlightWaiters(t *testing.T, m *Manager, installationID int64, want int) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.RLock()
		var got int
		if f := m.activeFlights[installationID]; f != nil {
			got = f.waiters
		}
		m.mu.RUnlock()
		if got == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for installation %d flight waiters == %d", installationID, want)
}

func waitForTotalFlightWaiters(t *testing.T, m *Manager, installationIDs []int64, wantTotal int) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.RLock()
		total := 0
		for _, id := range installationIDs {
			if f := m.activeFlights[id]; f != nil {
				total += f.waiters
			}
		}
		m.mu.RUnlock()
		if total == wantTotal {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for total active flight waiters == %d", wantTotal)
}

func TestOptionsValidation(t *testing.T) {
	t.Parallel()

	_, pkcs1PEM, _ := generateTestRSAKey(t, 2048)

	tests := []struct {
		name                string
		opts                []Option
		wantBaseURL         string
		wantRefreshMargin   time.Duration
		wantExchangeTimeout time.Duration
		wantErrTarget       error
		wantErrSubstr       string
		forbidSubstr        string
	}{
		{
			name:                "valid defaults",
			wantBaseURL:         DefaultBaseURL,
			wantRefreshMargin:   DefaultRefreshMargin,
			wantExchangeTimeout: DefaultExchangeTimeout,
		},
		{
			name: "valid custom base URL with trailing slash and nil option/logger",
			opts: []Option{
				nil,
				WithBaseURL("https://ghe.example.com:8443/api/v3/"),
				WithLogger(nil),
				WithRefreshMargin(3 * time.Minute),
				WithExchangeTimeout(10 * time.Second),
			},
			wantBaseURL:         "https://ghe.example.com:8443/api/v3",
			wantRefreshMargin:   3 * time.Minute,
			wantExchangeTimeout: 10 * time.Second,
		},
		{
			name: "valid max boundary durations",
			opts: []Option{
				WithRefreshMargin(MaxRefreshMargin),
				WithExchangeTimeout(MaxExchangeTimeout),
			},
			wantBaseURL:         DefaultBaseURL,
			wantRefreshMargin:   MaxRefreshMargin,
			wantExchangeTimeout: MaxExchangeTimeout,
		},
		{
			name:          "empty base URL rejected",
			opts:          []Option{WithBaseURL("")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "base URL is required",
		},
		{
			name:          "base URL with leading whitespace rejected",
			opts:          []Option{WithBaseURL(" https://api.github.com")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "whitespace, control, or non-ASCII",
		},
		{
			name:          "base URL with internal space rejected",
			opts:          []Option{WithBaseURL("https://api.github.com/api v3")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "whitespace, control, or non-ASCII",
		},
		{
			name:          "base URL with non-ASCII whitespace rejected",
			opts:          []Option{WithBaseURL("https://api.github.com/api\u00a0v3")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "whitespace, control, or non-ASCII",
		},
		{
			name:          "base URL with control char rejected",
			opts:          []Option{WithBaseURL("https://api.github.com\n")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "whitespace, control, or non-ASCII",
		},
		{
			name:          "non-HTTP scheme rejected",
			opts:          []Option{WithBaseURL("ftp://api.github.com")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "http:// or https://",
		},
		{
			name:          "opaque URL rejected",
			opts:          []Option{WithBaseURL("https:api.github.com")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "http:// or https://",
		},
		{
			name:          "missing host rejected",
			opts:          []Option{WithBaseURL("https:///app")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "non-empty host",
		},
		{
			name:          "userinfo rejected without leaking secret",
			opts:          []Option{WithBaseURL("https://user:test-url-secret-0001@api.github.com")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "must not contain userinfo",
			forbidSubstr:  "test-url-secret-0001",
		},
		{
			name:          "malformed URL with secret rejected without raw url.Error",
			opts:          []Option{WithBaseURL("https://user:test-url-secret-0002@api.github.com:badport")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "valid HTTP/HTTPS URL",
			forbidSubstr:  "test-url-secret-0002",
		},
		{
			name:          "fragment rejected",
			opts:          []Option{WithBaseURL("https://api.github.com#section")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "fragment",
		},
		{
			name:          "bare trailing hash rejected",
			opts:          []Option{WithBaseURL("https://api.github.com#")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "fragment",
		},
		{
			name:          "query rejected",
			opts:          []Option{WithBaseURL("https://api.github.com?foo=bar")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "query parameters",
		},
		{
			name:          "dot-dot path segment rejected",
			opts:          []Option{WithBaseURL("https://api.github.com/api/v3/..")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "dot segments",
		},
		{
			name:          "single dot path segment rejected",
			opts:          []Option{WithBaseURL("https://api.github.com/./api")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "dot segments",
		},
		{
			name:          "empty trailing port rejected",
			opts:          []Option{WithBaseURL("https://api.github.com:")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "empty port",
		},
		{
			name:          "port 0 rejected",
			opts:          []Option{WithBaseURL("https://api.github.com:0")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "between 1 and 65535",
		},
		{
			name:          "port 70000 rejected",
			opts:          []Option{WithBaseURL("https://api.github.com:70000")},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "between 1 and 65535",
		},
		{
			name:          "nil http client rejected",
			opts:          []Option{WithHTTPClient(nil)},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "http client must not be nil",
		},
		{
			name:          "nil clock rejected",
			opts:          []Option{WithClock(nil)},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "clock function must not be nil",
		},
		{
			name:          "zero refresh margin rejected",
			opts:          []Option{WithRefreshMargin(0)},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "refresh margin must be > 0",
		},
		{
			name:          "negative refresh margin rejected",
			opts:          []Option{WithRefreshMargin(-time.Minute)},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "refresh margin must be > 0",
		},
		{
			name:          "refresh margin exceeding max rejected",
			opts:          []Option{WithRefreshMargin(time.Hour)},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "refresh margin must be > 0 and <=",
		},
		{
			name:          "refresh margin MaxInt64 rejected",
			opts:          []Option{WithRefreshMargin(math.MaxInt64)},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "refresh margin must be > 0 and <=",
		},
		{
			name:          "zero exchange timeout rejected",
			opts:          []Option{WithExchangeTimeout(0)},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "exchange timeout must be > 0",
		},
		{
			name:          "negative exchange timeout rejected",
			opts:          []Option{WithExchangeTimeout(-time.Second)},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "exchange timeout must be > 0",
		},
		{
			name:          "exchange timeout exceeding max rejected",
			opts:          []Option{WithExchangeTimeout(6 * time.Minute)},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "exchange timeout must be > 0 and <=",
		},
		{
			name:          "exchange timeout MaxInt64 rejected",
			opts:          []Option{WithExchangeTimeout(math.MaxInt64)},
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "exchange timeout must be > 0 and <=",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mgr, err := NewFromPEM(42, pkcs1PEM, tc.opts...)
			if tc.wantErrTarget != nil {
				if err == nil {
					t.Fatalf("expected error wrapping %v, got nil", tc.wantErrTarget)
				}
				if !errors.Is(err, tc.wantErrTarget) {
					t.Fatalf("expected errors.Is(%v, %v) = true", err, tc.wantErrTarget)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("expected error %q to contain %q", err.Error(), tc.wantErrSubstr)
				}
				if tc.forbidSubstr != "" && strings.Contains(err.Error(), tc.forbidSubstr) {
					t.Fatalf("error leaked secret %q: %q", tc.forbidSubstr, err.Error())
				}
				var urlErr *url.Error
				if errors.As(err, &urlErr) {
					t.Fatalf("returned raw *url.Error: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if mgr == nil {
				t.Fatal("expected non-nil Manager")
			}
			if mgr.baseURL != tc.wantBaseURL {
				t.Fatalf("baseURL = %q, want %q", mgr.baseURL, tc.wantBaseURL)
			}
			if mgr.refreshMargin != tc.wantRefreshMargin {
				t.Fatalf("refreshMargin = %s, want %s", mgr.refreshMargin, tc.wantRefreshMargin)
			}
			if mgr.exchangeTimeout != tc.wantExchangeTimeout {
				t.Fatalf("exchangeTimeout = %s, want %s", mgr.exchangeTimeout, tc.wantExchangeTimeout)
			}
		})
	}
}

func TestToken_InputValidation(t *testing.T) {
	t.Parallel()

	_, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	mgr, err := NewFromPEM(42, pkcs1PEM)
	if err != nil {
		t.Fatalf("NewFromPEM: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	expiredCtx, expireCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	t.Cleanup(expireCancel)

	// Ensure Invalidate handles nil manager and invalid IDs safely.
	var nilMgr *Manager
	nilMgr.Invalidate(10)
	mgr.Invalidate(0)
	mgr.Invalidate(-5)

	tests := []struct {
		name          string
		mgr           *Manager
		ctx           context.Context
		installID     int64
		wantErrTarget error
		wantErrSubstr string
	}{
		{
			name:          "nil manager",
			mgr:           nil,
			ctx:           context.Background(),
			installID:     1,
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "nil token manager",
		},
		{
			name:          "nil context",
			mgr:           mgr,
			ctx:           nil,
			installID:     1,
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "context is required",
		},
		{
			name:          "zero installation_id",
			mgr:           mgr,
			ctx:           context.Background(),
			installID:     0,
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "installation_id must be > 0",
		},
		{
			name:          "negative installation_id",
			mgr:           mgr,
			ctx:           context.Background(),
			installID:     -99,
			wantErrTarget: ErrInvalidInput,
			wantErrSubstr: "installation_id must be > 0",
		},
		{
			name:          "already canceled context",
			mgr:           mgr,
			ctx:           canceledCtx,
			installID:     1,
			wantErrTarget: context.Canceled,
			wantErrSubstr: "context canceled",
		},
		{
			name:          "already expired deadline context",
			mgr:           mgr,
			ctx:           expiredCtx,
			installID:     1,
			wantErrTarget: context.DeadlineExceeded,
			wantErrSubstr: "context deadline exceeded",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := tc.mgr.Token(tc.ctx, tc.installID)
			if err == nil {
				t.Fatalf("expected error wrapping %v, got nil", tc.wantErrTarget)
			}
			if !errors.Is(err, tc.wantErrTarget) {
				t.Fatalf("expected errors.Is(%v, %v) = true", err, tc.wantErrTarget)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("expected error %q to contain %q", err.Error(), tc.wantErrSubstr)
			}
		})
	}
}

func TestToken_CacheHitAndProactiveRefreshBoundary(t *testing.T) {
	t.Parallel()

	key, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	const (
		appID          int64 = 555
		installationID int64 = 42
	)
	clock := newTestClock(time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))

	var exchanges atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := exchanges.Add(1)
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if r.URL.Path != "/app/installations/42/access_tokens" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if got := r.Header.Get("Accept"); got != githubAcceptHeader {
			t.Errorf("unexpected Accept header: %q", got)
		}
		if got := r.Header.Get("X-GitHub-Api-Version"); got != githubAPIVersion {
			t.Errorf("unexpected X-GitHub-Api-Version: %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != githubUserAgent {
			t.Errorf("unexpected User-Agent: %q", got)
		}
		if err := verifyBearerJWT(r.Header.Get("Authorization"), &key.PublicKey, appID, clock.Now()); err != nil {
			t.Errorf("verifyBearerJWT: %v", err)
			http.Error(w, "invalid jwt", http.StatusUnauthorized)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		resp := accessTokenResponse{
			Token:     fmt.Sprintf("test-token-install42-gen%04d", count),
			ExpiresAt: clock.Now().Add(time.Hour).Format(time.RFC3339),
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	mgr, err := NewFromPEM(
		appID,
		pkcs1PEM,
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithClock(clock.Now),
	)
	if err != nil {
		t.Fatalf("NewFromPEM: %v", err)
	}

	// 1. Cold start mints gen 1 (expires at T0 + 60m).
	tok1, err := mgr.Token(context.Background(), installationID)
	if err != nil {
		t.Fatalf("Token cold start: %v", err)
	}
	if tok1 != "test-token-install42-gen0001" {
		t.Fatalf("unexpected token: %q", tok1)
	}
	if got := exchanges.Load(); got != 1 {
		t.Fatalf("expected 1 exchange, got %d", got)
	}

	// 2. Remaining TTL == 5m0s (exact refreshMargin): must still be a cache hit.
	clock.Advance(55 * time.Minute)
	tokHit, err := mgr.Token(context.Background(), installationID)
	if err != nil {
		t.Fatalf("Token at exact 5m0s TTL: %v", err)
	}
	if tokHit != tok1 {
		t.Fatalf("expected cached token %q at exact 5m0s TTL, got %q", tok1, tokHit)
	}
	if got := exchanges.Load(); got != 1 {
		t.Fatalf("expected 1 exchange at exact 5m0s TTL, got %d", got)
	}

	// 3. Remaining TTL == 4m59s (< 5m refreshMargin): must proactively refresh.
	clock.Advance(time.Second)
	tok2, err := mgr.Token(context.Background(), installationID)
	if err != nil {
		t.Fatalf("Token at 4m59s TTL: %v", err)
	}
	if tok2 != "test-token-install42-gen0002" {
		t.Fatalf("expected refreshed token gen0002, got %q", tok2)
	}
	if got := exchanges.Load(); got != 2 {
		t.Fatalf("expected 2 exchanges after proactive refresh, got %d", got)
	}
}

func TestToken_InvalidateForcesRefreshAndBlocksStaleWriteBack(t *testing.T) {
	t.Parallel()

	_, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	clock := newTestClock(time.Date(2026, 12, 11, 13, 0, 0, 0, time.UTC))

	req1Started := make(chan struct{})
	releaseReq1 := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(releaseReq1) }) }
	var reqCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		if n == 1 {
			close(req1Started)
			select {
			case <-releaseReq1:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(accessTokenResponse{
			Token:     fmt.Sprintf("test-token-inv-%04d", n),
			ExpiresAt: clock.Now().Add(time.Hour).Format(time.RFC3339),
		})
	}))
	defer srv.Close()
	defer releaseFn()

	mgr, err := NewFromPEM(
		77,
		pkcs1PEM,
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithClock(clock.Now),
	)
	if err != nil {
		t.Fatalf("NewFromPEM: %v", err)
	}

	// Start request #1 (pre-invalidation flight).
	caller1Done := make(chan struct {
		tok string
		err error
	}, 1)
	go func() {
		tok, err := mgr.Token(context.Background(), 100)
		caller1Done <- struct {
			tok string
			err error
		}{tok: tok, err: err}
	}()

	<-req1Started

	// Invalidate while request #1 is still in flight.
	mgr.Invalidate(100)

	// Caller 2 must immediately start a fresh flight (request #2) and cache token #2.
	tok2, err := mgr.Token(context.Background(), 100)
	if err != nil {
		t.Fatalf("caller 2 Token after Invalidate: %v", err)
	}
	if tok2 != "test-token-inv-0002" {
		t.Fatalf("expected fresh token test-token-inv-0002, got %q", tok2)
	}

	// Now let stale request #1 complete.
	releaseFn()
	res1 := <-caller1Done
	if res1.err != nil {
		t.Fatalf("caller 1 unexpected error: %v", res1.err)
	}

	// Subsequent call must still receive fresh token #2 from cache (stale flight must NOT overwrite cache).
	tok3, err := mgr.Token(context.Background(), 100)
	if err != nil {
		t.Fatalf("caller 3 Token: %v", err)
	}
	if tok3 != "test-token-inv-0002" {
		t.Fatalf("stale flight overwrote cache: got %q, want test-token-inv-0002", tok3)
	}
	if got := reqCount.Load(); got != 2 {
		t.Fatalf("expected exactly 2 exchanges, got %d", got)
	}

	// Explicit Invalidate on warm cache forces request #3.
	mgr.Invalidate(100)
	tok4, err := mgr.Token(context.Background(), 100)
	if err != nil {
		t.Fatalf("caller 4 Token after second Invalidate: %v", err)
	}
	if tok4 != "test-token-inv-0003" {
		t.Fatalf("expected fresh token test-token-inv-0003, got %q", tok4)
	}
	if got := reqCount.Load(); got != 3 {
		t.Fatalf("expected 3 exchanges, got %d", got)
	}
}

func TestToken_CanceledOlderFlightCannotDowngradeFresherCache(t *testing.T) {
	t.Parallel()

	_, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	baseNow := time.Date(2026, 12, 11, 13, 30, 0, 0, time.UTC)
	clock := newTestClock(baseNow)

	req1Started := make(chan struct{})
	releaseReq1 := make(chan struct{})
	req1BodyClosed := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(releaseReq1) }) }
	defer releaseFn()

	var reqCount atomic.Int32
	transport := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		n := reqCount.Add(1)
		if n == 1 {
			close(req1Started)
			<-releaseReq1
			payload, _ := json.Marshal(accessTokenResponse{
				Token:     "test-token-older-0001",
				ExpiresAt: baseNow.Add(time.Hour).Format(time.RFC3339),
			})
			return &http.Response{
				StatusCode: http.StatusCreated,
				Header:     make(http.Header),
				Body: &closeNotifyReadCloser{
					Reader:  bytes.NewReader(payload),
					onClose: func() { close(req1BodyClosed) },
				},
			}, nil
		}
		payload, _ := json.Marshal(accessTokenResponse{
			Token:     "test-token-fresher-0002",
			ExpiresAt: baseNow.Add(65 * time.Minute).Format(time.RFC3339),
		})
		return &http.Response{
			StatusCode: http.StatusCreated,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(payload)),
		}, nil
	})

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	mgr, err := NewFromPEM(
		78,
		pkcs1PEM,
		WithBaseURL("https://api.github.test"),
		WithHTTPClient(&http.Client{Transport: transport}),
		WithClock(clock.Now),
		WithLogger(logger),
	)
	if err != nil {
		t.Fatalf("NewFromPEM: %v", err)
	}

	// 1. Caller 1 starts flight1 (gen=0), then cancels ctx1 without bumping generation.
	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, err := mgr.Token(ctx1, 950)
		err1Ch <- err
	}()
	<-req1Started
	cancel1()
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 expected context.Canceled, got %v", err)
	}

	// 2. Caller 2 starts flight2 (still gen=0) and caches a fresher token (expires at T0+65m).
	clock.Advance(5 * time.Minute)
	tok2, err := mgr.Token(context.Background(), 950)
	if err != nil {
		t.Fatalf("caller 2 Token: %v", err)
	}
	if tok2 != "test-token-fresher-0002" {
		t.Fatalf("expected fresher token, got %q", tok2)
	}

	// 3. Let canceled older flight1 finish returning its older token (expires at T0+60m).
	releaseFn()
	<-req1BodyClosed

	// Also run a synchronous older-expiration flight directly to prove deterministically
	// that runExchangeFlight neither downgrades the cache nor emits a refresh debug log.
	logBuf.Reset()
	olderTransport := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		payload, _ := json.Marshal(accessTokenResponse{
			Token:     "test-token-older-sync-0003",
			ExpiresAt: baseNow.Add(60 * time.Minute).Format(time.RFC3339),
		})
		return &http.Response{
			StatusCode: http.StatusCreated,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(payload)),
		}, nil
	})
	mgr.httpClient.Transport = olderTransport
	staleCtx, staleCancel := context.WithTimeout(context.Background(), time.Second)
	_, err = mgr.runExchangeFlight(950, &exchangeFlight{
		id:     999,
		gen:    0,
		sfKey:  "950:999",
		ctx:    staleCtx,
		cancel: staleCancel,
	})
	if err != nil {
		t.Fatalf("runExchangeFlight: %v", err)
	}

	// Cache must retain the fresher token (expires at T0+65m), and no refresh log should fire.
	tok3, err := mgr.Token(context.Background(), 950)
	if err != nil {
		t.Fatalf("caller 3 Token: %v", err)
	}
	if tok3 != "test-token-fresher-0002" {
		t.Fatalf("older flight downgraded cache: got %q, want test-token-fresher-0002", tok3)
	}
	if logBuf.Len() != 0 {
		t.Fatalf("expected no refresh debug log for discarded older flight, got: %s", logBuf.String())
	}
}

func TestToken_FreshWaiterReplacesExpiredFlight(t *testing.T) {
	t.Parallel()

	_, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	clock := newTestClock(time.Date(2026, 12, 11, 13, 45, 0, 0, time.UTC))

	req1Started := make(chan struct{})
	releaseReq1 := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(releaseReq1) }) }
	defer releaseFn()

	var reqCount atomic.Int32
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := reqCount.Add(1)
		if n == 1 {
			close(req1Started)
			// Simulate a transport that is slow to unwind after flightCtx expires.
			<-releaseReq1
			return nil, r.Context().Err()
		}
		payload, _ := json.Marshal(accessTokenResponse{
			Token:     "test-token-fresh-after-expired-0002",
			ExpiresAt: clock.Now().Add(time.Hour).Format(time.RFC3339),
		})
		return &http.Response{
			StatusCode: http.StatusCreated,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(payload)),
		}, nil
	})

	mgr, err := NewFromPEM(
		79,
		pkcs1PEM,
		WithBaseURL("https://api.github.test"),
		WithHTTPClient(&http.Client{Transport: transport}),
		WithClock(clock.Now),
		WithExchangeTimeout(30*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewFromPEM: %v", err)
	}

	caller1Err := make(chan error, 1)
	go func() {
		_, err := mgr.Token(context.Background(), 960)
		caller1Err <- err
	}()
	<-req1Started

	// Wait deterministically until flight1's exchangeTimeout has expired while still in activeFlights.
	mgr.mu.RLock()
	flight1 := mgr.activeFlights[960]
	mgr.mu.RUnlock()
	if flight1 == nil {
		t.Fatal("expected flight1 to be active")
	}
	<-flight1.ctx.Done()

	// Caller 2 arrives with a fresh context: must NOT coalesce onto expired flight1.
	tok2, err := mgr.Token(context.Background(), 960)
	if err != nil {
		t.Fatalf("caller 2 should have replaced expired flight, got error: %v", err)
	}
	if tok2 != "test-token-fresh-after-expired-0002" {
		t.Fatalf("unexpected caller 2 token: %q", tok2)
	}
	if got := reqCount.Load(); got != 2 {
		t.Fatalf("expected 2 transport requests (replacement flight), got %d", got)
	}

	releaseFn()
	if err := <-caller1Err; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("caller 1 expected context.DeadlineExceeded, got %v", err)
	}
}

func TestToken_SingleCallerCancellationAbortsUpstream(t *testing.T) {
	t.Parallel()

	_, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	clock := newTestClock(time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC))

	req1Started := make(chan struct{})
	upstreamCanceled := make(chan struct{})
	var reqCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		if n == 1 {
			close(req1Started)
			<-r.Context().Done()
			close(upstreamCanceled)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(accessTokenResponse{
			Token:     "test-token-recovery-0002",
			ExpiresAt: clock.Now().Add(time.Hour).Format(time.RFC3339),
		})
	}))
	defer srv.Close()

	mgr, err := NewFromPEM(
		88,
		pkcs1PEM,
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithClock(clock.Now),
		WithExchangeTimeout(10*time.Second),
	)
	if err != nil {
		t.Fatalf("NewFromPEM: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := mgr.Token(ctx, 501)
		errCh <- err
	}()

	<-req1Started
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for canceled caller to return")
	}

	select {
	case <-upstreamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected upstream HTTP request context to cancel when last waiter canceled")
	}

	// Next caller must succeed cleanly with a fresh flight.
	tok, err := mgr.Token(context.Background(), 501)
	if err != nil {
		t.Fatalf("follow-up Token after cancellation: %v", err)
	}
	if tok != "test-token-recovery-0002" {
		t.Fatalf("unexpected recovery token: %q", tok)
	}
}

func TestToken_MultiCallerPartialAndFullCancellation(t *testing.T) {
	t.Parallel()

	_, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	clock := newTestClock(time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC))

	t.Run("partial cancellation preserves sibling caller", func(t *testing.T) {
		t.Parallel()

		reqStarted := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		var upstreamCanceled atomic.Bool
		var exchanges atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			exchanges.Add(1)
			close(reqStarted)
			select {
			case <-release:
			case <-r.Context().Done():
				upstreamCanceled.Store(true)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(accessTokenResponse{
				Token:     "test-token-sibling-0001",
				ExpiresAt: clock.Now().Add(time.Hour).Format(time.RFC3339),
			})
		}))
		defer srv.Close()
		defer releaseFn()

		mgr, err := NewFromPEM(
			90,
			pkcs1PEM,
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithClock(clock.Now),
		)
		if err != nil {
			t.Fatalf("NewFromPEM: %v", err)
		}

		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()

		res1Ch := make(chan error, 1)
		go func() {
			_, err := mgr.Token(ctx1, 601)
			res1Ch <- err
		}()
		<-reqStarted

		type tokenResult struct {
			tok string
			err error
		}
		res2Ch := make(chan tokenResult, 1)
		go func() {
			tok, err := mgr.Token(context.Background(), 601)
			res2Ch <- tokenResult{tok: tok, err: err}
		}()

		waitForFlightWaiters(t, mgr, 601, 2)

		// Cancel caller 1 only.
		cancel1()
		select {
		case err := <-res1Ch:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("caller 1 expected context.Canceled, got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("caller 1 did not return promptly on cancellation")
		}

		if upstreamCanceled.Load() {
			t.Fatal("upstream request must not be canceled while sibling caller is still waiting")
		}

		releaseFn()

		select {
		case res2 := <-res2Ch:
			if res2.err != nil {
				t.Fatalf("caller 2 unexpected error: %v", res2.err)
			}
			if res2.tok != "test-token-sibling-0001" {
				t.Fatalf("caller 2 unexpected token: %q", res2.tok)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("caller 2 timed out")
		}

		if got := exchanges.Load(); got != 1 {
			t.Fatalf("expected 1 coalesced exchange, got %d", got)
		}
	})

	t.Run("all callers canceling aborts upstream", func(t *testing.T) {
		t.Parallel()

		reqStarted := make(chan struct{})
		upstreamCanceled := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(reqStarted)
			<-r.Context().Done()
			close(upstreamCanceled)
		}))
		defer srv.Close()

		mgr, err := NewFromPEM(
			91,
			pkcs1PEM,
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithClock(clock.Now),
		)
		if err != nil {
			t.Fatalf("NewFromPEM: %v", err)
		}

		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()

		res1Ch := make(chan error, 1)
		go func() {
			_, err := mgr.Token(ctx1, 602)
			res1Ch <- err
		}()
		<-reqStarted

		res2Ch := make(chan error, 1)
		go func() {
			_, err := mgr.Token(ctx2, 602)
			res2Ch <- err
		}()

		waitForFlightWaiters(t, mgr, 602, 2)

		cancel1()
		if err := <-res1Ch; !errors.Is(err, context.Canceled) {
			t.Fatalf("caller 1 expected context.Canceled, got %v", err)
		}

		cancel2()
		if err := <-res2Ch; !errors.Is(err, context.Canceled) {
			t.Fatalf("caller 2 expected context.Canceled, got %v", err)
		}

		select {
		case <-upstreamCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("expected upstream request to cancel once all waiters canceled")
		}
	})
}

func TestTokenManagerConcurrency(t *testing.T) {
	t.Parallel()

	_, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	clock := newTestClock(time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC))

	var (
		mu             sync.Mutex
		countsByInstID = make(map[int64]int)
		batchRelease   = make(chan struct{})
		totalExchanges atomic.Int32
	)
	releaseCurrentBatch := func() {
		mu.Lock()
		ch := batchRelease
		mu.Unlock()
		select {
		case <-ch:
		default:
			close(ch)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		releaseCh := batchRelease
		mu.Unlock()

		select {
		case <-releaseCh:
		case <-r.Context().Done():
			return
		}

		trimmed := strings.TrimPrefix(r.URL.Path, "/app/installations/")
		idStr := strings.TrimSuffix(trimmed, "/access_tokens")
		instID, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil {
			t.Errorf("parse installation id from %q: %v", r.URL.Path, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		totalExchanges.Add(1)
		mu.Lock()
		countsByInstID[instID]++
		gen := countsByInstID[instID]
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(accessTokenResponse{
			Token:     fmt.Sprintf("test-token-inst%d-gen%04d", instID, gen),
			ExpiresAt: clock.Now().Add(time.Hour).Format(time.RFC3339),
		})
	}))
	defer srv.Close()
	defer releaseCurrentBatch()

	mgr, err := NewFromPEM(
		303,
		pkcs1PEM,
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithClock(clock.Now),
	)
	if err != nil {
		t.Fatalf("NewFromPEM: %v", err)
	}

	installIDs := []int64{101, 102, 103}
	runConcurrentBatch := func(wantGen int) {
		t.Helper()

		mu.Lock()
		batchRelease = make(chan struct{})
		mu.Unlock()

		const goroutines = 20
		start := make(chan struct{})
		errCh := make(chan error, goroutines)

		var wg sync.WaitGroup
		wg.Add(goroutines)
		for i := 0; i < goroutines; i++ {
			instID := installIDs[i%len(installIDs)]
			go func(id int64) {
				defer wg.Done()
				<-start
				tok, err := mgr.Token(context.Background(), id)
				if err != nil {
					errCh <- fmt.Errorf("installation %d: %w", id, err)
					return
				}
				wantTok := fmt.Sprintf("test-token-inst%d-gen%04d", id, wantGen)
				if tok != wantTok {
					errCh <- fmt.Errorf("installation %d: got token %q, want %q", id, tok, wantTok)
				}
			}(instID)
		}

		close(start)
		// Wait deterministically until all 20 goroutines are registered across the 3 active flights.
		waitForTotalFlightWaiters(t, mgr, installIDs, goroutines)
		releaseCurrentBatch()

		wg.Wait()
		close(errCh)

		for err := range errCh {
			t.Fatalf("concurrent batch failed: %v", err)
		}
	}

	// Phase 1: Cold start — 20 goroutines across 3 installation IDs => exactly 3 exchanges.
	runConcurrentBatch(1)
	if got := totalExchanges.Load(); got != 3 {
		t.Fatalf("cold-start phase: expected 3 upstream exchanges, got %d", got)
	}

	// Phase 2: Advance clock across < 5m proactive refresh boundary (remaining TTL = 4m59s).
	clock.Advance(55*time.Minute + time.Second)
	runConcurrentBatch(2)
	if got := totalExchanges.Load(); got != 6 {
		t.Fatalf("proactive-refresh phase: expected 6 total upstream exchanges (3 new), got %d", got)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, id := range installIDs {
		if countsByInstID[id] != 2 {
			t.Fatalf("installation %d: expected 2 total exchanges, got %d", id, countsByInstID[id])
		}
	}
}

type stubTokenManager struct {
	tokenFn      func(ctx context.Context, installationID int64) (string, error)
	invalidateFn func(installationID int64)
}

func (s *stubTokenManager) Token(ctx context.Context, installationID int64) (string, error) {
	return s.tokenFn(ctx, installationID)
}

func (s *stubTokenManager) Invalidate(installationID int64) {
	if s.invalidateFn != nil {
		s.invalidateFn(installationID)
	}
}

func TestDoWithRetry(t *testing.T) {
	t.Parallel()

	t.Run("input validation", func(t *testing.T) {
		t.Parallel()

		noopTM := &stubTokenManager{
			tokenFn: func(context.Context, int64) (string, error) { return "test-token-stub-0001", nil },
		}
		noopFn := func(context.Context, string) error { return nil }
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		var typedNilMgr *Manager

		tests := []struct {
			name          string
			ctx           context.Context
			tm            TokenManager
			installID     int64
			fn            func(context.Context, string) error
			wantErrTarget error
			wantErrSubstr string
		}{
			{
				name:          "nil context",
				ctx:           nil,
				tm:            noopTM,
				installID:     1,
				fn:            noopFn,
				wantErrTarget: ErrInvalidInput,
				wantErrSubstr: "context is required",
			},
			{
				name:          "nil token manager",
				ctx:           context.Background(),
				tm:            nil,
				installID:     1,
				fn:            noopFn,
				wantErrTarget: ErrInvalidInput,
				wantErrSubstr: "token manager is required",
			},
			{
				name:          "typed nil Manager",
				ctx:           context.Background(),
				tm:            typedNilMgr,
				installID:     1,
				fn:            noopFn,
				wantErrTarget: ErrInvalidInput,
				wantErrSubstr: "nil token manager",
			},
			{
				name:          "invalid installation_id",
				ctx:           context.Background(),
				tm:            noopTM,
				installID:     0,
				fn:            noopFn,
				wantErrTarget: ErrInvalidInput,
				wantErrSubstr: "installation_id must be > 0",
			},
			{
				name:          "nil callback",
				ctx:           context.Background(),
				tm:            noopTM,
				installID:     1,
				fn:            nil,
				wantErrTarget: ErrInvalidInput,
				wantErrSubstr: "callback function is required",
			},
			{
				name:          "canceled context",
				ctx:           canceledCtx,
				tm:            noopTM,
				installID:     1,
				fn:            noopFn,
				wantErrTarget: context.Canceled,
				wantErrSubstr: "context canceled",
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				err := DoWithRetry(tc.ctx, tc.tm, tc.installID, tc.fn)
				if err == nil {
					t.Fatalf("expected error wrapping %v, got nil", tc.wantErrTarget)
				}
				if !errors.Is(err, tc.wantErrTarget) {
					t.Fatalf("expected errors.Is(%v, %v) = true", err, tc.wantErrTarget)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("expected error %q to contain %q", err.Error(), tc.wantErrSubstr)
				}
			})
		}
	})

	t.Run("401 revocation recovery with real Manager", func(t *testing.T) {
		t.Parallel()

		_, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
		clock := newTestClock(time.Date(2026, 12, 11, 17, 0, 0, 0, time.UTC))

		var exchanges atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := exchanges.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(accessTokenResponse{
				Token:     fmt.Sprintf("test-token-retry-%04d", n),
				ExpiresAt: clock.Now().Add(time.Hour).Format(time.RFC3339),
			})
		}))
		defer srv.Close()

		mgr, err := NewFromPEM(
			404,
			pkcs1PEM,
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithClock(clock.Now),
		)
		if err != nil {
			t.Fatalf("NewFromPEM: %v", err)
		}

		// Warm the cache with an unexpired token that GitHub has revoked early.
		revokedTok, err := mgr.Token(context.Background(), 700)
		if err != nil {
			t.Fatalf("warm cache: %v", err)
		}

		var seenTokens []string
		err = DoWithRetry(context.Background(), mgr, 700, func(_ context.Context, tok string) error {
			seenTokens = append(seenTokens, tok)
			if tok == revokedTok {
				return fmt.Errorf("github rest call: %w", ErrUnauthorized)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("DoWithRetry recovery failed: %v", err)
		}
		if len(seenTokens) != 2 {
			t.Fatalf("expected 2 fn invocations, got %d (%v)", len(seenTokens), seenTokens)
		}
		if seenTokens[0] != "test-token-retry-0001" || seenTokens[1] != "test-token-retry-0002" {
			t.Fatalf("unexpected token sequence: %v", seenTokens)
		}
		if got := exchanges.Load(); got != 2 {
			t.Fatalf("expected 2 total token exchanges, got %d", got)
		}
	})

	t.Run("bounded 1-retry stops after second 401", func(t *testing.T) {
		t.Parallel()

		var tokenCalls, invalidateCalls, fnCalls int
		tm := &stubTokenManager{
			tokenFn: func(context.Context, int64) (string, error) {
				tokenCalls++
				return fmt.Sprintf("test-token-loop-%04d", tokenCalls), nil
			},
			invalidateFn: func(int64) {
				invalidateCalls++
			},
		}

		err := DoWithRetry(context.Background(), tm, 701, func(context.Context, string) error {
			fnCalls++
			return fmt.Errorf("github api rejected token: %w", ErrUnauthorized)
		})
		if !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized, got %v", err)
		}
		if !strings.Contains(err.Error(), "github api rejected token") {
			t.Fatalf("unexpected error string: %q", err.Error())
		}
		if fnCalls != 2 {
			t.Fatalf("expected exactly 2 fn attempts (bounded 1-retry), got %d", fnCalls)
		}
		if tokenCalls != 2 {
			t.Fatalf("expected 2 Token calls, got %d", tokenCalls)
		}
		if invalidateCalls != 1 {
			t.Fatalf("expected 1 Invalidate call, got %d", invalidateCalls)
		}
	})

	t.Run("non-401 error is not retried", func(t *testing.T) {
		t.Parallel()

		sentinel := errors.New("upstream 500 internal error")
		var invalidateCalls, fnCalls int
		tm := &stubTokenManager{
			tokenFn: func(context.Context, int64) (string, error) {
				return "test-token-non401-0001", nil
			},
			invalidateFn: func(int64) {
				invalidateCalls++
			},
		}

		err := DoWithRetry(context.Background(), tm, 702, func(context.Context, string) error {
			fnCalls++
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected sentinel error, got %v", err)
		}
		if fnCalls != 1 {
			t.Fatalf("expected 1 fn attempt, got %d", fnCalls)
		}
		if invalidateCalls != 0 {
			t.Fatalf("expected 0 Invalidate calls, got %d", invalidateCalls)
		}
	})

	t.Run("token mint failure on initial, retry, and context cancellation", func(t *testing.T) {
		t.Parallel()

		// Attempt 1 token error.
		tmFail := &stubTokenManager{
			tokenFn: func(context.Context, int64) (string, error) {
				return "", newExchangeErr("unexpected HTTP status 500")
			},
		}
		err := DoWithRetry(context.Background(), tmFail, 703, func(context.Context, string) error {
			t.Fatal("fn should not be called when initial Token fails")
			return nil
		})
		if !errors.Is(err, ErrTokenExchange) || !strings.Contains(err.Error(), "unexpected HTTP status 500") {
			t.Fatalf("expected ErrTokenExchange (500), got %v", err)
		}

		// Retry token mint failure after Invalidate.
		var retryTokenCalls, retryInvalidates, retryFnCalls int
		tmRetryFail := &stubTokenManager{
			tokenFn: func(context.Context, int64) (string, error) {
				retryTokenCalls++
				if retryTokenCalls == 1 {
					return "test-token-first-0001", nil
				}
				return "", newExchangeErr("unexpected HTTP status 503")
			},
			invalidateFn: func(int64) {
				retryInvalidates++
			},
		}
		err = DoWithRetry(context.Background(), tmRetryFail, 705, func(context.Context, string) error {
			retryFnCalls++
			return ErrUnauthorized
		})
		if !errors.Is(err, ErrTokenExchange) || !strings.Contains(err.Error(), "unexpected HTTP status 503") {
			t.Fatalf("expected ErrTokenExchange (503) on retry token refresh, got %v", err)
		}
		if retryFnCalls != 1 || retryInvalidates != 1 || retryTokenCalls != 2 {
			t.Fatalf("unexpected call counts: fn=%d invalidate=%d token=%d", retryFnCalls, retryInvalidates, retryTokenCalls)
		}

		// Context canceled during attempt 1 when fn returns ErrUnauthorized.
		ctx, cancel := context.WithCancel(context.Background())
		var tokenCalls, invalidateCalls int
		tmCancel := &stubTokenManager{
			tokenFn: func(context.Context, int64) (string, error) {
				tokenCalls++
				return "test-token-cancel-0001", nil
			},
			invalidateFn: func(int64) {
				invalidateCalls++
			},
		}
		err = DoWithRetry(ctx, tmCancel, 704, func(context.Context, string) error {
			cancel()
			return ErrUnauthorized
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if invalidateCalls != 1 || tokenCalls != 1 {
			t.Fatalf("expected 1 invalidate and 1 token call, got invalidate=%d token=%d", invalidateCalls, tokenCalls)
		}
	})
}

func TestToken_UpstreamErrorsRedirectsAndMalformedResponses(t *testing.T) {
	t.Parallel()

	_, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	baseNow := time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC)

	t.Run("redirects blocked even with permissive caller http.Client", func(t *testing.T) {
		t.Parallel()

		var redirectTargetHit atomic.Bool
		targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirectTargetHit.Store(true)
			w.WriteHeader(http.StatusCreated)
		}))
		defer targetSrv.Close()

		redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", targetSrv.URL+"/steal-jwt")
			w.WriteHeader(http.StatusTemporaryRedirect)
			_, _ = w.Write([]byte("redirect-secret-marker-0001"))
		}))
		defer redirectSrv.Close()

		var customCheckCalled atomic.Bool
		callerClient := &http.Client{
			Transport: redirectSrv.Client().Transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				customCheckCalled.Store(true)
				return nil
			},
		}

		mgr, err := NewFromPEM(
			500,
			pkcs1PEM,
			WithBaseURL(redirectSrv.URL),
			WithHTTPClient(callerClient),
			WithClock(func() time.Time { return baseNow }),
		)
		if err != nil {
			t.Fatalf("NewFromPEM: %v", err)
		}

		_, err = mgr.Token(context.Background(), 801)
		if err == nil {
			t.Fatal("expected error on redirect response")
		}
		if !errors.Is(err, ErrTokenExchange) {
			t.Fatalf("expected ErrTokenExchange, got %v", err)
		}
		if !strings.Contains(err.Error(), "redirect blocked (HTTP 307)") {
			t.Fatalf("unexpected redirect error: %q", err.Error())
		}
		if strings.Contains(err.Error(), "redirect-secret-marker-0001") || strings.Contains(err.Error(), targetSrv.URL) {
			t.Fatalf("redirect error leaked body or target URL: %q", err.Error())
		}
		if redirectTargetHit.Load() {
			t.Fatal("redirect target was contacted; Authorization header could have leaked")
		}
		if customCheckCalled.Load() {
			t.Fatal("caller CheckRedirect should have been overridden on the copied client")
		}
		// Ensure caller's original client was not mutated.
		if err := callerClient.CheckRedirect(nil, nil); err != nil || !customCheckCalled.Load() {
			t.Fatal("WithHTTPClient mutated caller's original http.Client")
		}
	})

	tests := []struct {
		name          string
		statusCode    int
		body          []byte
		wantErrTarget error
		wantExtra     error
		wantErrSubstr string
		forbidSubstr  string
	}{
		{
			name:          "HTTP 401 unauthorized without leaking response body",
			statusCode:    http.StatusUnauthorized,
			body:          []byte(`{"message":"Bad credentials test-body-secret-0401"}`),
			wantErrTarget: ErrTokenExchange,
			wantExtra:     ErrUnauthorized,
			wantErrSubstr: "unexpected HTTP status 401",
			forbidSubstr:  "test-body-secret-0401",
		},
		{
			name:          "HTTP 500 server error without leaking response body",
			statusCode:    http.StatusInternalServerError,
			body:          []byte(`internal failure test-body-secret-0500`),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "unexpected HTTP status 500",
			forbidSubstr:  "test-body-secret-0500",
		},
		{
			name:          "HTTP 200 instead of 201 rejected",
			statusCode:    http.StatusOK,
			body:          []byte(`{"token":"test-token-wrong-status","expires_at":"2026-12-11T19:00:00Z"}`),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "unexpected HTTP status 200",
			forbidSubstr:  "test-token-wrong-status",
		},
		{
			name:          "response body exceeding 64 KiB rejected",
			statusCode:    http.StatusCreated,
			body:          []byte(`{"token":"` + strings.Repeat("a", maxResponseBodyBytes+16) + `","expires_at":"2026-12-11T19:00:00Z"}`),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "exceeds maximum size",
		},
		{
			name:          "malformed JSON rejected without leaking body",
			statusCode:    http.StatusCreated,
			body:          []byte(`{not-json test-body-secret-json`),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "invalid JSON response",
			forbidSubstr:  "test-body-secret-json",
		},
		{
			name:          "empty token rejected",
			statusCode:    http.StatusCreated,
			body:          []byte(`{"token":"","expires_at":"2026-12-11T19:00:00Z"}`),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "empty installation token",
		},
		{
			name:          "token with whitespace rejected",
			statusCode:    http.StatusCreated,
			body:          []byte(`{"token":"test-token with space","expires_at":"2026-12-11T19:00:00Z"}`),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "invalid or non-ASCII characters",
			forbidSubstr:  "test-token with space",
		},
		{
			name:          "token with newline control character rejected",
			statusCode:    http.StatusCreated,
			body:          []byte(`{"token":"test-token\nnewline","expires_at":"2026-12-11T19:00:00Z"}`),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "invalid or non-ASCII characters",
			forbidSubstr:  "test-token",
		},
		{
			name:          "token with NUL byte rejected",
			statusCode:    http.StatusCreated,
			body:          []byte(`{"token":"test-token\u0000nul","expires_at":"2026-12-11T19:00:00Z"}`),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "invalid or non-ASCII characters",
			forbidSubstr:  "test-token",
		},
		{
			name:          "token with Unicode Cf zero-width space rejected",
			statusCode:    http.StatusCreated,
			body:          []byte(`{"token":"test-token\u200bzwsp","expires_at":"2026-12-11T19:00:00Z"}`),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "invalid or non-ASCII characters",
			forbidSubstr:  "test-token",
		},
		{
			name:          "token with non-ASCII character rejected",
			statusCode:    http.StatusCreated,
			body:          []byte("{\"token\":\"test-token-caf\u00e9\",\"expires_at\":\"2026-12-11T19:00:00Z\"}"),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "invalid or non-ASCII characters",
			forbidSubstr:  "test-token",
		},
		{
			name:          "token with invalid UTF-8 (U+FFFD) rejected",
			statusCode:    http.StatusCreated,
			body:          []byte("{\"token\":\"test-token-\xffbad\",\"expires_at\":\"2026-12-11T19:00:00Z\"}"),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "invalid or non-ASCII characters",
			forbidSubstr:  "test-token",
		},
		{
			name:          "missing expires_at rejected",
			statusCode:    http.StatusCreated,
			body:          []byte(`{"token":"test-token-noexp-0001"}`),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "missing expires_at",
			forbidSubstr:  "test-token-noexp-0001",
		},
		{
			name:          "invalid expires_at timestamp rejected",
			statusCode:    http.StatusCreated,
			body:          []byte(`{"token":"test-token-badexp-0001","expires_at":"not-a-timestamp"}`),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "invalid expires_at",
			forbidSubstr:  "test-token-badexp-0001",
		},
		{
			name:          "zero expires_at timestamp rejected",
			statusCode:    http.StatusCreated,
			body:          []byte(`{"token":"test-token-zeroexp-0001","expires_at":"0001-01-01T00:00:00Z"}`),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "invalid expires_at",
			forbidSubstr:  "test-token-zeroexp-0001",
		},
		{
			name:          "expires_at equal to now rejected",
			statusCode:    http.StatusCreated,
			body:          []byte(`{"token":"test-token-nowexp-0001","expires_at":"2026-12-11T18:00:00Z"}`),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "not in the future",
			forbidSubstr:  "test-token-nowexp-0001",
		},
		{
			name:          "expires_at in the past rejected",
			statusCode:    http.StatusCreated,
			body:          []byte(`{"token":"test-token-pastexp-0001","expires_at":"2026-12-11T17:59:59Z"}`),
			wantErrTarget: ErrTokenExchange,
			wantErrSubstr: "not in the future",
			forbidSubstr:  "test-token-pastexp-0001",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()

			mgr, err := NewFromPEM(
				501,
				pkcs1PEM,
				WithBaseURL(srv.URL),
				WithHTTPClient(srv.Client()),
				WithClock(func() time.Time { return baseNow }),
			)
			if err != nil {
				t.Fatalf("NewFromPEM: %v", err)
			}

			_, err = mgr.Token(context.Background(), 802)
			if err == nil {
				t.Fatalf("expected error wrapping %v, got nil", tc.wantErrTarget)
			}
			if !errors.Is(err, tc.wantErrTarget) {
				t.Fatalf("expected errors.Is(%v, %v) = true", err, tc.wantErrTarget)
			}
			if tc.wantExtra != nil && !errors.Is(err, tc.wantExtra) {
				t.Fatalf("expected errors.Is(%v, %v) = true", err, tc.wantExtra)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("expected error %q to contain %q", err.Error(), tc.wantErrSubstr)
			}
			if tc.forbidSubstr != "" && strings.Contains(err.Error(), tc.forbidSubstr) {
				t.Fatalf("error leaked secret %q: %q", tc.forbidSubstr, err.Error())
			}
			var urlErr *url.Error
			if errors.As(err, &urlErr) {
				t.Fatalf("must never return raw *url.Error: %v", err)
			}
		})
	}

	t.Run("exchange timeout preserves DeadlineExceeded without raw url.Error", func(t *testing.T) {
		t.Parallel()

		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer srv.Close()
		defer releaseFn()

		mgr, err := NewFromPEM(
			502,
			pkcs1PEM,
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithExchangeTimeout(40*time.Millisecond),
		)
		if err != nil {
			t.Fatalf("NewFromPEM: %v", err)
		}

		_, err = mgr.Token(context.Background(), 803)
		if err == nil {
			t.Fatal("expected timeout error")
		}
		if !errors.Is(err, ErrTokenExchange) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected ErrTokenExchange + context.DeadlineExceeded, got %v", err)
		}
		if !strings.Contains(err.Error(), "request timed out") {
			t.Fatalf("unexpected timeout error message: %q", err.Error())
		}
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			t.Fatalf("must never return raw *url.Error: %v", err)
		}
	})

	t.Run("transport failure sanitized without raw url.Error", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		closedURL := srv.URL
		srv.Close()

		mgr, err := NewFromPEM(
			503,
			pkcs1PEM,
			WithBaseURL(closedURL),
			WithExchangeTimeout(2*time.Second),
		)
		if err != nil {
			t.Fatalf("NewFromPEM: %v", err)
		}

		_, err = mgr.Token(context.Background(), 804)
		if err == nil {
			t.Fatal("expected transport error")
		}
		if !errors.Is(err, ErrTokenExchange) {
			t.Fatalf("expected ErrTokenExchange, got %v", err)
		}
		if !strings.Contains(err.Error(), "transport request failed") {
			t.Fatalf("unexpected transport error: %q", err.Error())
		}
		if strings.Contains(err.Error(), closedURL) {
			t.Fatalf("transport error leaked raw URL %q: %q", closedURL, err.Error())
		}
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			t.Fatalf("must never return raw *url.Error: %v", err)
		}
	})
}

func TestSanitizeExchangeErr(t *testing.T) {
	t.Parallel()

	if err := sanitizeExchangeErr(nil); err != nil {
		t.Fatalf("expected nil for nil input, got %v", err)
	}

	tests := []struct {
		name         string
		rawErr       error
		wantTarget   error
		wantSubstr   string
		forbidSubstr string
	}{
		{
			name: "url.Error timeout sanitized without leaking URL",
			rawErr: &url.Error{
				Op:  "Post",
				URL: "https://secret-host.internal/test-url-marker-0001",
				Err: stubTimeoutNetErr{msg: "dial tcp i/o timeout"},
			},
			wantTarget:   ErrTokenExchange,
			wantSubstr:   "transport timed out",
			forbidSubstr: "test-url-marker-0001",
		},
		{
			name:         "net.Error timeout sanitized without leaking message",
			rawErr:       stubTimeoutNetErr{msg: "read tcp test-net-marker-0002: i/o timeout"},
			wantTarget:   ErrTokenExchange,
			wantSubstr:   "transport timed out",
			forbidSubstr: "test-net-marker-0002",
		},
		{
			name: "context.Canceled preserved via Unwrap",
			rawErr: &url.Error{
				Op:  "Post",
				URL: "https://secret-host.internal/test-cancel-marker-0003",
				Err: context.Canceled,
			},
			wantTarget:   context.Canceled,
			wantSubstr:   "request canceled",
			forbidSubstr: "test-cancel-marker-0003",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := sanitizeExchangeErr(tc.rawErr)
			if !errors.Is(got, ErrTokenExchange) || !errors.Is(got, tc.wantTarget) {
				t.Fatalf("unexpected wrapped targets for %v", got)
			}
			if !strings.Contains(got.Error(), tc.wantSubstr) {
				t.Fatalf("expected %q to contain %q", got.Error(), tc.wantSubstr)
			}
			if strings.Contains(got.Error(), tc.forbidSubstr) {
				t.Fatalf("sanitized error leaked %q: %q", tc.forbidSubstr, got.Error())
			}
			var urlErr *url.Error
			if errors.As(got, &urlErr) {
				t.Fatalf("must never expose raw *url.Error: %v", got)
			}
		})
	}
}

func TestManager_SecretNonLeakage(t *testing.T) {
	t.Parallel()

	key, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	const dummyToken = "test-token-alpha-0001"
	now := time.Date(2026, 12, 11, 19, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(accessTokenResponse{
			Token:     dummyToken,
			ExpiresAt: now.Add(time.Hour).Format(time.RFC3339),
		})
	}))
	defer srv.Close()

	var logCapture bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logCapture, &slog.HandlerOptions{Level: slog.LevelDebug}))

	mgr, err := NewFromPEM(
		606,
		pkcs1PEM,
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithClock(func() time.Time { return now }),
		WithLogger(logger),
	)
	if err != nil {
		t.Fatalf("NewFromPEM: %v", err)
	}

	tok, err := mgr.Token(context.Background(), 900)
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if tok != dummyToken {
		t.Fatalf("unexpected token: %q", tok)
	}

	privDSnippet := key.D.String()[:24]
	privPSnippet := key.Primes[0].String()[:24]

	var slogJSON bytes.Buffer
	slog.New(slog.NewJSONHandler(&slogJSON, nil)).Info("manager_snapshot", "manager", mgr)

	var slogText bytes.Buffer
	slog.New(slog.NewTextHandler(&slogText, nil)).Info("manager_snapshot", "manager", mgr)

	marshaledJSON, err := json.Marshal(mgr)
	if err != nil {
		t.Fatalf("json.Marshal(mgr): %v", err)
	}

	outputs := map[string]string{
		"String":       mgr.String(),
		"%v":           fmt.Sprintf("%v", mgr),
		"%+v":          fmt.Sprintf("%+v", mgr),
		"%#v":          fmt.Sprintf("%#v", mgr),
		"slog_json":    slogJSON.String(),
		"slog_text":    slogText.String(),
		"json_marshal": string(marshaledJSON),
		"runtime_logs": logCapture.String(),
	}

	forbidden := []string{
		dummyToken,
		privDSnippet,
		privPSnippet,
		"BEGIN RSA PRIVATE KEY",
		"BEGIN PRIVATE KEY",
	}

	for name, out := range outputs {
		for _, secret := range forbidden {
			if strings.Contains(out, secret) {
				t.Fatalf("%s output leaked secret %q: %s", name, secret, out)
			}
		}
		if name != "runtime_logs" && !strings.Contains(out, redactedMask) {
			t.Fatalf("%s output expected %q marker, got: %s", name, redactedMask, out)
		}
	}

	// Verify nil Manager redaction methods do not panic.
	var nilMgr *Manager
	if got := nilMgr.String(); got != "<nil>" {
		t.Fatalf("nil String() = %q, want <nil>", got)
	}
	if got := nilMgr.GoString(); got != "(*githubauth.Manager)(nil)" {
		t.Fatalf("nil GoString() = %q", got)
	}
	if got := nilMgr.LogValue().String(); got != "<nil>" {
		t.Fatalf("nil LogValue() = %q, want <nil>", got)
	}
	if text, err := nilMgr.MarshalText(); err != nil || string(text) != "<nil>" {
		t.Fatalf("nil MarshalText() = (%q, %v), want (<nil>, nil)", string(text), err)
	}
}
