package queue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/store"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

type fakeRedisErr string

func (e fakeRedisErr) Error() string { return string(e) }
func (fakeRedisErr) RedisError()     {}

type fakeRedisClient struct {
	pingErr       error
	xaddID        string
	xaddErr       error
	lastXAdd      *redis.XAddArgs
	groupErr      error
	lastGroupArgs struct {
		stream, group, start string
	}
	readStreams  []redis.XStream
	readErr      error
	lastReadArgs *redis.XReadGroupArgs
	ackCount     int64
	ackErr       error
	lastAckArgs  struct {
		stream, group string
		ids           []string
	}
	closeErr error
	closed   bool
}

func (f *fakeRedisClient) Ping(ctx context.Context) *redis.StatusCmd {
	if f.pingErr != nil {
		return redis.NewStatusResult("", f.pingErr)
	}
	return redis.NewStatusResult("PONG", nil)
}

func (f *fakeRedisClient) XAdd(ctx context.Context, a *redis.XAddArgs) *redis.StringCmd {
	cp := *a
	f.lastXAdd = &cp
	if f.xaddErr != nil {
		return redis.NewStringResult("", f.xaddErr)
	}
	id := f.xaddID
	if id == "" {
		id = "1700000000000-0"
	}
	return redis.NewStringResult(id, nil)
}

func (f *fakeRedisClient) XGroupCreateMkStream(ctx context.Context, stream, group, start string) *redis.StatusCmd {
	f.lastGroupArgs.stream = stream
	f.lastGroupArgs.group = group
	f.lastGroupArgs.start = start
	if f.groupErr != nil {
		return redis.NewStatusResult("", f.groupErr)
	}
	return redis.NewStatusResult("OK", nil)
}

func (f *fakeRedisClient) XReadGroup(ctx context.Context, a *redis.XReadGroupArgs) *redis.XStreamSliceCmd {
	cp := *a
	f.lastReadArgs = &cp
	if f.readErr != nil {
		return redis.NewXStreamSliceCmdResult(nil, f.readErr)
	}
	return redis.NewXStreamSliceCmdResult(f.readStreams, nil)
}

func (f *fakeRedisClient) XAck(ctx context.Context, stream, group string, ids ...string) *redis.IntCmd {
	f.lastAckArgs.stream = stream
	f.lastAckArgs.group = group
	f.lastAckArgs.ids = append([]string(nil), ids...)
	if f.ackErr != nil {
		return redis.NewIntResult(0, f.ackErr)
	}
	return redis.NewIntResult(f.ackCount, nil)
}

func (f *fakeRedisClient) Close() error {
	f.closed = true
	return f.closeErr
}

