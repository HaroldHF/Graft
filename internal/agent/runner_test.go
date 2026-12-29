package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/ast"
	"github.com/HaroldHF/Graft/internal/hostgit"
	"github.com/HaroldHF/Graft/internal/llm"
	"github.com/HaroldHF/Graft/internal/queue"
	"github.com/HaroldHF/Graft/internal/sandbox"
	"github.com/HaroldHF/Graft/internal/store"
	"github.com/google/uuid"
)

type recordedTransition struct {
	From      store.JobStatus
	To        store.JobStatus
	EventType string
	PRURL     string
	ErrorCode string
	ErrorMsg  string
}

type mockStore struct {
	mu           sync.Mutex
	repo         store.Repository
	job          store.Job
	transitions  []recordedTransition
	heartbeats   int
	heartbeatErr error
	claimErr     error
}

func (m *mockStore) GetRepositoryByID(_ context.Context, id uuid.UUID) (store.Repository, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.repo.ID != id {
		return store.Repository{}, store.ErrNotFound
	}
	return m.repo, nil
}

func (m *mockStore) GetJob(_ context.Context, jobID uuid.UUID) (store.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.job.ID != jobID {
		return store.Job{}, store.ErrNotFound
	}
	return m.job, nil
}

func (m *mockStore) TransitionJobStatus(_ context.Context, params store.TransitionJobParams) (store.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.claimErr != nil && params.ToStatus == store.JobStatusProvisioning {
		return store.Job{}, m.claimErr
	}
	if m.job.ID != params.JobID {
		return store.Job{}, store.ErrNotFound
	}
	if params.ExpectedFromStatus != nil && m.job.Status != *params.ExpectedFromStatus {
		return store.Job{}, fmt.Errorf("%w: expected %s got %s", store.ErrConflict, *params.ExpectedFromStatus, m.job.Status)
	}
	if err := store.ValidateTransition(m.job.Status, params.ToStatus); err != nil {
		return store.Job{}, err
	}

	from := m.job.Status
	if from == store.JobStatusTesting && params.ToStatus == store.JobStatusPatching {
		m.job.Attempt++
	}
	m.job.Status = params.ToStatus
	if params.PRURL != "" {
		m.job.PRURL = params.PRURL
	}
	if params.ErrorCode != "" {
		m.job.ErrorCode = params.ErrorCode
	}
	if params.ErrorMessage != "" {
		m.job.ErrorMessage = params.ErrorMessage
	}
	m.transitions = append(m.transitions, recordedTransition{
		From:      from,
		To:        params.ToStatus,
		EventType: params.EventType,
		PRURL:     params.PRURL,
		ErrorCode: params.ErrorCode,
		ErrorMsg:  params.ErrorMessage,
	})
	return m.job, nil
}

func (m *mockStore) TouchJobHeartbeat(_ context.Context, _ uuid.UUID, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.heartbeats++
	return m.heartbeatErr
}

type fakeGitWorkspace struct {
	mu      sync.Mutex
	dir     string
	closed  bool
	closeFn func() error
}

func (w *fakeGitWorkspace) WorkTreePath() string { return w.dir }
func (w *fakeGitWorkspace) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.closeFn != nil {
		return w.closeFn()
	}
	return nil
}
func (w *fakeGitWorkspace) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

type mockHostGit struct {
	mu          sync.Mutex
	workTreeDir string
	cloneReqs   []hostgit.CloneRequest
	checkCalls  int
	commitCalls int
	pushCalls   int
	lastCommit  hostgit.CommitRequest
	lastPush    hostgit.PushRequest
	cloneErr    error
	checkErr    error
	commitErr   error
	pushErr     error
	createdWS   *fakeGitWorkspace
}

func (m *mockHostGit) Clone(_ context.Context, req hostgit.CloneRequest) (GitWorkspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cloneReqs = append(m.cloneReqs, req)
	if m.cloneErr != nil {
		return nil, m.cloneErr
	}
	ws := &fakeGitWorkspace{dir: m.workTreeDir}
	m.createdWS = ws
	return ws, nil
}

func (m *mockHostGit) CheckPatch(_ context.Context, _ GitWorkspace, _ []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.checkCalls++
	return m.checkErr
}

