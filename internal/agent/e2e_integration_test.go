package agent

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/ast"
	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/hostgit"
	"github.com/HaroldHF/Graft/internal/llm"
	"github.com/HaroldHF/Graft/internal/queue"
	"github.com/HaroldHF/Graft/internal/sandbox"
	"github.com/HaroldHF/Graft/internal/store"
	"github.com/HaroldHF/Graft/internal/webhook"
	"github.com/google/uuid"
)

// localBareHostGitAdapter delegates every Git operation to the real production
// hostgit.Manager while remapping the configured HTTPS repo URL to a local
// file:// bare repository created for the E2E integration test.
type localBareHostGitAdapter struct {
	mgr         *hostgit.Manager
	bareFileURL string
}

func (a *localBareHostGitAdapter) Clone(ctx context.Context, req hostgit.CloneRequest) (GitWorkspace, error) {
	req.RepoURL = a.bareFileURL
	req.InstallationID = 0
	return a.mgr.Clone(ctx, req)
}

func (a *localBareHostGitAdapter) CheckPatch(ctx context.Context, ws GitWorkspace, diff []byte) error {
	hw, ok := ws.(*hostgit.Workspace)
	if !ok {
		return fmt.Errorf("unexpected workspace type %T", ws)
	}
	return a.mgr.CheckPatch(ctx, hw, diff)
}

func (a *localBareHostGitAdapter) ApplyAndCommit(ctx context.Context, ws GitWorkspace, req hostgit.CommitRequest) (string, error) {
	hw, ok := ws.(*hostgit.Workspace)
	if !ok {
		return "", fmt.Errorf("unexpected workspace type %T", ws)
	}
	return a.mgr.ApplyAndCommit(ctx, hw, req)
}

func (a *localBareHostGitAdapter) Push(ctx context.Context, ws GitWorkspace, req hostgit.PushRequest) error {
	hw, ok := ws.(*hostgit.Workspace)
	if !ok {
		return fmt.Errorf("unexpected workspace type %T", ws)
	}
	req.RepoURL = a.bareFileURL
	req.InstallationID = 0
	return a.mgr.Push(ctx, hw, req)
}

