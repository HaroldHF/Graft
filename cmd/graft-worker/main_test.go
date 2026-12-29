package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/agent"
	"github.com/HaroldHF/Graft/internal/ast"
	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/githubauth"
	"github.com/HaroldHF/Graft/internal/hostgit"
	"github.com/HaroldHF/Graft/internal/llm"
	"github.com/HaroldHF/Graft/internal/queue"
	"github.com/HaroldHF/Graft/internal/sandbox"
	"github.com/HaroldHF/Graft/internal/store"
	"github.com/google/uuid"
)

func mapLookup(values map[string]string) config.LookupFunc {
	return func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	}
}

func validWorkerEnv() map[string]string {
	return map[string]string{
		"DATABASE_URL":            "postgres://graft:top-secret-db-pass@localhost:5432/graft?sslmode=disable",
		"REDIS_PASSWORD":          "top-secret-redis-pass",
		"GITHUB_APP_ID":           "123456",
		"GITHUB_PRIVATE_KEY_PATH": "./secrets/github-app.private-key.pem",
		"LLM_PROVIDER":            "openai",
		"LLM_API_KEY":             "sk-top-secret-llm-key",
		"LLM_MODEL":               "gpt-4.1-mini",
	}
}

type fakeWorkerStore struct {
	closed atomic.Bool
}

func (f *fakeWorkerStore) GetRepositoryByID(context.Context, uuid.UUID) (store.Repository, error) {
	return store.Repository{}, store.ErrNotFound
}
func (f *fakeWorkerStore) GetJob(context.Context, uuid.UUID) (store.Job, error) {
	return store.Job{}, store.ErrNotFound
}
func (f *fakeWorkerStore) TransitionJobStatus(context.Context, store.TransitionJobParams) (store.Job, error) {
	return store.Job{}, store.ErrNotFound
}
func (f *fakeWorkerStore) TouchJobHeartbeat(context.Context, uuid.UUID, time.Time) error {
	return nil
}
func (f *fakeWorkerStore) Close() { f.closed.Store(true) }

type fakeWorkerQueue struct {
	closed       atomic.Bool
	ensureCalled atomic.Bool
}

func (f *fakeWorkerQueue) EnsureGroup(context.Context) error {
	f.ensureCalled.Store(true)
	return nil
}
func (f *fakeWorkerQueue) Consume(ctx context.Context, _ string, _ int64, _ time.Duration) ([]queue.Delivery, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (f *fakeWorkerQueue) Ack(context.Context, ...string) error { return nil }
func (f *fakeWorkerQueue) Close() error {
	f.closed.Store(true)
	return nil
}

type fakeTokenManager struct{}

func (f *fakeTokenManager) Token(context.Context, int64) (string, error) {
	return "ghs_aaaaaaaaaaaaaaaa", nil
}
func (f *fakeTokenManager) Invalidate(int64) {}

type fakeHostGit struct{}

func (f *fakeHostGit) Clone(context.Context, hostgit.CloneRequest) (*hostgit.Workspace, error) {
	return nil, errors.New("unused")
}
func (f *fakeHostGit) CheckPatch(context.Context, *hostgit.Workspace, []byte) error { return nil }
func (f *fakeHostGit) ApplyAndCommit(context.Context, *hostgit.Workspace, hostgit.CommitRequest) (string, error) {
	return "", nil
}
func (f *fakeHostGit) Push(context.Context, *hostgit.Workspace, hostgit.PushRequest) error {
	return nil
}

type fakeSandboxMgr struct {
	closed atomic.Bool
}

func (f *fakeSandboxMgr) Create(context.Context, sandbox.CreateRequest) (sandbox.Sandbox, error) {
	return nil, errors.New("unused")
}
func (f *fakeSandboxMgr) ForceRemove(context.Context, string) error { return nil }
func (f *fakeSandboxMgr) Close() error {
	f.closed.Store(true)
	return nil
}

type fakeAST struct{}

func (f *fakeAST) IndexRepo(context.Context, string) (*ast.RepoIndex, error) {
	return &ast.RepoIndex{}, nil
}
func (f *fakeAST) IndexFile(context.Context, string, string) (ast.FileSymbols, error) {
	return ast.FileSymbols{}, nil
}

type fakeLLM struct{}

func (f *fakeLLM) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}
func (f *fakeLLM) Preflight(context.Context) (llm.PreflightResult, error) {
	return llm.PreflightResult{
		Model:               "qwen",
		ModelLoaded:         true,
		ExpectedNumCtx:      8192,
		ActiveContextLength: 4096,
		SlotSubdivided:      true,
	}, nil
}