func (m *mockHostGit) ApplyAndCommit(_ context.Context, _ GitWorkspace, req hostgit.CommitRequest) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commitCalls++
	m.lastCommit = req
	if m.commitErr != nil {
		return "", m.commitErr
	}
	return "abcdef1234567890abcdef1234567890abcdef12", nil
}

func (m *mockHostGit) Push(_ context.Context, _ GitWorkspace, req hostgit.PushRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pushCalls++
	m.lastPush = req
	return m.pushErr
}

type mockSandboxManager struct {
	mu         sync.Mutex
	sbx        *stubSandbox
	createErr  error
	createReqs []sandbox.CreateRequest
}

func (m *mockSandboxManager) Create(_ context.Context, req sandbox.CreateRequest) (sandbox.Sandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createReqs = append(m.createReqs, req)
	if m.createErr != nil {
		return nil, m.createErr
	}
	return m.sbx, nil
}

func (m *mockSandboxManager) ForceRemove(_ context.Context, _ string) error { return nil }
func (m *mockSandboxManager) Close() error                                  { return nil }

type mockASTIndexer struct {
	index    *ast.RepoIndex
	indexErr error
}

func (m *mockASTIndexer) IndexRepo(_ context.Context, _ string) (*ast.RepoIndex, error) {
	if m.indexErr != nil {
		return nil, m.indexErr
	}
	if m.index != nil {
		return m.index, nil
	}
	return &ast.RepoIndex{
		Files: []ast.FileSymbols{
			{
				RelPath:  "calc.go",
				Language: ast.LangGo,
				Package:  "calc",
				Symbols: []ast.Symbol{
					{Kind: ast.KindFunction, Name: "Add", Signature: "func Add(a, b int) int", Exported: true, StartLine: 3, EndLine: 3},
				},
			},
		},
	}, nil
}

func (m *mockASTIndexer) IndexFile(_ context.Context, _, relPath string) (ast.FileSymbols, error) {
	return ast.FileSymbols{
		RelPath:  relPath,
		Language: ast.LangGo,
		Package:  "calc",
		Symbols: []ast.Symbol{
			{Kind: ast.KindFunction, Name: "Add", Signature: "func Add(a, b int) int", Exported: true, StartLine: 3, EndLine: 3},
		},
	}, nil
}

type scriptedTurn struct {
	resp llm.ChatResponse
	err  error
}

type scriptedLLM struct {
	mu           sync.Mutex
	turns        []scriptedTurn
	requests     []llm.ChatRequest
	preflightRes llm.PreflightResult
	preflightErr error
}

func (s *scriptedLLM) Preflight(_ context.Context) (llm.PreflightResult, error) {
	return s.preflightRes, s.preflightErr
}