func TestJobMessageEncodeDecode(t *testing.T) {
	t.Parallel()

	jobID := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	validSHA := "0123456789abcdef0123456789abcdef01234567"

	tests := []struct {
		name          string
		msg           JobMessage
		wantErr       bool
		wantErrSubstr string
		wantKeys      []string
	}{
		{
			name: "valid issue_label message",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "HaroldHF/Graft",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(13)),
			},
			wantKeys: []string{"job_id", "installation_id", "repo_full_name", "trigger_type", "issue_number"},
		},
		{
			name: "valid workflow_run message with base_sha",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 99,
				RepoFullName:   "HaroldHF/Graft",
				TriggerType:    store.TriggerWorkflowRun,
				WorkflowRunID:  new(int64(777)),
				BaseSHA:        validSHA,
			},
			wantKeys: []string{"job_id", "installation_id", "repo_full_name", "trigger_type", "workflow_run_id", "base_sha"},
		},
		{
			name: "valid single-char owner and repo",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "a/b",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantKeys: []string{"job_id", "installation_id", "repo_full_name", "trigger_type", "issue_number"},
		},
		{
			name: "valid dots underscores hyphens and .github repo",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "org-1/.github",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(2)),
			},
			wantKeys: []string{"job_id", "installation_id", "repo_full_name", "trigger_type", "issue_number"},
		},
		{
			name: "valid max-length owner (39) and repo (100)",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   strings.Repeat("a", 39) + "/" + strings.Repeat("b", 100),
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(3)),
			},
			wantKeys: []string{"job_id", "installation_id", "repo_full_name", "trigger_type", "issue_number"},
		},
		{
			name: "rejects nil job_id",
			msg: JobMessage{
				InstallationID: 42,
				RepoFullName:   "HaroldHF/Graft",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "job_id is required",
		},
		{
			name: "rejects non-positive installation_id",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 0,
				RepoFullName:   "HaroldHF/Graft",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "installation_id must be > 0",
		},
		{
			name: "rejects malformed repo_full_name",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "not-a-repo",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "owner/repo format",
		},
		{
			name: "rejects path traversal repo_full_name (../..)",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "../..",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "owner/repo format",
		},
		{
			name: "rejects dotdot repo segment",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "owner/..",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "owner/repo format",
		},
		{
			name: "rejects dot repo segment",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "owner/.",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "owner/repo format",
		},
		{
			name: "rejects URL userinfo injection in repo_full_name",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "evil.com@owner/repo",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "owner/repo format",
		},
		{
			name: "rejects query and fragment in repo_full_name",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "owner/repo?a=b#c",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "owner/repo format",
		},
		{
			name: "rejects git flag injection in owner",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "--upload-pack=x/repo",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "owner/repo format",
		},
		{
			name: "rejects leading hyphen in repo name",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "owner/-repo",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "owner/repo format",
		},
		{
			name: "rejects extra slash in repo_full_name",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "owner/repo/extra",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "owner/repo format",
		},
		{
			name: "rejects owner exceeding 39 chars",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   strings.Repeat("a", 40) + "/repo",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "owner/repo format",
		},
		{
			name: "rejects repo exceeding 100 chars",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "owner/" + strings.Repeat("b", 101),
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "owner/repo format",
		},
		{
			name: "rejects control char in repo_full_name",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "HaroldHF/Graft\x1f",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "ASCII control characters",
		},
		{
			name: "rejects DEL control char in repo_full_name",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "HaroldHF/Graft\x7f",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "ASCII control characters",
		},
		{
			name: "rejects trailing newline in repo_full_name",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "HaroldHF/Graft\n",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "ASCII control characters",
		},
		{
			name: "rejects NUL byte in repo_full_name",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "HaroldHF/Graft\x00",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "must not contain NUL bytes",
		},
		{
			name: "rejects unknown trigger_type",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "HaroldHF/Graft",
				TriggerType:    store.TriggerType("push"),
				IssueNumber:    new(int64(1)),
			},
			wantErr:       true,
			wantErrSubstr: "invalid trigger_type",
		},
		{
			name: "rejects missing issue_number for issue_label",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "HaroldHF/Graft",
				TriggerType:    store.TriggerIssueLabel,
			},
			wantErr:       true,
			wantErrSubstr: "issue_number must be > 0",
		},
		{
			name: "rejects workflow_run_id set on issue_label",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "HaroldHF/Graft",
				TriggerType:    store.TriggerIssueLabel,
				IssueNumber:    new(int64(13)),
				WorkflowRunID:  new(int64(99)),
			},
			wantErr:       true,
			wantErrSubstr: "workflow_run_id must be nil",
		},
		{
			name: "rejects issue_number set on workflow_run",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "HaroldHF/Graft",
				TriggerType:    store.TriggerWorkflowRun,
				IssueNumber:    new(int64(13)),
				WorkflowRunID:  new(int64(99)),
			},
			wantErr:       true,
			wantErrSubstr: "issue_number must be nil",
		},
		{
			name: "rejects non-hex base_sha",
			msg: JobMessage{
				JobID:          jobID,
				InstallationID: 42,
				RepoFullName:   "HaroldHF/Graft",
				TriggerType:    store.TriggerWorkflowRun,
				WorkflowRunID:  new(int64(99)),
				BaseSHA:        "not-a-valid-sha!!",
			},
			wantErr:       true,
			wantErrSubstr: "base_sha must be a valid hex commit SHA",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			encoded, err := EncodeJobMessage(tc.msg)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("EncodeJobMessage() expected error, got nil")
				}
				if !errors.Is(err, ErrInvalidMessage) {
					t.Fatalf("EncodeJobMessage() error = %v, want ErrInvalidMessage", err)
				}
				if tc.wantErrSubstr != "" && !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("EncodeJobMessage() error = %q, want substring %q", err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("EncodeJobMessage() unexpected error: %v", err)
			}

			if len(encoded) != len(tc.wantKeys) {
				t.Fatalf("encoded field count = %d (%v), want %d (%v)", len(encoded), encoded, len(tc.wantKeys), tc.wantKeys)
			}
			for _, key := range tc.wantKeys {
				if _, ok := encoded[key]; !ok {
					t.Fatalf("encoded map missing key %q: %v", key, encoded)
				}
			}

			decoded, err := DecodeJobMessage(encoded)
			if err != nil {
				t.Fatalf("DecodeJobMessage() unexpected error: %v", err)
			}
			if decoded.JobID != tc.msg.JobID || decoded.InstallationID != tc.msg.InstallationID ||
				decoded.RepoFullName != tc.msg.RepoFullName || decoded.TriggerType != tc.msg.TriggerType ||
				decoded.BaseSHA != tc.msg.BaseSHA {
				t.Fatalf("DecodeJobMessage() mismatch: got %+v, want %+v", decoded, tc.msg)
			}
			if (decoded.IssueNumber == nil) != (tc.msg.IssueNumber == nil) ||
				(decoded.IssueNumber != nil && *decoded.IssueNumber != *tc.msg.IssueNumber) {
				t.Fatalf("IssueNumber mismatch: got %v, want %v", decoded.IssueNumber, tc.msg.IssueNumber)
			}
			if (decoded.WorkflowRunID == nil) != (tc.msg.WorkflowRunID == nil) ||
				(decoded.WorkflowRunID != nil && *decoded.WorkflowRunID != *tc.msg.WorkflowRunID) {
				t.Fatalf("WorkflowRunID mismatch: got %v, want %v", decoded.WorkflowRunID, tc.msg.WorkflowRunID)
			}
		})
	}
}

func TestDecodeJobMessageErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		values        map[string]any
		wantErrSubstr string
	}{
		{
			name:          "empty map",
			values:        map[string]any{},
			wantErrSubstr: "empty stream entry",
		},
		{
			name:          "missing job_id",
			values:        map[string]any{"installation_id": "1"},
			wantErrSubstr: "missing job_id",
		},
		{
			name:          "invalid uuid",
			values:        map[string]any{"job_id": "not-a-uuid"},
			wantErrSubstr: "invalid job_id",
		},
		{
			name: "invalid installation_id",
			values: map[string]any{
				"job_id":          uuid.New().String(),
				"installation_id": "abc",
			},
			wantErrSubstr: "invalid installation_id",
		},
		{
			name: "unexpected field type",
			values: map[string]any{
				"job_id":          uuid.New().String(),
				"installation_id": 12.5,
			},
			wantErrSubstr: "unexpected type",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := DecodeJobMessage(tc.values)
			if !errors.Is(err, ErrInvalidMessage) {
				t.Fatalf("DecodeJobMessage() error = %v, want ErrInvalidMessage", err)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("DecodeJobMessage() error = %q, want substring %q", err.Error(), tc.wantErrSubstr)
			}
		})
	}
}

func TestStreamQueueOperations(t *testing.T) {
	t.Parallel()

	jobID := uuid.MustParse("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
	sampleMsg := JobMessage{
		JobID:          jobID,
		InstallationID: 101,
		RepoFullName:   "HaroldHF/Graft",
		TriggerType:    store.TriggerIssueLabel,
		IssueNumber:    new(int64(13)),
	}

	t.Run("Enqueue sends XADD with exact zero-secret fields and optional MaxLen", func(t *testing.T) {
		t.Parallel()
		fake := &fakeRedisClient{xaddID: "1700000001-0"}
		q, err := newWithClient(fake, "localhost:6379", "", WithMaxLen(1000))
		if err != nil {
			t.Fatalf("newWithClient() error = %v", err)
		}

		id, err := q.Enqueue(context.Background(), sampleMsg)
		if err != nil {
			t.Fatalf("Enqueue() error = %v", err)
		}
		if id != "1700000001-0" {
			t.Fatalf("Enqueue() id = %q, want %q", id, "1700000001-0")
		}
		if fake.lastXAdd == nil || fake.lastXAdd.Stream != DefaultStream || fake.lastXAdd.ID != "*" {
			t.Fatalf("unexpected XAdd args: %+v", fake.lastXAdd)
		}
		if fake.lastXAdd.MaxLen != 1000 || !fake.lastXAdd.Approx {
			t.Fatalf("expected Approx MaxLen=1000, got MaxLen=%d Approx=%v", fake.lastXAdd.MaxLen, fake.lastXAdd.Approx)
		}
	})

	t.Run("EnsureGroup creates group from 0 with MKSTREAM and ignores only BUSYGROUP prefix", func(t *testing.T) {
		t.Parallel()
		fake := &fakeRedisClient{}
		q, err := newWithClient(fake, "localhost:6379", "")
		if err != nil {
			t.Fatalf("newWithClient() error = %v", err)
		}
		if err := q.EnsureGroup(context.Background()); err != nil {
			t.Fatalf("EnsureGroup() error = %v", err)
		}
		if fake.lastGroupArgs.stream != DefaultStream || fake.lastGroupArgs.group != DefaultConsumerGroup || fake.lastGroupArgs.start != "0" {
			t.Fatalf("unexpected group args: %+v", fake.lastGroupArgs)
		}

		fake.groupErr = fakeRedisErr("BUSYGROUP Consumer Group name already exists")
		if err := q.EnsureGroup(context.Background()); err != nil {
			t.Fatalf("EnsureGroup() should ignore BUSYGROUP redis.Error, got %v", err)
		}

		// Non-prefix Redis errors mentioning BUSYGROUP must NOT be swallowed (C-12).
		fake.groupErr = fakeRedisErr("NOPERM this user has no permissions to run 'xgroup' on BUSYGROUP")
		if err := q.EnsureGroup(context.Background()); err == nil {
			t.Fatal("EnsureGroup() swallowed non-prefix NOPERM error mentioning BUSYGROUP")
		} else if !strings.Contains(err.Error(), "NOPERM") {
			t.Fatalf("EnsureGroup() error = %q, want NOPERM", err.Error())
		}

		// Plain non-redis.Error errors mentioning BUSYGROUP must also NOT be swallowed.
		fake.groupErr = errors.New("BUSYGROUP wrapped transport error")
		if err := q.EnsureGroup(context.Background()); err == nil {
			t.Fatal("EnsureGroup() swallowed non-redis.Error mentioning BUSYGROUP")
		}
	})

	t.Run("Consume decodes deliveries, clamps sub-ms block, and maps redis.Nil to empty", func(t *testing.T) {
		t.Parallel()
		encoded, err := EncodeJobMessage(sampleMsg)
		if err != nil {
			t.Fatalf("EncodeJobMessage() error = %v", err)
		}
		fake := &fakeRedisClient{
			readStreams: []redis.XStream{
				{
					Stream: DefaultStream,
					Messages: []redis.XMessage{
						{ID: "1700000001-0", Values: encoded},
					},
				},
			},
		}
		q, err := newWithClient(fake, "localhost:6379", "")
		if err != nil {
			t.Fatalf("newWithClient() error = %v", err)
		}

		// Non-blocking poll (block == 0 -> go-redis Block == -1).
		got, err := q.Consume(context.Background(), "worker-1", 5, 0)
		if err != nil {
			t.Fatalf("Consume() error = %v", err)
		}
		if fake.lastReadArgs.Block != -1 {
			t.Fatalf("non-blocking Consume passed Block=%v, want -1", fake.lastReadArgs.Block)
		}
		if len(got) != 1 || got[0].StreamID != "1700000001-0" || got[0].Message.JobID != jobID {
			t.Fatalf("unexpected deliveries: %+v", got)
		}

		// Sub-millisecond positive block must clamp to 1ms so Redis never receives BLOCK 0.
		if _, err := q.Consume(context.Background(), "worker-1", 1, 200*time.Microsecond); err != nil {
			t.Fatalf("Consume(sub-ms) error = %v", err)
		}
		if fake.lastReadArgs.Block != time.Millisecond {
			t.Fatalf("sub-ms Consume passed Block=%v, want 1ms", fake.lastReadArgs.Block)
		}

		// redis.Nil returns empty slice with nil error.
		fake.readErr = redis.Nil
		empty, err := q.Consume(context.Background(), "worker-1", 1, 50*time.Millisecond)
		if err != nil {
			t.Fatalf("Consume(redis.Nil) error = %v", err)
		}
		if len(empty) != 0 {
			t.Fatalf("Consume(redis.Nil) got %d deliveries, want 0", len(empty))
		}
	})

	t.Run("Consume returns valid deliveries alongside BatchDecodeError on poison pills and empty IDs", func(t *testing.T) {
		t.Parallel()
		jobID2 := uuid.MustParse("bbbbbbbb-cccc-dddd-eeee-ffffffffffff")
		msg2 := JobMessage{
			JobID:          jobID2,
			InstallationID: 202,
			RepoFullName:   "HaroldHF/Graft",
			TriggerType:    store.TriggerWorkflowRun,
			WorkflowRunID:  new(int64(555)),
		}
		enc1, err := EncodeJobMessage(sampleMsg)
		if err != nil {
			t.Fatalf("EncodeJobMessage(1) error = %v", err)
		}
		enc2, err := EncodeJobMessage(msg2)
		if err != nil {
			t.Fatalf("EncodeJobMessage(2) error = %v", err)
		}

		fake := &fakeRedisClient{
			readStreams: []redis.XStream{
				{
					Stream: DefaultStream,
					Messages: []redis.XMessage{
						{ID: "1700000001-0", Values: enc1},
						{ID: "1700000002-0", Values: map[string]any{"job_id": "not-a-uuid"}},
						{ID: "", Values: enc2},
						{ID: "1700000004-0", Values: enc2},
					},
				},
			},
		}
		q, err := newWithClient(fake, "localhost:6379", "")
		if err != nil {
			t.Fatalf("newWithClient() error = %v", err)
		}

		got, err := q.Consume(context.Background(), "worker-1", 10, 0)
		if err == nil {
			t.Fatal("Consume() expected BatchDecodeError, got nil")
		}
		if !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("Consume() error = %v, want errors.Is(_, ErrInvalidMessage)", err)
		}
		batchErr, ok := errors.AsType[*BatchDecodeError](err)
		if !ok {
			t.Fatalf("Consume() error type = %T, want *BatchDecodeError", err)
		}
		if len(batchErr.Entries) != 2 {
			t.Fatalf("BatchDecodeError entries = %d (%v), want 2", len(batchErr.Entries), batchErr.Entries)
		}
		if batchErr.Entries[0].StreamID != "1700000002-0" || !errors.Is(batchErr.Entries[0], ErrInvalidMessage) {
			t.Fatalf("unexpected first decode entry error: %+v", batchErr.Entries[0])
		}
		if batchErr.Entries[1].StreamID != "" || !strings.Contains(batchErr.Entries[1].Err.Error(), "empty or invalid stream entry ID") {
			t.Fatalf("unexpected second decode entry error: %+v", batchErr.Entries[1])
		}
		if !strings.Contains(batchErr.Error(), "failed to decode 2 stream entries") {
			t.Fatalf("BatchDecodeError.Error() = %q, want multi-entry summary", batchErr.Error())
		}
		singleErr := &BatchDecodeError{Entries: batchErr.Entries[:1]}
		if !strings.Contains(singleErr.Error(), "1700000002-0") {
			t.Fatalf("single-entry BatchDecodeError.Error() = %q, want stream ID", singleErr.Error())
		}

		// Valid deliveries before and after poison entries must still be returned.
		if len(got) != 2 {
			t.Fatalf("Consume() returned %d valid deliveries, want 2 (%+v)", len(got), got)
		}
		if got[0].StreamID != "1700000001-0" || got[0].Message.JobID != jobID {
			t.Fatalf("first valid delivery mismatch: %+v", got[0])
		}
		if got[1].StreamID != "1700000004-0" || got[1].Message.JobID != jobID2 {
			t.Fatalf("second valid delivery mismatch: %+v", got[1])
		}
	})

	t.Run("Consume validates inputs", func(t *testing.T) {
		t.Parallel()
		fake := &fakeRedisClient{}
		q, err := newWithClient(fake, "localhost:6379", "")
		if err != nil {
			t.Fatalf("newWithClient() error = %v", err)
		}

		cases := []struct {
			name          string
			nilCtx        bool
			consumer      string
			count         int64
			block         time.Duration
			wantErrSubstr string
		}{
			{name: "nil context", nilCtx: true, consumer: "w1", count: 1, block: 0, wantErrSubstr: "nil context"},
			{name: "empty consumer", consumer: "   ", count: 1, block: 0, wantErrSubstr: "consumer name is required"},
			{name: "NUL consumer", consumer: "w\x001", count: 1, block: 0, wantErrSubstr: "consumer name is required"},
			{name: "zero count", consumer: "w1", count: 0, block: 0, wantErrSubstr: "count must be > 0"},
			{name: "negative count", consumer: "w1", count: -5, block: 0, wantErrSubstr: "count must be > 0"},
			{name: "negative block", consumer: "w1", count: 1, block: -time.Millisecond, wantErrSubstr: "block duration must be >= 0"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := context.Background()
				if tc.nilCtx {
					ctx = nil
				}
				_, err := q.Consume(ctx, tc.consumer, tc.count, tc.block)
				if !errors.Is(err, ErrInvalidInput) {
					t.Fatalf("Consume() error = %v, want ErrInvalidInput", err)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("Consume() error = %q, want substring %q", err.Error(), tc.wantErrSubstr)
				}
			})
		}
	})

	t.Run("Ack forwards stream IDs, validates inputs, and treats XACK 0 as idempotent", func(t *testing.T) {
		t.Parallel()
		fake := &fakeRedisClient{ackCount: 2}
		q, err := newWithClient(fake, "localhost:6379", "")
		if err != nil {
			t.Fatalf("newWithClient() error = %v", err)
		}

		if err := q.Ack(context.Background(), "1700000001-0", "1700000002-0"); err != nil {
			t.Fatalf("Ack() error = %v", err)
		}
		if len(fake.lastAckArgs.ids) != 2 || fake.lastAckArgs.ids[0] != "1700000001-0" {
			t.Fatalf("unexpected Ack args: %+v", fake.lastAckArgs)
		}

		fake.ackCount = 0
		if err := q.Ack(context.Background(), "1700000001-0"); err != nil {
			t.Fatalf("Ack() returning 0 should be idempotent, got %v", err)
		}

		if err := q.Ack(context.Background()); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("Ack() with no IDs error = %v, want ErrInvalidInput", err)
		}
		if err := q.Ack(context.Background(), "  "); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("Ack() with blank ID error = %v, want ErrInvalidInput", err)
		}
		if err := q.Ack(context.Background(), "1700000001-0\x00"); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("Ack() with NUL ID error = %v, want ErrInvalidInput", err)
		}
	})
}

func TestStreamQueueOpenValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		nilCtx        bool
		cfg           config.RedisConfig
		opts          []Option
		wantErrSubstr string
	}{
		{
			name:          "nil context",
			nilCtx:        true,
			cfg:           config.RedisConfig{Addr: "localhost:6379"},
			wantErrSubstr: "nil context",
		},
		{
			name:          "empty addr",
			cfg:           config.RedisConfig{Addr: ""},
			wantErrSubstr: "redis addr is required",
		},
		{
			name:          "addr with scheme",
			cfg:           config.RedisConfig{Addr: "redis://localhost:6379"},
			wantErrSubstr: "without URL scheme",
		},
		{
			name:          "invalid host:port",
			cfg:           config.RedisConfig{Addr: "localhost"},
			wantErrSubstr: "valid host:port",
		},
		{
			name:          "embedded credentials in scheme-less addr",
			cfg:           config.RedisConfig{Addr: "default:dummy-inline-pass@redis.internal"},
			wantErrSubstr: "port must be an integer between 1 and 65535",
		},
		{
			name:          "embedded user in host",
			cfg:           config.RedisConfig{Addr: "user@redis.internal:6379"},
			wantErrSubstr: "valid host:port",
		},
		{
			name:          "port zero",
			cfg:           config.RedisConfig{Addr: "localhost:0"},
			wantErrSubstr: "port must be an integer between 1 and 65535",
		},
		{
			name:          "port above 65535",
			cfg:           config.RedisConfig{Addr: "localhost:99999"},
			wantErrSubstr: "port must be an integer between 1 and 65535",
		},
		{
			name:          "non-numeric port",
			cfg:           config.RedisConfig{Addr: "localhost:abc"},
			wantErrSubstr: "port must be an integer between 1 and 65535",
		},
		{
			name:          "signed port rejected",
			cfg:           config.RedisConfig{Addr: "localhost:+6379"},
			wantErrSubstr: "port must be an integer between 1 and 65535",
		},
		{
			name:          "whitespace port rejected",
			cfg:           config.RedisConfig{Addr: "localhost: 6379"},
			wantErrSubstr: "port must be an integer between 1 and 65535",
		},
		{
			name:          "control char in host rejected",
			cfg:           config.RedisConfig{Addr: "local\r\nhost:6379"},
			wantErrSubstr: "control characters",
		},
		{
			name:          "NUL byte in addr rejected",
			cfg:           config.RedisConfig{Addr: "localhost\x00:6379"},
			wantErrSubstr: "control characters",
		},
		{
			name:          "DEL char in host rejected",
			cfg:           config.RedisConfig{Addr: "local\x7fhost:6379"},
			wantErrSubstr: "control characters",
		},
		{
			name:          "empty stream option",
			cfg:           config.RedisConfig{Addr: "localhost:6379"},
			opts:          []Option{WithStream("")},
			wantErrSubstr: "stream name must be non-empty",
		},
		{
			name:          "empty consumer group option",
			cfg:           config.RedisConfig{Addr: "localhost:6379"},
			opts:          []Option{WithConsumerGroup("")},
			wantErrSubstr: "consumer group must be non-empty",
		},
		{
			name:          "negative maxLen option",
			cfg:           config.RedisConfig{Addr: "localhost:6379"},
			opts:          []Option{WithMaxLen(-1)},
			wantErrSubstr: "maxLen must be >= 0",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			if tc.nilCtx {
				ctx = nil
			}
			_, err := Open(ctx, tc.cfg, tc.opts...)
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("Open() error = %v, want ErrInvalidInput", err)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("Open() error = %q, want substring %q", err.Error(), tc.wantErrSubstr)
			}
			if strings.Contains(err.Error(), "dummy-inline-pass") {
				t.Fatalf("Open() error leaked embedded addr credential: %q", err.Error())
			}
		})
	}
}

