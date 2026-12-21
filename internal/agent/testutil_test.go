package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/llm"
	"github.com/HaroldHF/Graft/internal/queue"
	"github.com/HaroldHF/Graft/internal/sandbox"
	"github.com/HaroldHF/Graft/internal/store"
)

func TestRunner_HeartbeatLostCancelsJobAndCleansUp(t *testing.T) {
	t.Parallel()

	st, hg, sbxMgr, sbx, gh, msg := makeFixture(t, store.TriggerIssueLabel)
	st.heartbeatErr = store.ErrJobNotActive

	blockedLLM := &blockingLLM{started: make(chan struct{})}

	runner, err := NewRunner(Config{
		HeartbeatInterval: 10 * time.Millisecond,
		JobMaxTimeout:     5 * time.Second,
	}, Dependencies{
		Store: st, Git: hg, Sandbox: sbxMgr, AST: &mockASTIndexer{}, LLM: blockedLLM, GitHub: gh,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	outcome, err := runner.ExecuteJob(t.Context(), msg)
	if !errors.Is(err, ErrJobInactive) {
		t.Fatalf("got err %v, want ErrJobInactive", err)
	}
	if outcome.FinalStatus != store.JobStatusTimeout || outcome.ErrorCode != ErrorCodeJobInactive {
		t.Fatalf("outcome = %+v, want TIMEOUT / JOB_INACTIVE", outcome)
	}
	if !sbx.closed {
		t.Fatal("sandbox was not closed when heartbeat lost ownership")
	}
	if hg.commitCalls != 0 || hg.pushCalls != 0 || len(gh.prReqs) != 0 {
		t.Fatal("reaped job must never commit, push, or open PR")
	}
}

func TestRunner_ShutdownLeavesPendingUnackedAndCleansSandbox(t *testing.T) {
	t.Parallel()

	st, hg, sbxMgr, sbx, gh, msg := makeFixture(t, store.TriggerIssueLabel)
	blockedLLM := &blockingLLM{started: make(chan struct{})}

	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	q := &mockQueueConsumer{
		batches: []mockConsumeBatch{
			{deliveries: []queue.Delivery{{StreamID: "9-0", Message: msg}}},
		},
	}

	runner, err := NewRunner(Config{
		HeartbeatInterval: time.Second,
		JobMaxTimeout:     30 * time.Second,
		ConsumeBlock:      5 * time.Millisecond,
	}, Dependencies{
		Store: st, Queue: q, Git: hg, Sandbox: sbxMgr, AST: &mockASTIndexer{}, LLM: blockedLLM, GitHub: gh,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- runner.Run(runCtx)
	}()

	select {
	case <-blockedLLM.started:
		cancelRun()
	case err := <-done:
		t.Fatalf("Runner.Run exited prematurely before LLM started: %v", err)
	}

	if err := <-done; err != nil {
		t.Fatalf("Runner.Run returned error on clean shutdown: %v", err)
	}
	if len(q.acked) != 0 {
		t.Fatalf("expected 0 acked entries on mid-job shutdown for reaper recovery, got %v", q.acked)
	}
	if !sbx.closed {
		t.Fatal("sandbox was not force-closed on worker shutdown")
	}
}

func TestRunner_ConfigAndMatchRetryExhaustion(t *testing.T) {
	t.Parallel()

	// Missing required deps rejected.
	if _, err := NewRunner(Config{}, Dependencies{}); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "missing required dependencies") {
		t.Fatalf("expected ErrInvalidConfig for empty deps, got %v", err)
	}

	// Match retry exhaustion (search_replace mismatches bounded by MaxMatchRetries).
	st, hg, sbxMgr, sbx, gh, msg := makeFixture(t, store.TriggerIssueLabel)
	llmMock := &scriptedLLM{
		turns: []scriptedTurn{
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"calc.go"}`)}}}},
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c2", Name: "search_replace", Arguments: json.RawMessage(`{"path":"calc.go","search":"nope1","replace":"x"}`)}}}},
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c3", Name: "search_replace", Arguments: json.RawMessage(`{"path":"calc.go","search":"nope2","replace":"x"}`)}}}},
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c4", Name: "search_replace", Arguments: json.RawMessage(`{"path":"calc.go","search":"nope3","replace":"x"}`)}}}},
		},
	}

	runner, err := NewRunner(Config{MaxMatchRetries: 2}, Dependencies{
		Store: st, Git: hg, Sandbox: sbxMgr, AST: &mockASTIndexer{}, LLM: llmMock, GitHub: gh,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	outcome, err := runner.ExecuteJob(t.Context(), msg)
	if !errors.Is(err, ErrRetriesExhausted) {
		t.Fatalf("got err %v, want ErrRetriesExhausted", err)
	}
	if outcome.FinalStatus != store.JobStatusFailed || outcome.ErrorCode != ErrorCodePatchFailed {
		t.Fatalf("outcome = %+v, want FAILED / PATCH_FAILED", outcome)
	}
	if !sbx.closed {
		t.Fatal("sandbox was not closed")
	}

	// Verify sandbox.Exec was never invoked when edits failed before patch application.
	if outcome.TestRuns != 0 {
		t.Fatalf("TestRuns = %d, want 0", outcome.TestRuns)
	}
	_ = sandbox.ExecResult{}
}

func TestRunner_RejectedDiscoveryCallsCountTowardBudget(t *testing.T) {
	t.Parallel()

	st, hg, sbxMgr, sbx, gh, msg := makeFixture(t, store.TriggerIssueLabel)
	llmMock := &scriptedLLM{
		turns: []scriptedTurn{
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"missing1.py"}`)}}}},
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c2", Name: "read_file", Arguments: json.RawMessage(`{"path":"missing2.py"}`)}}}},
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c3", Name: "read_file", Arguments: json.RawMessage(`{"path":"missing3.py"}`)}}}},
		},
	}

	runner, err := NewRunner(Config{MaxDiscoveryTurns: 3, MaxTotalTurns: 20}, Dependencies{
		Store: st, Git: hg, Sandbox: sbxMgr, AST: &mockASTIndexer{}, LLM: llmMock, GitHub: gh,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	outcome, err := runner.ExecuteJob(t.Context(), msg)
	if !errors.Is(err, ErrNoPatchProduced) {
		t.Fatalf("got err %v, want ErrNoPatchProduced", err)
	}
	if outcome.FinalStatus != store.JobStatusFailed || outcome.ErrorCode != ErrorCodeAnalyzingFailed {
		t.Fatalf("outcome = %+v, want FAILED / ANALYZING_FAILED", outcome)
	}
	if outcome.DiscoveryTurns != 3 {
		t.Fatalf("DiscoveryTurns = %d, want 3", outcome.DiscoveryTurns)
	}
	if !sbx.closed {
		t.Fatal("sandbox was not closed")
	}
}

type blockingLLM struct {
	started chan struct{}
}

func (b *blockingLLM) Chat(ctx context.Context, _ llm.ChatRequest) (llm.ChatResponse, error) {
	select {
	case <-b.started:
	default:
		close(b.started)
	}
	<-ctx.Done()
	return llm.ChatResponse{}, ctx.Err()
}