func (s *scriptedLLM) Chat(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	if err := ctx.Err(); err != nil {
		return llm.ChatResponse{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := req
	copied.Messages = append([]llm.Message(nil), req.Messages...)
	s.requests = append(s.requests, copied)
	if len(s.turns) == 0 {
		return llm.ChatResponse{}, errors.New("unexpected extra LLM turn")
	}
	t := s.turns[0]
	s.turns = s.turns[1:]
	return t.resp, t.err
}

type mockGitHub struct {
	mu          sync.Mutex
	issue       IssueContext
	workflowRun WorkflowRunContext
	pr          PullRequest
	getIssueErr error
	getRunErr   error
	createPRErr error
	prReqs      []CreatePRRequest
	comments    []string
}

func (m *mockGitHub) GetIssue(_ context.Context, _ string, _, issueNumber int64) (IssueContext, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getIssueErr != nil {
		return IssueContext{}, m.getIssueErr
	}
	if m.issue.Number == 0 {
		m.issue.Number = issueNumber
	}
	return m.issue, nil
}

func (m *mockGitHub) GetWorkflowRun(_ context.Context, _ string, _, runID int64) (WorkflowRunContext, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getRunErr != nil {
		return WorkflowRunContext{}, m.getRunErr
	}
	if m.workflowRun.ID == 0 {
		m.workflowRun.ID = runID
	}
	return m.workflowRun, nil
}

func (m *mockGitHub) CreatePullRequest(_ context.Context, _ string, _ int64, req CreatePRRequest) (PullRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prReqs = append(m.prReqs, req)
	if m.createPRErr != nil {
		return PullRequest{}, m.createPRErr
	}
	if m.pr.URL == "" {
		m.pr = PullRequest{Number: 12, URL: "https://github.com/acme/demo/pull/12"}
	}
	return m.pr, nil
}

func (m *mockGitHub) CreateIssueComment(_ context.Context, _ string, _, _ int64, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.comments = append(m.comments, body)
	return nil
}

type mockQueueConsumer struct {
	mu             sync.Mutex
	ensureGroupErr error
	batches        []mockConsumeBatch
	acked          []string
	onEmptyCancel  context.CancelFunc
}

type mockConsumeBatch struct {
	deliveries []queue.Delivery
	err        error
}

func (m *mockQueueConsumer) EnsureGroup(_ context.Context) error {
	return m.ensureGroupErr
}

func (m *mockQueueConsumer) Consume(_ context.Context, _ string, _ int64, _ time.Duration) ([]queue.Delivery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.batches) == 0 {
		if m.onEmptyCancel != nil {
			m.onEmptyCancel()
		}
		return nil, nil
	}
	b := m.batches[0]
	m.batches = m.batches[1:]
	return b.deliveries, b.err
}

func (m *mockQueueConsumer) Ack(_ context.Context, streamIDs ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.acked = append(m.acked, streamIDs...)
	return nil
}

// initTestWorkTree creates a clean temporary workspace directory containing calc.go
// with zero .git entries, matching the hostgit.Workspace.WorkTreePath() invariant.
func initTestWorkTree(t *testing.T) string {
	t.Helper()
	repoDir := t.TempDir()
	writeFile := func(rel, content string) {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	writeFile("calc.go", "package calc\n\nfunc Add(a, b int) int { return a - b }\n")
	writeFile("go.mod", "module example.com/calc\n\ngo 1.27\n")
	return repoDir
}

func validCalcDiff() []byte {
	return []byte("diff --git a/calc.go b/calc.go\n" +
		"index 1111111..2222222 100644\n" +
		"--- a/calc.go\n" +
		"+++ b/calc.go\n" +
		"@@ -1,3 +1,3 @@\n" +
		" package calc\n" +
		" \n" +
		"-func Add(a, b int) int { return a - b }\n" +
		"+func Add(a, b int) int { return a + b }\n")
}

func makeFixture(t *testing.T, triggerType store.TriggerType) (
	*mockStore, *mockHostGit, *mockSandboxManager, *stubSandbox, *mockGitHub, queue.JobMessage,
) {
	t.Helper()
	repoDir := initTestWorkTree(t)
	repoID := uuid.New()
	jobID := uuid.New()

	repo := store.Repository{
		ID:             repoID,
		GitHubRepoID:   1001,
		FullName:       "acme/demo",
		InstallationID: 77,
		DefaultBranch:  "main",
		SandboxImage:   "graft-sandbox:test",
		TestCmd:        "go test ./...",
		Enabled:        true,
	}

	job := store.Job{
		ID:           jobID,
		RepositoryID: repoID,
		DeliveryID:   "del-" + jobID.String(),
		TriggerType:  triggerType,
		Status:       store.JobStatusQueued,
		Attempt:      1,
	}
	msg := queue.JobMessage{
		JobID:          jobID,
		InstallationID: repo.InstallationID,
		RepoFullName:   repo.FullName,
		TriggerType:    triggerType,
	}
	if triggerType == store.TriggerIssueLabel {
		job.IssueNumber = new(int64(42))
		msg.IssueNumber = new(int64(42))
	} else {
		job.WorkflowRunID = new(int64(99))
		msg.WorkflowRunID = new(int64(99))
	}

	st := &mockStore{repo: repo, job: job}
	hg := &mockHostGit{workTreeDir: repoDir}
	sbx := &stubSandbox{id: "sbx-" + jobID.String()[:8], diffBytes: validCalcDiff()}
	sbxMgr := &mockSandboxManager{sbx: sbx}
	gh := &mockGitHub{
		issue: IssueContext{
			Number: 42,
			Title:  "Fix Add bug",
			Body:   "Add subtracts instead of adding in calc.go",
			Labels: []string{"graft-fix"},
		},
		workflowRun: WorkflowRunContext{
			ID:         99,
			Name:       "CI",
			Path:       ".github/workflows/ci.yml",
			HeadBranch: "fix/branch",
			HeadSHA:    "deadbeef1234",
			Conclusion: "failure",
			URL:        "https://github.com/acme/demo/actions/runs/99",
			FailedJobs: []WorkflowJobFailure{
				{
					Name:       "unit-tests",
					Conclusion: "failure",
					FailedSteps: []WorkflowStepFailure{
						{Name: "go test", Conclusion: "failure", Number: 3},
					},
				},
			},
		},
	}
	return st, hg, sbxMgr, sbx, gh, msg
}

func TestRunner_HappyPathIssueToPROpened(t *testing.T) {
	t.Parallel()

	st, hg, sbxMgr, sbx, gh, msg := makeFixture(t, store.TriggerIssueLabel)
	llmMock := &scriptedLLM{
		turns: []scriptedTurn{
			{
				resp: llm.ChatResponse{
					ToolCalls: []llm.ToolCall{{
						ID:        "c1",
						Name:      "read_file",
						Arguments: json.RawMessage(`{"path":"calc.go"}`),
					}},
				},
			},
			{
				resp: llm.ChatResponse{
					ToolCalls: []llm.ToolCall{{
						ID:        "c2",
						Name:      "search_replace",
						Arguments: json.RawMessage(`{"path":"calc.go","search":"return a - b","replace":"return a + b"}`),
					}},
				},
			},
		},
	}

	runner, err := NewRunner(Config{
		HeartbeatInterval: 20 * time.Millisecond,
		JobMaxTimeout:     30 * time.Second,
		MaxRetries:        3,
	}, Dependencies{
		Store:   st,
		Git:     hg,
		Sandbox: sbxMgr,
		AST:     &mockASTIndexer{},
		LLM:     llmMock,
		GitHub:  gh,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	outcome, err := runner.ExecuteJob(t.Context(), msg)
	if err != nil {
		t.Fatalf("ExecuteJob failed: %v", err)
	}
	if outcome.FinalStatus != store.JobStatusPROpened {
		t.Fatalf("FinalStatus = %s, want PR_OPENED", outcome.FinalStatus)
	}
	if outcome.PRURL != "https://github.com/acme/demo/pull/12" {
		t.Fatalf("PRURL = %q, want PR #12 URL", outcome.PRURL)
	}

	// Verify exact Phase 0 state machine transition sequence.
	gotStates := make([]store.JobStatus, 0, len(st.transitions))
	for _, tr := range st.transitions {
		gotStates = append(gotStates, tr.To)
	}
	wantStates := []store.JobStatus{
		store.JobStatusProvisioning,
		store.JobStatusAnalyzing,
		store.JobStatusPatching,
		store.JobStatusTesting,
		store.JobStatusPROpened,
	}
	if !slices.Equal(gotStates, wantStates) {
		t.Fatalf("transitions = %v, want %v", gotStates, wantStates)
	}

	// Verify sandbox synced edited file, host applied+pushed, PR opened, and cleanup ran.
	if got := string(sbx.files["calc.go"]); !strings.Contains(got, "return a + b") {
		t.Fatalf("sandbox calc.go was not synced: %q", got)
	}
	if hg.checkCalls != 1 || hg.commitCalls != 1 || hg.pushCalls != 1 {
		t.Fatalf("hostgit calls check=%d commit=%d push=%d, want 1/1/1", hg.checkCalls, hg.commitCalls, hg.pushCalls)
	}
	if len(gh.prReqs) != 1 || gh.prReqs[0].Base != "main" || !strings.Contains(gh.prReqs[0].Body, "Closes #42") {
		t.Fatalf("unexpected PR requests: %+v", gh.prReqs)
	}
	if !sbx.closed {
		t.Fatal("sandbox was not closed")
	}
	if !hg.createdWS.isClosed() {
		t.Fatal("host workspace was not closed")
	}
}

func TestRunner_WorkflowRunCapturesBaselineAndOpensPR(t *testing.T) {
	t.Parallel()

	st, hg, sbxMgr, sbx, gh, msg := makeFixture(t, store.TriggerWorkflowRun)
	execCount := 0
	sbx.execFn = func(_ context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
		execCount++
		if execCount == 1 {
			// Baseline failure captured during ANALYZING inside offline sandbox.
			return sandbox.ExecResult{
				ExitCode: 1,
				Stdout:   []byte("FAIL TestAdd: got -1 want 5 (token ghp_aaaaaaaaaaaaaaaa)"),
			}, nil
		}
		return sandbox.ExecResult{ExitCode: 0, Stdout: []byte("PASS")}, nil
	}

	llmMock := &scriptedLLM{
		turns: []scriptedTurn{
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"calc.go"}`)}}}},
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c2", Name: "search_replace", Arguments: json.RawMessage(`{"path":"calc.go","search":"return a - b","replace":"return a + b"}`)}}}},
		},
	}

	runner, err := NewRunner(Config{MaxRetries: 2}, Dependencies{
		Store: st, Git: hg, Sandbox: sbxMgr, AST: &mockASTIndexer{}, LLM: llmMock, GitHub: gh,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	outcome, err := runner.ExecuteJob(t.Context(), msg)
	if err != nil {
		t.Fatalf("ExecuteJob: %v", err)
	}
	if outcome.FinalStatus != store.JobStatusPROpened {
		t.Fatalf("FinalStatus = %s, want PR_OPENED", outcome.FinalStatus)
	}
	// Baseline output was included in initial user prompt with secret redacted.
	firstUserMsg := llmMock.requests[0].Messages[1].Content
	if !strings.Contains(firstUserMsg, "FAIL TestAdd") || strings.Contains(firstUserMsg, "ghp_aaaaaaaaaaaaaaaa") {
		t.Fatalf("initial prompt missing redacted baseline output: %q", firstUserMsg)
	}
	// Cloned and targeted workflow run's head_branch.
	if len(hg.cloneReqs) != 1 || hg.cloneReqs[0].Ref != "fix/branch" {
		t.Fatalf("unexpected clone ref: %+v", hg.cloneReqs)
	}
	if len(gh.prReqs) != 1 || gh.prReqs[0].Base != "fix/branch" {
		t.Fatalf("unexpected PR base: %+v", gh.prReqs)
	}
}

func TestRunner_TestFailureRetriesExhaustedPostsRedactedComment(t *testing.T) {
	t.Parallel()

	st, hg, sbxMgr, sbx, gh, msg := makeFixture(t, store.TriggerIssueLabel)
	sbx.execFn = func(_ context.Context, _ sandbox.ExecRequest) (sandbox.ExecResult, error) {
		return sandbox.ExecResult{
			ExitCode: 1,
			Stderr:   []byte("FAIL TestAdd expected 5 got 0; secret=sk-dddddddddddddddd"),
		}, nil
	}

	llmMock := &scriptedLLM{
		turns: []scriptedTurn{
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"calc.go"}`)}}}},
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c2", Name: "search_replace", Arguments: json.RawMessage(`{"path":"calc.go","search":"return a - b","replace":"return a * b"}`)}}}},
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c3", Name: "search_replace", Arguments: json.RawMessage(`{"path":"calc.go","search":"return a * b","replace":"return a / b"}`)}}}},
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c4", Name: "search_replace", Arguments: json.RawMessage(`{"path":"calc.go","search":"return a / b","replace":"return 0"}`)}}}},
		},
	}

	runner, err := NewRunner(Config{MaxRetries: 2}, Dependencies{
		Store: st, Git: hg, Sandbox: sbxMgr, AST: &mockASTIndexer{}, LLM: llmMock, GitHub: gh,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	outcome, err := runner.ExecuteJob(t.Context(), msg)
	if !errors.Is(err, ErrRetriesExhausted) {
		t.Fatalf("got err %v, want ErrRetriesExhausted", err)
	}
	if outcome.FinalStatus != store.JobStatusFailed || outcome.ErrorCode != ErrorCodeTestsFailed {
		t.Fatalf("outcome = %+v, want FAILED / TESTS_FAILED", outcome)
	}
	if outcome.TestRuns != 3 { // 1 initial test run + 2 retries
		t.Fatalf("TestRuns = %d, want 3", outcome.TestRuns)
	}
	if hg.commitCalls != 0 || hg.pushCalls != 0 || len(gh.prReqs) != 0 {
		t.Fatalf("hostgit/PR should not run on test failure: commit=%d push=%d prs=%d", hg.commitCalls, hg.pushCalls, len(gh.prReqs))
	}
	if len(gh.comments) != 1 {
		t.Fatalf("expected 1 diagnostic failure comment, got %d", len(gh.comments))
	}
	if strings.Contains(gh.comments[0], "sk-dddddddddddddddd") || !strings.Contains(gh.comments[0], "[REDACTED]") {
		t.Fatalf("failure comment leaked secret or omitted redaction: %q", gh.comments[0])
	}
	if !sbx.closed {
		t.Fatal("sandbox cleanup did not execute on exhausted retries")
	}
}

func TestRunner_JSONParseRepairPreservesPhase(t *testing.T) {
	t.Parallel()

	st, hg, sbxMgr, sbx, gh, msg := makeFixture(t, store.TriggerIssueLabel)
	llmMock := &scriptedLLM{
		turns: []scriptedTurn{
			// Turn 1 (ANALYZING): malformed concatenated JSON -> triggers 1-turn repair in ANALYZING.
			{
				resp: llm.ChatResponse{Content: `{"name":"read_file"}{"name":"search_replace"}`},
				err:  &llm.ParseError{Source: llm.ToolCallSourceRawJSON, Reason: "concatenated JSON", Err: llm.ErrConcatenatedJSON},
			},
			// Turn 2 (still ANALYZING): model recovers cleanly with read_file.
			{
				resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"calc.go"}`)}}},
			},
			// Turn 3: model calls search_replace with wrong snippet -> MCP non-oracle mismatch repair, enters PATCHING.
			{
				resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c2", Name: "search_replace", Arguments: json.RawMessage(`{"path":"calc.go","search":"return a + 999","replace":"return a + b"}`)}}},
			},
			// Turn 4 (PATCHING): malformed JSON -> triggers 1-turn repair preserving PATCHING phase.
			{
				resp: llm.ChatResponse{Content: `{broken json`},
				err:  &llm.ParseError{Source: llm.ToolCallSourceRawJSON, Reason: "invalid json"},
			},
			// Turn 5 (PATCHING): model recovers with exact search_replace -> tests pass -> PR_OPENED.
			{
				resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c3", Name: "search_replace", Arguments: json.RawMessage(`{"path":"calc.go","search":"return a - b","replace":"return a + b"}`)}}},
			},
		},
	}

	runner, err := NewRunner(Config{MaxRetries: 2, MaxParseRepairs: 1, MaxMatchRetries: 3}, Dependencies{
		Store: st, Git: hg, Sandbox: sbxMgr, AST: &mockASTIndexer{}, LLM: llmMock, GitHub: gh,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	outcome, err := runner.ExecuteJob(t.Context(), msg)
	if err != nil {
		t.Fatalf("ExecuteJob failed: %v", err)
	}
	if outcome.FinalStatus != store.JobStatusPROpened || outcome.ParseRepairs != 2 {
		t.Fatalf("outcome = %+v, want PR_OPENED with ParseRepairs=2", outcome)
	}

	// Assert Turn 2 repair prompt preserved ANALYZING discovery phase (no blind edits!).
	analyzingRepairMsg := llmMock.requests[1].Messages[len(llmMock.requests[1].Messages)-1].Content
	if !strings.Contains(analyzingRepairMsg, "discovery phase") || !strings.Contains(analyzingRepairMsg, "do NOT guess edits") {
		t.Fatalf("ANALYZING repair prompt failed to preserve discovery phase: %q", analyzingRepairMsg)
	}
	// Assert Turn 5 repair prompt preserved PATCHING phase.
	patchingRepairMsg := llmMock.requests[4].Messages[len(llmMock.requests[4].Messages)-1].Content
	if !strings.Contains(patchingRepairMsg, "patching phase") {
		t.Fatalf("PATCHING repair prompt failed to preserve patching phase: %q", patchingRepairMsg)
	}
	if !sbx.closed {
		t.Fatal("sandbox cleanup did not run")
	}
}

func TestRunner_PostTestDiffSecurityRejectionsNeverTouchHostClone(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		diff          string
		wantErrSubstr string
	}{
		{
			name: "rejects github workflow modification",
			diff: "diff --git a/.github/workflows/ci.yml b/.github/workflows/ci.yml\n" +
				"new file mode 100644\n" +
				"index 0000000..1111111\n" +
				"--- /dev/null\n" +
				"+++ b/.github/workflows/ci.yml\n" +
				"@@ -0,0 +1 @@\n" +
				"+name: pwn\n",
			wantErrSubstr: ".github",
		},
		{
			name: "rejects git symlink mode 120000",
			diff: "diff --git a/evil_link b/evil_link\n" +
				"new file mode 120000\n" +
				"index 0000000..1111111\n" +
				"--- /dev/null\n" +
				"+++ b/evil_link\n" +
				"@@ -0,0 +1 @@\n" +
				"+/etc/passwd\n",
			wantErrSubstr: "120000",
		},
		{
			name: "rejects .env secret file write",
			diff: "diff --git a/.env b/.env\n" +
				"new file mode 100644\n" +
				"index 0000000..1111111\n" +
				"--- /dev/null\n" +
				"+++ b/.env\n" +
				"@@ -0,0 +1 @@\n" +
				"+SECRET=1\n",
			wantErrSubstr: ".env",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			st, hg, sbxMgr, sbx, gh, msg := makeFixture(t, store.TriggerIssueLabel)
			sbx.diffBytes = []byte(tc.diff)

			llmMock := &scriptedLLM{
				turns: []scriptedTurn{
					{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"calc.go"}`)}}}},
					{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c2", Name: "search_replace", Arguments: json.RawMessage(`{"path":"calc.go","search":"return a - b","replace":"return a + b"}`)}}}},
				},
			}

			runner, err := NewRunner(Config{MaxRetries: 1}, Dependencies{
				Store: st, Git: hg, Sandbox: sbxMgr, AST: &mockASTIndexer{}, LLM: llmMock, GitHub: gh,
			})
			if err != nil {
				t.Fatalf("NewRunner: %v", err)
			}

			outcome, err := runner.ExecuteJob(t.Context(), msg)
			if !errors.Is(err, ErrDiffRejected) {
				t.Fatalf("got err %v, want ErrDiffRejected", err)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantErrSubstr)
			}
			if outcome.FinalStatus != store.JobStatusFailed || outcome.ErrorCode != ErrorCodeDiffValidation {
				t.Fatalf("outcome = %+v, want FAILED / DIFF_VALIDATION_FAILED", outcome)
			}
			// Host clone and GitHub PR API MUST NEVER be touched!
			if hg.checkCalls != 0 || hg.commitCalls != 0 || hg.pushCalls != 0 || len(gh.prReqs) != 0 {
				t.Fatalf("host clone or PR was touched despite rejected diff: check=%d commit=%d push=%d prs=%d",
					hg.checkCalls, hg.commitCalls, hg.pushCalls, len(gh.prReqs))
			}
			for _, tr := range st.transitions {
				if tr.To == store.JobStatusPROpened {
					t.Fatal("PR_OPENED was reached for rejected diff")
				}
			}
			if !sbx.closed {
				t.Fatal("sandbox was not cleaned up")
			}
			if !hg.createdWS.isClosed() {
				t.Fatal("host workspace was not closed")
			}
		})
	}
}