func TestStreamQueueNewAndNilReceiverSafety(t *testing.T) {
	t.Parallel()

	if _, err := New(nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("New(nil) error = %v, want ErrInvalidInput", err)
	}

	const dummyPass = "dummy-redis-password-0000"
	client := redis.NewClient(&redis.Options{
		Addr:     "localhost:6379",
		Password: dummyPass,
	})
	t.Cleanup(func() { _ = client.Close() })

	q, err := New(client, WithStream("custom:stream"), WithConsumerGroup("custom-group"))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if q.Stream() != "custom:stream" || q.ConsumerGroup() != "custom-group" {
		t.Fatalf("unexpected stream/group: %q / %q", q.Stream(), q.ConsumerGroup())
	}
	if strings.Contains(q.String(), dummyPass) {
		t.Fatalf("New() queue String() leaked password: %q", q.String())
	}

	var nilQ *StreamQueue
	if nilQ.Stream() != "" || nilQ.ConsumerGroup() != "" {
		t.Fatalf("nil StreamQueue accessors returned non-empty values")
	}
	if nilQ.String() != "<nil>" || nilQ.GoString() != "<nil>" || nilQ.LogValue().String() != "<nil>" {
		t.Fatalf("unexpected nil formatting: %q / %q / %q", nilQ.String(), nilQ.GoString(), nilQ.LogValue().String())
	}
	if txt, err := nilQ.MarshalText(); err != nil || string(txt) != "<nil>" {
		t.Fatalf("nil MarshalText() = %q, %v; want <nil>, nil", string(txt), err)
	}
	if err := nilQ.Close(); err != nil {
		t.Fatalf("nil Close() error = %v, want nil", err)
	}
	ctx := context.Background()
	if err := nilQ.Ping(ctx); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("nil Ping() error = %v, want ErrInvalidInput", err)
	}
	if _, err := nilQ.Enqueue(ctx, JobMessage{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("nil Enqueue() error = %v, want ErrInvalidInput", err)
	}
	if err := nilQ.EnsureGroup(ctx); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("nil EnsureGroup() error = %v, want ErrInvalidInput", err)
	}
	if _, err := nilQ.Consume(ctx, "worker-1", 1, 0); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("nil Consume() error = %v, want ErrInvalidInput", err)
	}
	if err := nilQ.Ack(ctx, "1700000001-0"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("nil Ack() error = %v, want ErrInvalidInput", err)
	}
}

