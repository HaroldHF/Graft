package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/store"
	"github.com/google/uuid"
)

type mockReaperStore struct {
	mu              sync.Mutex
	calls           int
	lastStaleBefore time.Time
	lastMaxBefore   time.Time
	lastNow         time.Time
	returnJobs      []store.Job
	returnErr       error
	onCall          func()
	reapFn          func(ctx context.Context, staleBefore, maxTimeoutBefore, now time.Time) ([]store.Job, error)
}

func (m *mockReaperStore) ReapStaleJobs(ctx context.Context, staleBefore, maxTimeoutBefore, now time.Time) ([]store.Job, error) {
	m.mu.Lock()
	m.calls++
	m.lastStaleBefore = staleBefore
	m.lastMaxBefore = maxTimeoutBefore
	m.lastNow = now
	jobs := append([]store.Job(nil), m.returnJobs...)
	err := m.returnErr
	cb := m.onCall
	fn := m.reapFn
	m.mu.Unlock()

	if fn != nil {
		return fn(ctx, staleBefore, maxTimeoutBefore, now)
	}
	if cb != nil {
		cb()
	}
	return jobs, err
}

func TestStaleJobReaper(t *testing.T) {
	t.Parallel()

	t.Run("RunOnce computes staleBefore and maxTimeoutBefore from clock and logs reaped jobs", func(t *testing.T) {
		t.Parallel()

		fixedNow := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
		reapedJob := store.Job{
			ID:           uuid.MustParse("22222222-3333-4444-5555-666666666666"),
			RepositoryID: uuid.MustParse("11111111-1111-1111-1111-111111111111"),
			Status:       store.JobStatusTimeout,
			ErrorCode:    "REAPED_TIMEOUT",
			ErrorMessage: "job reaped due to stale worker heartbeat",
		}
		st := &mockReaperStore{returnJobs: []store.Job{reapedJob}}

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

		reaper, err := NewStaleJobReaper(st, 2*time.Minute, 20*time.Minute, 30*time.Second, logger)
		if err != nil {
			t.Fatalf("NewStaleJobReaper() error = %v", err)
		}
		reaper.now = func() time.Time { return fixedNow }

		var notified []store.Job
		reaper.onReaped = func(_ context.Context, jobs []store.Job) {
			notified = append(notified, jobs...)
		}

		got, err := reaper.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if len(got) != 1 || got[0].ID != reapedJob.ID {
			t.Fatalf("RunOnce() returned %+v, want [%+v]", got, reapedJob)
		}
		if len(notified) != 1 || notified[0].ID != reapedJob.ID {
			t.Fatalf("onReaped got %+v, want [%+v]", notified, reapedJob)
		}

		wantStaleBefore := fixedNow.Add(-2 * time.Minute)
		wantMaxBefore := fixedNow.Add(-20 * time.Minute)
		if !st.lastStaleBefore.Equal(wantStaleBefore) {
			t.Fatalf("staleBefore = %v, want %v", st.lastStaleBefore, wantStaleBefore)
		}
		if !st.lastMaxBefore.Equal(wantMaxBefore) {
			t.Fatalf("maxTimeoutBefore = %v, want %v", st.lastMaxBefore, wantMaxBefore)
		}
		if !st.lastNow.Equal(fixedNow) {
			t.Fatalf("now = %v, want %v", st.lastNow, fixedNow)
		}
		if !strings.Contains(logBuf.String(), "REAPED_TIMEOUT") || !strings.Contains(logBuf.String(), reapedJob.ID.String()) {
			t.Fatalf("expected reaped job details in log, got %q", logBuf.String())
		}
	})

	t.Run("RunOnce still invokes onReaped when partial batch committed before error", func(t *testing.T) {
		t.Parallel()

		partialJob := store.Job{
			ID:        uuid.New(),
			Status:    store.JobStatusTimeout,
			ErrorCode: "REAPED_TIMEOUT",
		}
		st := &mockReaperStore{
			returnJobs: []store.Job{partialJob},
			returnErr:  errors.New("second batch deadlock"),
		}
		reaper, err := NewStaleJobReaper(st, 2*time.Minute, 20*time.Minute, 30*time.Second, nil)
		if err != nil {
			t.Fatalf("NewStaleJobReaper() error = %v", err)
		}

		var callbackCalled bool
		reaper.onReaped = func(_ context.Context, jobs []store.Job) {
			callbackCalled = len(jobs) == 1 && jobs[0].ID == partialJob.ID
		}

		got, err := reaper.RunOnce(context.Background())
		if err == nil || !strings.Contains(err.Error(), "second batch deadlock") {
			t.Fatalf("RunOnce() error = %v, want second batch deadlock", err)
		}
		if len(got) != 1 || !callbackCalled {
			t.Fatalf("expected partial job callback and return, got %d jobs, callback=%v", len(got), callbackCalled)
		}
	})

	t.Run("RunOnce gives onReaped a live bounded context when tickCtx expires with partial jobs", func(t *testing.T) {
		t.Parallel()

		type ctxKey string
		const traceKey ctxKey = "trace_id"

		partialJob := store.Job{
			ID:        uuid.New(),
			Status:    store.JobStatusTimeout,
			ErrorCode: "REAPED_TIMEOUT",
		}
		st := &mockReaperStore{
			reapFn: func(ctx context.Context, _, _, _ time.Time) ([]store.Job, error) {
				<-ctx.Done()
				return []store.Job{partialJob}, ctx.Err()
			},
		}
		reaper, err := NewStaleJobReaper(st, 2*time.Minute, 20*time.Minute, 30*time.Second, nil)
		if err != nil {
			t.Fatalf("NewStaleJobReaper() error = %v", err)
		}
		reaper.tickTimeout = 15 * time.Millisecond
		reaper.cleanupTimeout = 5 * time.Second

		var (
			cbCalled   bool
			cbErr      error
			cbDeadline time.Time
			cbHasDL    bool
			cbTraceVal any
		)
		reaper.onReaped = func(cbCtx context.Context, jobs []store.Job) {
			cbCalled = len(jobs) == 1 && jobs[0].ID == partialJob.ID
			cbErr = cbCtx.Err()
			cbDeadline, cbHasDL = cbCtx.Deadline()
			cbTraceVal = cbCtx.Value(traceKey)
		}

		parentCtx := context.WithValue(context.Background(), traceKey, "req-123")
		got, err := reaper.RunOnce(parentCtx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("RunOnce() error = %v, want context.DeadlineExceeded", err)
		}
		if len(got) != 1 || got[0].ID != partialJob.ID {
			t.Fatalf("RunOnce() returned %+v, want partial job %s", got, partialJob.ID)
		}
		if !cbCalled {
			t.Fatal("expected onReaped callback to be invoked for partial batch")
		}
		if cbErr != nil {
			t.Fatalf("onReaped received done context: err=%v", cbErr)
		}
		if !cbHasDL || time.Until(cbDeadline) <= 0 {
			t.Fatalf("onReaped expected future bounded deadline, has=%v deadline=%v", cbHasDL, cbDeadline)
		}
		if cbTraceVal != "req-123" {
			t.Fatalf("onReaped context value = %v, want req-123", cbTraceVal)
		}
	})

	t.Run("RunOnce gives onReaped a live bounded context when parent ctx cancels mid-pass", func(t *testing.T) {
		t.Parallel()

		partialJob := store.Job{
			ID:        uuid.New(),
			Status:    store.JobStatusTimeout,
			ErrorCode: "REAPED_TIMEOUT",
		}
		parentCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		st := &mockReaperStore{
			reapFn: func(ctx context.Context, _, _, _ time.Time) ([]store.Job, error) {
				cancel()
				<-ctx.Done()
				return []store.Job{partialJob}, ctx.Err()
			},
		}
		reaper, err := NewStaleJobReaper(st, 2*time.Minute, 20*time.Minute, 30*time.Second, nil)
		if err != nil {
			t.Fatalf("NewStaleJobReaper() error = %v", err)
		}

		var cbErr error
		var cbCalled bool
		reaper.onReaped = func(cbCtx context.Context, jobs []store.Job) {
			cbCalled = len(jobs) == 1 && jobs[0].ID == partialJob.ID
			cbErr = cbCtx.Err()
		}

		got, err := reaper.RunOnce(parentCtx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunOnce() error = %v, want context.Canceled", err)
		}
		if len(got) != 1 || !cbCalled {
			t.Fatalf("expected partial job callback and return, got %d jobs, called=%v", len(got), cbCalled)
		}
		if cbErr != nil {
			t.Fatalf("onReaped received canceled context: err=%v", cbErr)
		}
	})

	t.Run("RunOnce rejects nil context", func(t *testing.T) {
		t.Parallel()

		reaper, err := NewStaleJobReaper(&mockReaperStore{}, 2*time.Minute, 20*time.Minute, 30*time.Second, nil)
		if err != nil {
			t.Fatalf("NewStaleJobReaper() error = %v", err)
		}
		//nolint:staticcheck // intentionally testing nil context guard
		if _, err := reaper.RunOnce(nil); err == nil || !strings.Contains(err.Error(), "nil context") {
			t.Fatalf("RunOnce(nil) error = %v, want nil context", err)
		}
	})

	t.Run("Run returns immediately with 0 ticks for pre-canceled or nil context", func(t *testing.T) {
		t.Parallel()

		st := &mockReaperStore{}
		reaper, err := NewStaleJobReaper(st, 2*time.Minute, 20*time.Minute, time.Millisecond, nil)
		if err != nil {
			t.Fatalf("NewStaleJobReaper() error = %v", err)
		}

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		done := make(chan struct{})
		go func() {
			reaper.Run(canceledCtx)
			//nolint:staticcheck // intentionally testing nil context guard
			reaper.Run(nil)
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("reaper.Run() did not return immediately for pre-canceled/nil context")
		}

		st.mu.Lock()
		calls := st.calls
		st.mu.Unlock()
		if calls != 0 {
			t.Fatalf("reaper executed %d ticks for pre-canceled/nil context, want 0", calls)
		}
	})

	t.Run("Run ticks periodically and stops cleanly on context cancellation", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var callCount atomic.Int32
		st := &mockReaperStore{
			onCall: func() {
				if callCount.Add(1) >= 2 {
					cancel()
				}
			},
		}

		reaper, err := NewStaleJobReaper(st, 2*time.Minute, 20*time.Minute, 10*time.Millisecond, nil)
		if err != nil {
			t.Fatalf("NewStaleJobReaper() error = %v", err)
		}

		done := make(chan struct{})
		go func() {
			reaper.Run(ctx)
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("reaper.Run() did not stop after context cancellation")
		}
		if callCount.Load() < 2 {
			t.Fatalf("reaper ticked %d times, want >= 2", callCount.Load())
		}
	})

	t.Run("constructor rejects invalid configuration", func(t *testing.T) {
		t.Parallel()

		st := &mockReaperStore{}
		cases := []struct {
			name          string
			st            store.JobReaperStore
			stale, max    time.Duration
			wantErrSubstr string
		}{
			{name: "nil store", st: nil, stale: time.Minute, max: 2 * time.Minute, wantErrSubstr: "reaper store is required"},
			{name: "zero stale", st: st, stale: 0, max: 2 * time.Minute, wantErrSubstr: "stale heartbeat duration must be > 0"},
			{name: "zero max", st: st, stale: time.Minute, max: 0, wantErrSubstr: "max timeout duration must be > 0"},
			{name: "stale >= max", st: st, stale: 5 * time.Minute, max: 5 * time.Minute, wantErrSubstr: "must be < max timeout"},
		}
		for _, tc := range cases {
			_, err := NewStaleJobReaper(tc.st, tc.stale, tc.max, 0, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("%s: error = %v, want substring %q", tc.name, err, tc.wantErrSubstr)
			}
		}
	})
}
