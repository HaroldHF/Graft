package queue

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/store"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestIntegrationRedisStreamRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Redis Streams integration test in -short mode")
	}

	addr := strings.TrimSpace(os.Getenv("TEST_REDIS_ADDR"))
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR is not set; skipping Redis Streams integration test")
	}
	password := strings.TrimSpace(os.Getenv("TEST_REDIS_PASSWORD"))

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	streamName := "graft:jobs:test:" + uuid.NewString()
	groupName := "graft-workers-test-" + uuid.NewString()[:8]

	q, err := Open(
		ctx,
		config.RedisConfig{
			Addr:     addr,
			Password: config.Secret(password),
		},
		WithStream(streamName),
		WithConsumerGroup(groupName),
	)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() {
		cleanupClient := redis.NewClient(&redis.Options{
			Addr:     addr,
			Password: password,
		})
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_ = cleanupClient.Del(cleanCtx, streamName).Err()
		_ = cleanupClient.Close()
		_ = q.Close()
	})

	if err := q.EnsureGroup(ctx); err != nil {
		t.Fatalf("EnsureGroup() first call error = %v", err)
	}
	// Second EnsureGroup must be idempotent (BUSYGROUP ignored).
	if err := q.EnsureGroup(ctx); err != nil {
		t.Fatalf("EnsureGroup() second call error = %v", err)
	}

	issueNum := int64(13)
	wantIssue := JobMessage{
		JobID:          uuid.New(),
		InstallationID: 12345,
		RepoFullName:   "HaroldHF/Graft",
		TriggerType:    store.TriggerIssueLabel,
		IssueNumber:    &issueNum,
	}
	runID := int64(987654)
	wantWorkflow := JobMessage{
		JobID:          uuid.New(),
		InstallationID: 12345,
		RepoFullName:   "HaroldHF/Graft",
		TriggerType:    store.TriggerWorkflowRun,
		WorkflowRunID:  &runID,
		BaseSHA:        "0123456789abcdef0123456789abcdef01234567",
	}

	id1, err := q.Enqueue(ctx, wantIssue)
	if err != nil {
		t.Fatalf("Enqueue(issue) error = %v", err)
	}
	id2, err := q.Enqueue(ctx, wantWorkflow)
	if err != nil {
		t.Fatalf("Enqueue(workflow) error = %v", err)
	}
	if id1 == "" || id2 == "" || id1 == id2 {
		t.Fatalf("expected distinct non-empty stream IDs, got %q and %q", id1, id2)
	}

	deliveries, err := q.Consume(ctx, "worker-integration-1", 10, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("Consume() error = %v", err)
	}
	if len(deliveries) != 2 {
		t.Fatalf("Consume() returned %d deliveries, want 2", len(deliveries))
	}

	if deliveries[0].StreamID != id1 || deliveries[0].Message.JobID != wantIssue.JobID ||
		deliveries[0].Message.IssueNumber == nil || *deliveries[0].Message.IssueNumber != issueNum {
		t.Fatalf("first delivery mismatch: got %+v, want %+v", deliveries[0], wantIssue)
	}
	if deliveries[1].StreamID != id2 || deliveries[1].Message.JobID != wantWorkflow.JobID ||
		deliveries[1].Message.WorkflowRunID == nil || *deliveries[1].Message.WorkflowRunID != runID ||
		deliveries[1].Message.BaseSHA != wantWorkflow.BaseSHA {
		t.Fatalf("second delivery mismatch: got %+v, want %+v", deliveries[1], wantWorkflow)
	}

	if err := q.Ack(ctx, id1, id2); err != nil {
		t.Fatalf("Ack() error = %v", err)
	}

	// Non-blocking read after Ack must return 0 new deliveries.
	remaining, err := q.Consume(ctx, "worker-integration-1", 10, 0)
	if err != nil {
		t.Fatalf("Consume(after ack) error = %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("Consume(after ack) returned %d deliveries, want 0", len(remaining))
	}

	// Blocking read timeout (redis.Nil) must return empty slice with nil error.
	timedOut, err := q.Consume(ctx, "worker-integration-1", 10, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("Consume(blocking timeout) error = %v", err)
	}
	if len(timedOut) != 0 {
		t.Fatalf("Consume(blocking timeout) returned %d deliveries, want 0", len(timedOut))
	}

	// Caller ctx deadline shorter than block must abort promptly (C-4: ContextTimeoutEnabled).
	shortCtx, shortCancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer shortCancel()
	start := time.Now()
	_, err = q.Consume(shortCtx, "worker-integration-1", 10, 5*time.Second)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Consume(short ctx deadline) error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("Consume(short ctx deadline) took %v, expected prompt cancellation under 2s", elapsed)
	}
}

func TestIntegrationRedisEnqueueBeforeEnsureGroup(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Redis Streams integration test in -short mode")
	}

	addr := strings.TrimSpace(os.Getenv("TEST_REDIS_ADDR"))
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR is not set; skipping Redis Streams integration test")
	}
	password := strings.TrimSpace(os.Getenv("TEST_REDIS_PASSWORD"))

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	streamName := "graft:jobs:test:order:" + uuid.NewString()
	groupName := "graft-workers-order-" + uuid.NewString()[:8]

	q, err := Open(
		ctx,
		config.RedisConfig{
			Addr:     addr,
			Password: config.Secret(password),
		},
		WithStream(streamName),
		WithConsumerGroup(groupName),
	)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() {
		cleanupClient := redis.NewClient(&redis.Options{
			Addr:     addr,
			Password: password,
		})
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_ = cleanupClient.Del(cleanCtx, streamName).Err()
		_ = cleanupClient.Close()
		_ = q.Close()
	})

	issueNum := int64(42)
	want := JobMessage{
		JobID:          uuid.New(),
		InstallationID: 555,
		RepoFullName:   "HaroldHF/Graft",
		TriggerType:    store.TriggerIssueLabel,
		IssueNumber:    &issueNum,
	}

	// Enqueue BEFORE EnsureGroup to prove XGROUP CREATE ... 0 delivers pre-existing entries.
	streamID, err := q.Enqueue(ctx, want)
	if err != nil {
		t.Fatalf("Enqueue() before EnsureGroup error = %v", err)
	}
	if err := q.EnsureGroup(ctx); err != nil {
		t.Fatalf("EnsureGroup() after Enqueue error = %v", err)
	}

	deliveries, err := q.Consume(ctx, "worker-order-1", 10, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("Consume() error = %v", err)
	}
	if len(deliveries) != 1 || deliveries[0].StreamID != streamID || deliveries[0].Message.JobID != want.JobID {
		t.Fatalf("Consume() deliveries = %+v, want streamID=%q jobID=%s", deliveries, streamID, want.JobID)
	}
	if err := q.Ack(ctx, streamID); err != nil {
		t.Fatalf("Ack() error = %v", err)
	}

	// When auth is enabled, verify wrong password fails without leaking the credential.
	if password != "" {
		const wrongPass = "dummy-wrong-redis-pass-0000"
		_, authErr := Open(ctx, config.RedisConfig{
			Addr:     addr,
			Password: config.Secret(wrongPass),
		})
		if authErr == nil {
			t.Fatal("Open() with wrong password expected error, got nil")
		}
		if strings.Contains(authErr.Error(), wrongPass) {
			t.Fatalf("Open() with wrong password leaked credential: %q", authErr.Error())
		}
	}
}