type fakeGitHub struct{}

func (f *fakeGitHub) GetIssue(context.Context, string, int64, int64) (agent.IssueContext, error) {
	return agent.IssueContext{}, nil
}
func (f *fakeGitHub) GetWorkflowRun(context.Context, string, int64, int64) (agent.WorkflowRunContext, error) {
	return agent.WorkflowRunContext{}, nil
}
func (f *fakeGitHub) CreatePullRequest(context.Context, string, int64, agent.CreatePRRequest) (agent.PullRequest, error) {
	return agent.PullRequest{}, nil
}
func (f *fakeGitHub) CreateIssueComment(context.Context, string, int64, int64, string) error {
	return nil
}

func fakeDeps(st *fakeWorkerStore, q *fakeWorkerQueue, sbx *fakeSandboxMgr, onReady func(string)) runtimeDeps {
	return runtimeDeps{
		openStore: func(context.Context, config.DSN) (workerStore, error) { return st, nil },
		openQueue: func(context.Context, config.RedisConfig) (workerQueue, error) { return q, nil },
		newTokenManager: func(config.GitHubAppConfig, *slog.Logger) (githubauth.TokenManager, error) {
			return &fakeTokenManager{}, nil
		},
		newHostGit:      func(githubauth.TokenManager) hostgit.WorkspaceManager { return &fakeHostGit{} },
		newSandbox:      func(config.SandboxConfig) (sandbox.SandboxManager, error) { return sbx, nil },
		newAST:          func() (ast.ASTIndexer, error) { return &fakeAST{}, nil },
		newLLM:          func(config.LLMConfig, *slog.Logger) (llm.LLMClient, error) { return &fakeLLM{}, nil },
		newGitHubClient: func(githubauth.TokenManager) (agent.GitHubClient, error) { return &fakeGitHub{}, nil },
		consumerName:    "test-worker-1",
		onReady:         onReady,
	}
}

func TestRunCLIAndValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		canceled      bool
		nilStdout     bool
		args          []string
		env           map[string]string
		wantSubstr    string
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name:       "prints version summary without env vars",
			args:       []string{"-version"},
			env:        map[string]string{},
			wantSubstr: "graft-worker version=",
		},
		{
			name:      "handles nil stdout safely with -version",
			nilStdout: true,
			args:      []string{"-version"},
			env:       map[string]string{},
		},
		{
			name:       "prints help and exits cleanly without env vars",
			args:       []string{"--help"},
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
			env:           validWorkerEnv(),
			wantErr:       true,
			wantErrSubstr: "parse flags:",
		},
		{
			name:          "rejects unexpected positional arguments",
			args:          []string{"typo", "-version"},
			env:           validWorkerEnv(),
			wantErr:       true,
			wantErrSubstr: "unexpected positional arguments:",
		},
		{
			name:          "honors canceled context",
			canceled:      true,
			env:           validWorkerEnv(),
			wantErr:       true,
			wantErrSubstr: "context canceled before startup:",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			if tc.canceled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}

			var out bytes.Buffer
			var err error
			if tc.nilStdout {
				err = run(ctx, tc.args, mapLookup(tc.env), nil)
			} else {
				err = run(ctx, tc.args, mapLookup(tc.env), &out)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("run(%v) expected error, got nil", tc.args)
				}
				if tc.wantErrSubstr != "" && !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("run(%v) error = %q, want substring %q", tc.args, err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("run(%v) unexpected error: %v", tc.args, err)
			}
			if tc.wantSubstr != "" && !strings.Contains(out.String(), tc.wantSubstr) {
				t.Fatalf("run(%v) output = %q, want substring %q", tc.args, out.String(), tc.wantSubstr)
			}
		})
	}
}

