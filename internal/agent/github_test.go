package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeTokenManager struct {
	mu          sync.Mutex
	tokens      []string
	idx         int
	invalidated []int64
	tokenErr    error
	tokenCalls  int
	lastInstall int64
}

func (f *fakeTokenManager) Token(_ context.Context, installationID int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenCalls++
	f.lastInstall = installationID
	if f.tokenErr != nil {
		return "", f.tokenErr
	}
	if len(f.tokens) == 0 {
		return "ghs_aaaaaaaaaaaaaaaa", nil
	}
	if f.idx >= len(f.tokens) {
		return f.tokens[len(f.tokens)-1], nil
	}
	tok := f.tokens[f.idx]
	f.idx++
	return tok, nil
}

func (f *fakeTokenManager) Invalidate(installationID int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.invalidated = append(f.invalidated, installationID)
}

func TestRESTGitHubClient_LifecycleAnd401Retry(t *testing.T) {
	t.Parallel()

	const staleTok = "ghs_aaaaaaaaaaaaaaaa"
	const freshTok = "ghs_bbbbbbbbbbbbbbbb"

	var mu sync.Mutex
	var issueAttempts int
	var gotCommentBody string
	var gotPRTitle, gotPRHead, gotPRBase string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo/issues/42":
			mu.Lock()
			issueAttempts++
			attempt := issueAttempts
			mu.Unlock()
			if attempt == 1 {
				if auth != "Bearer "+staleTok {
					t.Errorf("attempt 1 auth = %q, want stale token", auth)
				}
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if auth != "Bearer "+freshTok {
				t.Errorf("attempt 2 auth = %q, want fresh token", auth)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"number":42,"title":"Fix Add","body":"Add returns wrong sum","html_url":"https://github.com/acme/demo/issues/42","labels":[{"name":"graft-fix"}]}`))

		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo/actions/runs/99":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":99,"name":"CI","path":".github/workflows/ci.yml","head_branch":"feature/fix","head_sha":"deadbeef1234","conclusion":"failure","html_url":"https://github.com/acme/demo/actions/runs/99"}`))

		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo/actions/runs/99/jobs":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jobs":[{"name":"test","conclusion":"failure","steps":[{"name":"Checkout","conclusion":"success","number":1},{"name":"Run go test","conclusion":"failure","number":2}]}]}`))

		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/demo/pulls":
			var req struct {
				Title string `json:"title"`
				Body  string `json:"body"`
				Head  string `json:"head"`
				Base  string `json:"base"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			gotPRTitle = req.Title
			gotPRHead = req.Head
			gotPRBase = req.Base
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"number":7,"html_url":"https://github.com/acme/demo/pull/7"}`))

		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/demo/issues/42/comments":
			var req struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			gotCommentBody = req.Body
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":1}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tm := &fakeTokenManager{tokens: []string{staleTok, freshTok}}
	cli, err := NewGitHubClient(tm, WithGitHubBaseURL(srv.URL), WithGitHubHTTPClient(srv.Client()), WithGitHubTimeout(5*time.Second))
	if err != nil {
		t.Fatalf("NewGitHubClient: %v", err)
	}

	issue, err := cli.GetIssue(t.Context(), "acme/demo", 101, 42)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if issue.Title != "Fix Add" || len(issue.Labels) != 1 || issue.Labels[0] != "graft-fix" {
		t.Fatalf("unexpected issue: %+v", issue)
	}
	if len(tm.invalidated) != 1 || tm.invalidated[0] != 101 {
		t.Fatalf("expected 1 token invalidation for installation 101, got %v", tm.invalidated)
	}

	run, err := cli.GetWorkflowRun(t.Context(), "acme/demo", 101, 99)
	if err != nil {
		t.Fatalf("GetWorkflowRun: %v", err)
	}
	if run.HeadBranch != "feature/fix" || len(run.FailedJobs) != 1 || len(run.FailedJobs[0].FailedSteps) != 1 {
		t.Fatalf("unexpected workflow run: %+v", run)
	}
	if run.FailedJobs[0].FailedSteps[0].Name != "Run go test" {
		t.Fatalf("unexpected failed step: %+v", run.FailedJobs[0].FailedSteps[0])
	}

	pr, err := cli.CreatePullRequest(t.Context(), "acme/demo", 101, CreatePRRequest{
		Title: "fix: resolve issue #42",
		Body:  "Closes #42",
		Head:  "graft/job-123",
		Base:  "main",
	})
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if pr.Number != 7 || pr.URL != "https://github.com/acme/demo/pull/7" {
		t.Fatalf("unexpected PR: %+v", pr)
	}
	if gotPRTitle != "fix: resolve issue #42" || gotPRHead != "graft/job-123" || gotPRBase != "main" {
		t.Fatalf("unexpected PR request: title=%q head=%q base=%q", gotPRTitle, gotPRHead, gotPRBase)
	}

	// Comment body must be scrubbed before sending (FR-10, T-03).
	if err := cli.CreateIssueComment(t.Context(), "acme/demo", 101, 42, "Failed with token ghp_aaaaaaaaaaaaaaaa"); err != nil {
		t.Fatalf("CreateIssueComment: %v", err)
	}
	if strings.Contains(gotCommentBody, "ghp_aaaaaaaaaaaaaaaa") || !strings.Contains(gotCommentBody, "[REDACTED]") {
		t.Fatalf("comment body not redacted: %q", gotCommentBody)
	}
}

func TestRESTGitHubClient_SecurityAndZeroLeak(t *testing.T) {
	t.Parallel()

	const secretTok = "ghs_cccccccccccccccc"

	// Redirect blocking prevents Authorization header leaks across hops (T-03).
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example/steal", http.StatusFound)
	}))
	t.Cleanup(redirectSrv.Close)

	tm := &fakeTokenManager{tokens: []string{secretTok}}
	cli, err := NewGitHubClient(tm, WithGitHubBaseURL(redirectSrv.URL), WithGitHubHTTPClient(redirectSrv.Client()))
	if err != nil {
		t.Fatalf("NewGitHubClient: %v", err)
	}

	_, err = cli.GetIssue(t.Context(), "acme/demo", 10, 1)
	if !errors.Is(err, ErrGitHubAPI) || !strings.Contains(err.Error(), "redirect blocked") {
		t.Fatalf("expected redirect blocked error, got %v", err)
	}
	if strings.Contains(err.Error(), secretTok) || strings.Contains(err.Error(), "evil.example") {
		t.Fatalf("error leaked secret or redirect URL: %q", err.Error())
	}

	// Check String/GoString/slog/MarshalText non-leakage.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	logger.Info("client", "gh", cli)
	text, err := cli.MarshalText()
	if err != nil {
		t.Fatalf("MarshalText: %v", err)
	}
	for _, repr := range []string{
		cli.String(),
		fmt.Sprintf("%v", cli),
		fmt.Sprintf("%+v", cli),
		fmt.Sprintf("%#v", cli),
		logBuf.String(),
		string(text),
	} {
		if strings.Contains(repr, secretTok) {
			t.Fatalf("representation leaked token: %q", repr)
		}
	}

	// Config validation rejects bad inputs.
	badCases := []struct {
		name          string
		tokens        *fakeTokenManager
		opts          []GitHubClientOption
		wantErrSubstr string
	}{
		{
			name:          "nil token manager",
			tokens:        nil,
			wantErrSubstr: "token manager is required",
		},
		{
			name:          "userinfo in base URL",
			tokens:        tm,
			opts:          []GitHubClientOption{WithGitHubBaseURL("https://user:pass@api.github.com")},
			wantErrSubstr: "userinfo",
		},
		{
			name:          "query in base URL",
			tokens:        tm,
			opts:          []GitHubClientOption{WithGitHubBaseURL("https://api.github.com?x=1")},
			wantErrSubstr: "query",
		},
		{
			name:          "invalid timeout",
			tokens:        tm,
			opts:          []GitHubClientOption{WithGitHubTimeout(0)},
			wantErrSubstr: "timeout",
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mgr interface {
				Token(context.Context, int64) (string, error)
				Invalidate(int64)
			}
			if tc.tokens != nil {
				mgr = tc.tokens
			}
			_, err := NewGitHubClient(mgr, tc.opts...)
			if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("got err %v, want ErrInvalidConfig with %q", err, tc.wantErrSubstr)
			}
		})
	}
}