func TestRunner_CleanupOnTimeoutAndTruncation(t *testing.T) {
	t.Parallel()

	t.Run("sandbox exec timeout transitions to TIMEOUT and cleans up", func(t *testing.T) {
		t.Parallel()

		st, hg, sbxMgr, sbx, gh, msg := makeFixture(t, store.TriggerIssueLabel)
		sbx.execFn = func(_ context.Context, _ sandbox.ExecRequest) (sandbox.ExecResult, error) {
			return sandbox.ExecResult{}, fmt.Errorf("%w: killed", sandbox.ErrExecTimeout)
		}

		llmMock := &scriptedLLM{
			turns: []scriptedTurn{
				{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"calc.go"}`)}}}},
				{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c2", Name: "search_replace", Arguments: json.RawMessage(`{"path":"calc.go","search":"return a - b","replace":"return a + b"}`)}}}},
			},
		}

		runner, err := NewRunner(Config{MaxRetries: 1}, Dependencies{
			Store: st, Git: hg, Sandbox: sbxMgr, AST: &mockASTIndexer{}, LLM: llmMock, GitHub: gh,
		})
		if err != nil {
			t.Fatalf("NewRunner: %v", err)
		}

		outcome, err := runner.ExecuteJob(t.Context(), msg)
		if !errors.Is(err, ErrJobTimeout) {
			t.Fatalf("got err %v, want ErrJobTimeout", err)
		}
		if outcome.FinalStatus != store.JobStatusTimeout || outcome.ErrorCode != ErrorCodeJobTimeout {
			t.Fatalf("outcome = %+v, want TIMEOUT / JOB_TIMEOUT", outcome)
		}
		if !sbx.closed {
			t.Fatal("sandbox was not closed after timeout")
		}
		if !hg.createdWS.isClosed() {
			t.Fatal("host workspace was not closed after timeout")
		}
	})

	t.Run("prompt truncation fails fast and cleans up", func(t *testing.T) {
		t.Parallel()

		st, hg, sbxMgr, sbx, gh, msg := makeFixture(t, store.TriggerIssueLabel)
		llmMock := &scriptedLLM{
			turns: []scriptedTurn{
				{err: &llm.TruncationError{EstimatedTokens: 7312, ReportedTokens: 2050, NumCtx: 8192, MinRatio: 0.65}},
			},
		}

		runner, err := NewRunner(Config{}, Dependencies{
			Store: st, Git: hg, Sandbox: sbxMgr, AST: &mockASTIndexer{}, LLM: llmMock, GitHub: gh,
		})
		if err != nil {
			t.Fatalf("NewRunner: %v", err)
		}

		outcome, err := runner.ExecuteJob(t.Context(), msg)
		if !errors.Is(err, llm.ErrPromptTruncated) {
			t.Fatalf("got err %v, want ErrPromptTruncated", err)
		}
		if outcome.FinalStatus != store.JobStatusFailed || outcome.ErrorCode != ErrorCodeContextTruncated {
			t.Fatalf("outcome = %+v, want FAILED / CONTEXT_TRUNCATED", outcome)
		}
		if !sbx.closed {
			t.Fatal("sandbox was not closed after prompt truncation")
		}
	})
}

func TestRunner_RunQueueConsumePoisonPillAndShutdown(t *testing.T) {
	t.Parallel()

	st, hg, sbxMgr, sbx, gh, msg := makeFixture(t, store.TriggerIssueLabel)
	llmMock := &scriptedLLM{
		turns: []scriptedTurn{
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"calc.go"}`)}}}},
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "c2", Name: "search_replace", Arguments: json.RawMessage(`{"path":"calc.go","search":"return a - b","replace":"return a + b"}`)}}}},
		},
	}

	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	q := &mockQueueConsumer{
		batches: []mockConsumeBatch{
			{
				deliveries: []queue.Delivery{{StreamID: "1-0", Message: msg}},
				err: &queue.BatchDecodeError{
					Entries: []queue.DecodeEntryError{{StreamID: "0-1", Err: queue.ErrInvalidMessage}},
				},
			},
		},
		onEmptyCancel: cancelRun,
	}

	runner, err := NewRunner(Config{ConsumeBlock: 5 * time.Millisecond}, Dependencies{
		Store: st, Queue: q, Git: hg, Sandbox: sbxMgr, AST: &mockASTIndexer{}, LLM: llmMock, GitHub: gh,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	if err := runner.Run(runCtx); err != nil {
		t.Fatalf("Runner.Run: %v", err)
	}
	if !slices.Contains(q.acked, "0-1") || !slices.Contains(q.acked, "1-0") {
		t.Fatalf("expected both poison (0-1) and valid (1-0) entries acked, got %v", q.acked)
	}
	if !sbx.closed {
		t.Fatal("sandbox was not closed")
	}

	// Claim conflict skips cleanly without touching sandbox.
	stConflict, hg2, sbxMgr2, _, gh2, msg2 := makeFixture(t, store.TriggerIssueLabel)
	stConflict.claimErr = store.ErrConflict
	runner2, err := NewRunner(Config{}, Dependencies{
		Store: stConflict, Git: hg2, Sandbox: sbxMgr2, AST: &mockASTIndexer{}, LLM: &scriptedLLM{}, GitHub: gh2,
	})
	if err != nil {
		t.Fatalf("NewRunner 2: %v", err)
	}
	out2, err := runner2.ExecuteJob(t.Context(), msg2)
	if err != nil || !out2.Skipped {
		t.Fatalf("conflict outcome = %+v err=%v, want skipped nil error", out2, err)
	}
	if len(sbxMgr2.createReqs) != 0 {
		t.Fatal("sandbox should not be created on claim conflict")
	}
}