func TestRunWithDeps_StartupShutdownAndRedaction(t *testing.T) {
	t.Parallel()

	st := &fakeWorkerStore{}
	q := &fakeWorkerQueue{}
	sbx := &fakeSandboxMgr{}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var out bytes.Buffer
	deps := fakeDeps(st, q, sbx, func(consumer string) {
		if consumer != "test-worker-1" {
			t.Errorf("consumer = %q, want test-worker-1", consumer)
		}
		cancel()
	})

	if err := runWithDeps(ctx, nil, mapLookup(validWorkerEnv()), &out, deps); err != nil {
		t.Fatalf("runWithDeps: %v", err)
	}

	got := out.String()
	for _, want := range []string{"graft-worker started", "graft-worker stopped cleanly", "slot subdivision"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	for _, secret := range []string{"top-secret-db-pass", "top-secret-redis-pass", "sk-top-secret-llm-key"} {
		if strings.Contains(got, secret) {
			t.Errorf("output leaked secret %q:\n%s", secret, got)
		}
	}
	if !q.ensureCalled.Load() {
		t.Error("expected queue.EnsureGroup to be called")
	}
	if !st.closed.Load() || !q.closed.Load() || !sbx.closed.Load() {
		t.Errorf("resources not closed cleanly: store=%v queue=%v sandbox=%v", st.closed.Load(), q.closed.Load(), sbx.closed.Load())
	}
}

func TestRunWithDeps_InitErrorPropagation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		mutate        func(*runtimeDeps)
		wantErrSubstr string
	}{
		{
			name: "openStore error",
			mutate: func(d *runtimeDeps) {
				d.openStore = func(context.Context, config.DSN) (workerStore, error) { return nil, errors.New("db down") }
			},
			wantErrSubstr: "open store:",
		},
		{
			name: "openQueue error",
			mutate: func(d *runtimeDeps) {
				d.openQueue = func(context.Context, config.RedisConfig) (workerQueue, error) { return nil, errors.New("redis down") }
			},
			wantErrSubstr: "open queue:",
		},
		{
			name: "token manager error",
			mutate: func(d *runtimeDeps) {
				d.newTokenManager = func(config.GitHubAppConfig, *slog.Logger) (githubauth.TokenManager, error) {
					return nil, errors.New("bad pem")
				}
			},
			wantErrSubstr: "create github token manager:",
		},
		{
			name: "sandbox manager error",
			mutate: func(d *runtimeDeps) {
				d.newSandbox = func(config.SandboxConfig) (sandbox.SandboxManager, error) { return nil, errors.New("no docker") }
			},
			wantErrSubstr: "create sandbox manager:",
		},
		{
			name: "LLM client error",
			mutate: func(d *runtimeDeps) {
				d.newLLM = func(config.LLMConfig, *slog.Logger) (llm.LLMClient, error) { return nil, errors.New("bad llm") }
			},
			wantErrSubstr: "create LLM client:",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := &fakeWorkerStore{}
			q := &fakeWorkerQueue{}
			sbx := &fakeSandboxMgr{}
			deps := fakeDeps(st, q, sbx, nil)
			tc.mutate(&deps)

			err := runWithDeps(t.Context(), nil, mapLookup(validWorkerEnv()), nil, deps)
			if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("got err %v, want substring %q", err, tc.wantErrSubstr)
			}
		})
	}
}