func TestStreamQueueCredentialNonLeakage(t *testing.T) {
	t.Parallel()

	// Low-entropy dummy password so gitleaks does not false-positive.
	const dummyPass = "dummy-redis-password-0000"

	fake := &fakeRedisClient{
		pingErr:  fmt.Errorf("ERR AUTH failed for password %s: %w", dummyPass, context.DeadlineExceeded),
		xaddErr:  fmt.Errorf("write error carrying %s", dummyPass),
		groupErr: fmt.Errorf("xgroup error carrying %s", dummyPass),
		readErr:  fmt.Errorf("read error carrying %s: %w", dummyPass, context.Canceled),
		ackErr:   fmt.Errorf("ack error carrying %s", dummyPass),
		closeErr: fmt.Errorf("close error carrying %s", dummyPass),
	}
	q, err := newWithClient(fake, "localhost:6379", dummyPass)
	if err != nil {
		t.Fatalf("newWithClient() error = %v", err)
	}

	// Check String(), %v, %+v, %#v, slog JSON/Text, json.Marshal.
	var textBuf, jsonBuf bytes.Buffer
	slog.New(slog.NewTextHandler(&textBuf, nil)).Info("queue", "q", q)
	slog.New(slog.NewJSONHandler(&jsonBuf, nil)).Info("queue", "q", q)

	marshaled, err := json.Marshal(q)
	if err != nil {
		t.Fatalf("json.Marshal(q) error = %v", err)
	}

	outputs := map[string]string{
		"String":       q.String(),
		"%v":           fmt.Sprintf("%v", q),
		"%+v":          fmt.Sprintf("%+v", q),
		"%#v":          fmt.Sprintf("%#v", q),
		"slog.Text":    textBuf.String(),
		"slog.JSON":    jsonBuf.String(),
		"json.Marshal": string(marshaled),
	}
	for label, out := range outputs {
		if strings.Contains(out, dummyPass) {
			t.Fatalf("%s leaked dummy password: %q", label, out)
		}
	}

	pingErr := q.Ping(context.Background())
	if pingErr == nil {
		t.Fatal("Ping() expected error, got nil")
	}
	if !errors.Is(pingErr, context.DeadlineExceeded) {
		t.Fatalf("Ping() error should preserve context.DeadlineExceeded, got %v", pingErr)
	}
	if strings.Contains(pingErr.Error(), dummyPass) {
		t.Fatalf("Ping() error leaked dummy password: %q", pingErr.Error())
	}

	_, enqErr := q.Enqueue(context.Background(), JobMessage{
		JobID:          uuid.New(),
		InstallationID: 1,
		RepoFullName:   "HaroldHF/Graft",
		TriggerType:    store.TriggerIssueLabel,
		IssueNumber:    new(int64(1)),
	})
	if enqErr == nil {
		t.Fatal("Enqueue() expected error, got nil")
	}
	if strings.Contains(enqErr.Error(), dummyPass) {
		t.Fatalf("Enqueue() error leaked dummy password: %q", enqErr.Error())
	}

	if err := q.EnsureGroup(context.Background()); err == nil || strings.Contains(err.Error(), dummyPass) {
		t.Fatalf("EnsureGroup() error = %v, want scrubbed non-nil error", err)
	}
	if _, err := q.Consume(context.Background(), "worker-1", 1, 0); err == nil || !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), dummyPass) {
		t.Fatalf("Consume() error = %v, want scrubbed context.Canceled", err)
	}
	if err := q.Ack(context.Background(), "1700000001-0"); err == nil || strings.Contains(err.Error(), dummyPass) {
		t.Fatalf("Ack() error = %v, want scrubbed non-nil error", err)
	}
	if err := q.Close(); err == nil || strings.Contains(err.Error(), dummyPass) {
		t.Fatalf("Close() error = %v, want scrubbed non-nil error", err)
	}

	// M-2: verify Go %q-quoted password containing quotes and backslashes is scrubbed.
	const dummyQuotedPass = `dummy-"quoted"\pass-0000`
	quotedInner := strconv.Quote(dummyQuotedPass)
	quotedInner = quotedInner[1 : len(quotedInner)-1]

	quotedFake := &fakeRedisClient{
		pingErr: fmt.Errorf("ERR AUTH failed for %q", dummyQuotedPass),
	}
	quotedQ, err := newWithClient(quotedFake, "localhost:6379", dummyQuotedPass)
	if err != nil {
		t.Fatalf("newWithClient(quoted) error = %v", err)
	}
	quotedErr := quotedQ.Ping(context.Background())
	if quotedErr == nil {
		t.Fatal("Ping(quoted) expected error, got nil")
	}
	if strings.Contains(quotedErr.Error(), dummyQuotedPass) || strings.Contains(quotedErr.Error(), quotedInner) {
		t.Fatalf("Ping(quoted) leaked Go-quoted password: %q", quotedErr.Error())
	}
	if !strings.Contains(quotedErr.Error(), redactedSecret) {
		t.Fatalf("Ping(quoted) error = %q, want %q", quotedErr.Error(), redactedSecret)
	}
}