// TestE2E_FullPipelineWebhookToPROpened exercises the entire Phase 1–2 Graft
// stack end-to-end against real PostgreSQL, real Redis Streams, real HMAC
// webhook ingestion, real hostgit clone/commit/push, real offline Docker
// sandbox (NetworkMode: "none") running `go test ./...`, real pure-Go
// gotreesitter ASTIndexer, real MCP server + post-test ValidateUnifiedDiff,
// and real RESTGitHubClient (with a deterministic httptest GitHub stub and
// scripted LLMClient so CI runs reliably with zero external network flakiness).
func TestE2E_FullPipelineWebhookToPROpened(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping E2E integration test in -short mode")
	}

	dbURL := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	redisAddr := strings.TrimSpace(os.Getenv("TEST_REDIS_ADDR"))
	sandboxImage := strings.TrimSpace(os.Getenv("TEST_SANDBOX_IMAGE"))
	if dbURL == "" || redisAddr == "" || sandboxImage == "" {
		t.Skip("TEST_DATABASE_URL, TEST_REDIS_ADDR, and TEST_SANDBOX_IMAGE are required for E2E test")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	// 1. Open real PostgreSQL store and run migrations.
	st, err := store.Open(ctx, config.DSN(dbURL))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}

	// 2. Open real Redis Streams queue on an isolated per-test stream and group.
	suffix := uuid.NewString()[:8]
	q, err := queue.Open(ctx, config.RedisConfig{Addr: redisAddr},
		queue.WithStream("graft:e2e:jobs:"+suffix),
		queue.WithConsumerGroup("graft-e2e-workers-"+suffix),
	)
	if err != nil {
		t.Fatalf("queue.Open: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })

	// 3. Create a real bare Git repository containing a real failing Go unit test.
	bareDir := createE2EBareGoRepo(t)
	bareFileURL := "file:///" + strings.TrimPrefix(filepath.ToSlash(bareDir), "/")

	repoFullName := fmt.Sprintf("acme/e2e-calc-%s", suffix)
	githubRepoID := int64(900000 + time.Now().UnixNano()%100000)
	const installationID = int64(555001)
	const webhookSecret = "e2e-webhook-signing-secret"

	repo, err := st.UpsertRepository(ctx, store.UpsertRepositoryParams{
		GitHubRepoID:   githubRepoID,
		FullName:       repoFullName,
		InstallationID: installationID,
		DefaultBranch:  "main",
		SandboxImage:   sandboxImage,
		TestCmd:        "go test -v ./...",
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("UpsertRepository: %v", err)
	}

	// 4. Send a real HMAC-SHA256-signed GitHub webhook to the real webhook.Handler.
	whHandler, err := webhook.NewHandler(webhook.Dependencies{
		Config: config.WebhookConfig{
			Secret:       config.Secret(webhookSecret),
			TriggerLabel: "graft-fix",
		},
		Store:       st,
		Queue:       q,
		DBPinger:    st,
		QueuePinger: q,
	})
	if err != nil {
		t.Fatalf("webhook.NewHandler: %v", err)
	}

	deliveryID := uuid.NewString()
	whBody := fmt.Sprintf(`{
		"action": "labeled",
		"label": {"name": "graft-fix"},
		"issue": {"number": 1},
		"repository": {"id": %d, "full_name": %q},
		"installation": {"id": %d}
	}`, githubRepoID, repoFullName, installationID)

	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(whBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "issues")
	req.Header.Set("X-GitHub-Delivery", deliveryID)
	req.Header.Set("X-Hub-Signature-256", computeTestHMAC(webhookSecret, []byte(whBody)))

	rec := httptest.NewRecorder()
	whHandler.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("webhook POST status = %d, want 202; body=%s", rec.Code, rec.Body.String())
	}

	var accepted struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil {
		t.Fatalf("decode webhook response: %v", err)
	}
	jobID, err := uuid.Parse(accepted.JobID)
	if err != nil {
		t.Fatalf("parse job_id %q: %v", accepted.JobID, err)
	}

	// 5. Wire real RESTGitHubClient against an httptest stub for GitHub REST API.
	var prMu sync.Mutex
	var openedPR CreatePRRequest
	prURL := fmt.Sprintf("https://github.com/%s/pull/1", repoFullName)
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues/1"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"number":1,"title":"Fix Add function in calc.go","body":"Add(2, 3) returns -1 instead of 5.","labels":[{"name":"graft-fix"}]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
			var pr CreatePRRequest
			if err := json.NewDecoder(r.Body).Decode(&pr); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			prMu.Lock()
			openedPR = pr
			prMu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"number":1,"html_url":%q}`, prURL)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ghSrv.Close)

	ghClient, err := NewGitHubClient(&fakeTokenManager{tokens: []string{"ghs_eeeeeeeeeeeeeeee"}},
		WithGitHubBaseURL(ghSrv.URL),
		WithGitHubHTTPClient(ghSrv.Client()),
	)
	if err != nil {
		t.Fatalf("NewGitHubClient: %v", err)
	}

	// 6. Wire real Docker SandboxManager, real pure-Go ASTIndexer, real hostgit.Manager,
	// and a deterministic scripted LLM exercising TESTING -> PATCHING auto-repair.
	sbxMgr, err := sandbox.NewManager(config.SandboxConfig{
		CPUCores:   1,
		MemoryMB:   1024,
		PidsLimit:  256,
		MaxRetries: 3,
	})
	if err != nil {
		t.Fatalf("sandbox.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = sbxMgr.Close() })

	astIdx, err := ast.NewIndexer(ast.DefaultConfig())
	if err != nil {
		t.Fatalf("ast.NewIndexer: %v", err)
	}

	llmScript := &scriptedLLM{
		turns: []scriptedTurn{
			// Turn 1 (ANALYZING): read calc.go.
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "t1", Name: "read_file", Arguments: json.RawMessage(`{"path":"calc.go"}`)}}}},
			// Turn 2 (PATCHING #1): intentionally wrong edit -> real `go test` fails -> triggers TESTING -> PATCHING retry.
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "t2", Name: "search_replace", Arguments: json.RawMessage(`{"path":"calc.go","search":"return a - b","replace":"return a * b"}`)}}}},
			// Turn 3 (PATCHING #2): correct edit -> real `go test` passes -> ExtractDiff -> ValidateUnifiedDiff -> Push -> PR_OPENED.
			{resp: llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "t3", Name: "search_replace", Arguments: json.RawMessage(`{"path":"calc.go","search":"return a * b","replace":"return a + b"}`)}}}},
		},
	}

	runner, err := NewRunner(Config{
		ConsumerName:      "e2e-worker-" + suffix,
		HeartbeatInterval: 2 * time.Second,
		JobMaxTimeout:     2 * time.Minute,
		TestTimeout:       60 * time.Second,
		ConsumeBlock:      500 * time.Millisecond,
		MaxRetries:        3,
	}, Dependencies{
		Store:   st,
		Queue:   q,
		Git:     &localBareHostGitAdapter{mgr: hostgit.NewManager(hostgit.WithAllowLocalRepos()), bareFileURL: bareFileURL},
		Sandbox: sbxMgr,
		AST:     astIdx,
		LLM:     llmScript,
		GitHub:  ghClient,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	// 7. Run the real worker consumer loop until job reaches terminal state.
	runCtx, cancelRun := context.WithCancel(ctx)
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- runner.Run(runCtx)
	}()

	var finalJob store.Job
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		j, getErr := st.GetJob(ctx, jobID)
		if getErr != nil {
			cancelRun()
			t.Fatalf("GetJob: %v", getErr)
		}
		if j.Status.IsTerminal() {
			finalJob = j
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	cancelRun()
	if runErr := <-runErrCh; runErr != nil {
		t.Fatalf("runner.Run returned error: %v", runErr)
	}

	// 8. Verify PostgreSQL final job state, attempt count, and exact audit trail.
	events, err := st.ListJobEvents(ctx, jobID, 50)
	if err != nil {
		t.Fatalf("ListJobEvents: %v", err)
	}
	if finalJob.Status != store.JobStatusPROpened {
		for _, ev := range events {
			t.Logf("event: %v -> %s (%s) payload=%s", ev.FromStatus, ev.ToStatus, ev.EventType, string(ev.Payload))
		}
		t.Fatalf("final job status = %s (code=%s msg=%q), want PR_OPENED", finalJob.Status, finalJob.ErrorCode, finalJob.ErrorMessage)
	}
	if finalJob.Attempt != 2 {
		t.Fatalf("final job attempt = %d, want 2 (1 failed test retry)", finalJob.Attempt)
	}
	if finalJob.PRURL != prURL {
		t.Fatalf("final job PRURL = %q, want %q", finalJob.PRURL, prURL)
	}
	if finalJob.RepositoryID != repo.ID {
		t.Fatalf("final job repository_id = %s, want %s", finalJob.RepositoryID, repo.ID)
	}
	gotTrail := make([]store.JobStatus, 0, len(events))
	for _, ev := range events {
		gotTrail = append(gotTrail, ev.ToStatus)
	}
	wantTrail := []store.JobStatus{
		store.JobStatusQueued,
		store.JobStatusProvisioning,
		store.JobStatusAnalyzing,
		store.JobStatusPatching,
		store.JobStatusTesting,
		store.JobStatusPatching,
		store.JobStatusTesting,
		store.JobStatusPROpened,
	}
	if !slices.Equal(gotTrail, wantTrail) {
		t.Fatalf("job_events trail = %v, want %v", gotTrail, wantTrail)
	}

	// 9. Verify the pushed branch in the real bare Git repository contains the fix.
	wantBranch := fmt.Sprintf("graft/job-%s", jobID.String())
	prMu.Lock()
	gotPR := openedPR
	prMu.Unlock()
	if gotPR.Head != wantBranch || gotPR.Base != "main" || !strings.Contains(gotPR.Body, "Closes #1") {
		t.Fatalf("unexpected PR request: %+v", gotPR)
	}

	cmd := exec.CommandContext(ctx, "git", "--git-dir="+bareDir, "show", "refs/heads/"+wantBranch+":calc.go")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git show pushed branch failed: %v\n%s", err, string(out))
	}
	if !bytes.Contains(out, []byte("return a + b")) {
		t.Fatalf("pushed calc.go missing fix:\n%s", string(out))
	}
}

func computeTestHMAC(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func createE2EBareGoRepo(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	bareDir := filepath.Join(base, "origin.git")
	seedDir := filepath.Join(base, "seed")

	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	if err := os.MkdirAll(bareDir, 0o750); err != nil {
		t.Fatalf("mkdir bare: %v", err)
	}
	if err := os.MkdirAll(seedDir, 0o750); err != nil {
		t.Fatalf("mkdir seed: %v", err)
	}

	runGit(bareDir, "init", "--bare", "-q", "-b", "main")
	runGit(seedDir, "init", "-q", "-b", "main")
	runGit(seedDir, "config", "user.name", "E2E Seed")
	runGit(seedDir, "config", "user.email", "seed@graft.local")

	files := map[string]string{
		"go.mod":       "module example.com/e2ecalc\n\ngo 1.27\n",
		"calc.go":      "package e2ecalc\n\n// Add returns the sum of a and b.\nfunc Add(a, b int) int {\n\treturn a - b\n}\n",
		"calc_test.go": "package e2ecalc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif got := Add(2, 3); got != 5 {\n\t\tt.Fatalf(\"Add(2, 3) = %d, want 5\", got)\n\t}\n}\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(seedDir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	runGit(seedDir, "add", ".")
	runGit(seedDir, "commit", "-q", "--no-gpg-sign", "-m", "initial buggy commit")
	runGit(seedDir, "remote", "add", "origin", bareDir)
	runGit(seedDir, "push", "-q", "origin", "main")

	return bareDir
}
