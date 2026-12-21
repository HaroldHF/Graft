// Package agent implements the autonomous Graft worker lifecycle orchestrator,
// combining host-side Git, AST repository mapping, MCP guardrails, dual-transport
// LLM reasoning, network-isolated Docker sandbox testing, post-test diff
// re-validation, and GitHub Pull Request creation (FR-02, FR-08, FR-09, FR-10,
// ADR-001–ADR-005, T-01–T-09).
package agent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/HaroldHF/Graft/internal/ast"
	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/hostgit"
	"github.com/HaroldHF/Graft/internal/llm"
	"github.com/HaroldHF/Graft/internal/queue"
	"github.com/HaroldHF/Graft/internal/sandbox"
	"github.com/HaroldHF/Graft/internal/store"
	"github.com/google/uuid"
)

// Operational defaults grounded in frozen Phase 0 budgets (FR-02, FR-08, FR-09, FR-10, NFR-06, NFR-08).
const (
	DefaultRepoMapTokenBudget   = ast.DefaultTokenBudget
	DefaultMaxRetries           = config.DefaultSandboxMaxRetries
	DefaultMaxMatchRetries      = 3
	DefaultMaxParseRepairs      = 1
	DefaultMaxDiscoveryTurns    = 8
	DefaultMaxTotalTurns        = 24
	DefaultConsumeBlock         = 2 * time.Second
	DefaultHeartbeatInterval    = time.Duration(config.DefaultJobHeartbeatSec) * time.Second
	DefaultJobMaxTimeout        = time.Duration(config.DefaultJobMaxTimeoutSec) * time.Second
	DefaultTestTimeout          = 5 * time.Minute
	DefaultGitHubTimeout        = 20 * time.Second
	DefaultCleanupTimeout       = 15 * time.Second
	DefaultDBTransitionTimeout  = 10 * time.Second
	DefaultCommentTimeout       = 15 * time.Second
	DefaultMaxTestOutputBytes   = 8 * 1024
	DefaultMaxCommentBytes      = 8 * 1024
	DefaultMaxIssueContextBytes = 12 * 1024
	DefaultAuthorName           = "Graft Bot"
	DefaultAuthorEmail          = "graft-bot@users.noreply.github.com"
	DefaultGitHubAPIBaseURL     = "https://api.github.com"
	DefaultGitHubWebBaseURL     = "https://github.com"
)

// IssueContext contains untrusted GitHub issue metadata fetched on the Worker Host.
type IssueContext struct {
	Number int64
	Title  string
	Body   string
	Labels []string
	URL    string
}

// WorkflowStepFailure describes a single failed step inside a GitHub Actions job.
type WorkflowStepFailure struct {
	Name       string
	Conclusion string
	Number     int
}

// WorkflowJobFailure describes a failed job inside a GitHub Actions workflow run.
type WorkflowJobFailure struct {
	Name        string
	Conclusion  string
	FailedSteps []WorkflowStepFailure
}

// WorkflowRunContext contains untrusted GitHub Actions workflow run metadata
// fetched on the Worker Host for workflow_run triggers.
type WorkflowRunContext struct {
	ID         int64
	Name       string
	Path       string
	HeadBranch string
	HeadSHA    string
	Conclusion string
	URL        string
	FailedJobs []WorkflowJobFailure
}

// CreatePRRequest configures Pull Request creation on GitHub.
type CreatePRRequest struct {
	Title string
	Body  string
	Head  string
	Base  string
}

// PullRequest represents a newly opened GitHub Pull Request.
type PullRequest struct {
	Number int64
	URL    string
}

// GitHubClient defines the narrow GitHub REST API contract executed exclusively
// from the privileged Worker Host (never inside the offline sandbox).
type GitHubClient interface {
	GetIssue(ctx context.Context, repoFullName string, installationID, issueNumber int64) (IssueContext, error)
	GetWorkflowRun(ctx context.Context, repoFullName string, installationID, runID int64) (WorkflowRunContext, error)
	CreatePullRequest(ctx context.Context, repoFullName string, installationID int64, req CreatePRRequest) (PullRequest, error)
	CreateIssueComment(ctx context.Context, repoFullName string, installationID, issueNumber int64, body string) error
}

// TelemetryEvent carries redacted lifecycle or diagnostic milestones for optional
// real-time streaming (Phase 3 graft:telemetry integration hook).
type TelemetryEvent struct {
	JobID     uuid.UUID
	Status    store.JobStatus
	EventType string
	Message   string
	Timestamp time.Time
}

// TelemetryPublisher optionally publishes redacted job telemetry events.
type TelemetryPublisher interface {
	Publish(ctx context.Context, event TelemetryEvent) error
}

// Config holds operational budgets and defaults for the agent Runner.
type Config struct {
	ConsumerName        string
	GitHubWebBaseURL    string
	AuthorName          string
	AuthorEmail         string
	HeartbeatInterval   time.Duration
	JobMaxTimeout       time.Duration
	TestTimeout         time.Duration
	ConsumeBlock        time.Duration
	CleanupTimeout      time.Duration
	MaxRetries          int
	MaxMatchRetries     int
	MaxParseRepairs     int
	MaxDiscoveryTurns   int
	MaxTotalTurns       int
	RepoMapTokenBudget  int
	MaxTestOutputBytes  int
	MaxCommentBytes     int
	MaxIssueContextByte int
	DefaultSandboxImage string
}

// LogValue implements slog.LogValuer with non-sensitive operational fields.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("consumer_name", c.ConsumerName),
		slog.Duration("heartbeat_interval", c.HeartbeatInterval),
		slog.Duration("job_max_timeout", c.JobMaxTimeout),
		slog.Duration("test_timeout", c.TestTimeout),
		slog.Int("max_retries", c.MaxRetries),
		slog.Int("max_match_retries", c.MaxMatchRetries),
		slog.Int("max_total_turns", c.MaxTotalTurns),
		slog.Int("repo_map_token_budget", c.RepoMapTokenBudget),
	)
}

// String implements fmt.Stringer cleanly.
func (c Config) String() string {
	type plain Config
	return fmt.Sprintf("%+v", plain(c))
}

func (c Config) withDefaultsAndValidate() (Config, error) {
	out := c
	if strings.TrimSpace(out.ConsumerName) == "" {
		out.ConsumerName = "graft-worker-1"
	} else {
		out.ConsumerName = strings.TrimSpace(out.ConsumerName)
	}
	if strings.TrimSpace(out.GitHubWebBaseURL) == "" {
		out.GitHubWebBaseURL = DefaultGitHubWebBaseURL
	} else {
		out.GitHubWebBaseURL = strings.TrimRight(strings.TrimSpace(out.GitHubWebBaseURL), "/")
	}
	if strings.TrimSpace(out.AuthorName) == "" {
		out.AuthorName = DefaultAuthorName
	}
	if strings.TrimSpace(out.AuthorEmail) == "" {
		out.AuthorEmail = DefaultAuthorEmail
	}
	if out.HeartbeatInterval == 0 {
		out.HeartbeatInterval = DefaultHeartbeatInterval
	}
	if out.JobMaxTimeout == 0 {
		out.JobMaxTimeout = DefaultJobMaxTimeout
	}
	if out.TestTimeout == 0 {
		out.TestTimeout = DefaultTestTimeout
	}
	if out.ConsumeBlock == 0 {
		out.ConsumeBlock = DefaultConsumeBlock
	}
	if out.CleanupTimeout == 0 {
		out.CleanupTimeout = DefaultCleanupTimeout
	}
	if out.MaxRetries == 0 {
		out.MaxRetries = DefaultMaxRetries
	}
	if out.MaxMatchRetries == 0 {
		out.MaxMatchRetries = DefaultMaxMatchRetries
	}
	if out.MaxParseRepairs == 0 {
		out.MaxParseRepairs = DefaultMaxParseRepairs
	}
	if out.MaxDiscoveryTurns == 0 {
		out.MaxDiscoveryTurns = DefaultMaxDiscoveryTurns
	}
	if out.MaxTotalTurns == 0 {
		out.MaxTotalTurns = DefaultMaxTotalTurns
	}
	if out.RepoMapTokenBudget == 0 {
		out.RepoMapTokenBudget = DefaultRepoMapTokenBudget
	}
	if out.MaxTestOutputBytes == 0 {
		out.MaxTestOutputBytes = DefaultMaxTestOutputBytes
	}
	if out.MaxCommentBytes == 0 {
		out.MaxCommentBytes = DefaultMaxCommentBytes
	}
	if out.MaxIssueContextByte == 0 {
		out.MaxIssueContextByte = DefaultMaxIssueContextBytes
	}

	switch {
	case out.HeartbeatInterval <= 0:
		return Config{}, fmt.Errorf("%w: heartbeat_interval must be > 0", ErrInvalidConfig)
	case out.JobMaxTimeout <= 0:
		return Config{}, fmt.Errorf("%w: job_max_timeout must be > 0", ErrInvalidConfig)
	case out.TestTimeout <= 0:
		return Config{}, fmt.Errorf("%w: test_timeout must be > 0", ErrInvalidConfig)
	case out.ConsumeBlock < 0:
		return Config{}, fmt.Errorf("%w: consume_block must be >= 0", ErrInvalidConfig)
	case out.CleanupTimeout <= 0:
		return Config{}, fmt.Errorf("%w: cleanup_timeout must be > 0", ErrInvalidConfig)
	case out.MaxRetries < 0:
		return Config{}, fmt.Errorf("%w: max_retries must be >= 0", ErrInvalidConfig)
	case out.MaxMatchRetries < 0:
		return Config{}, fmt.Errorf("%w: max_match_retries must be >= 0", ErrInvalidConfig)
	case out.MaxParseRepairs < 0:
		return Config{}, fmt.Errorf("%w: max_parse_repairs must be >= 0", ErrInvalidConfig)
	case out.MaxDiscoveryTurns <= 0:
		return Config{}, fmt.Errorf("%w: max_discovery_turns must be > 0", ErrInvalidConfig)
	case out.MaxTotalTurns <= 0:
		return Config{}, fmt.Errorf("%w: max_total_turns must be > 0", ErrInvalidConfig)
	case out.RepoMapTokenBudget <= 0 || out.RepoMapTokenBudget > ast.HardTokenCeiling:
		return Config{}, fmt.Errorf("%w: repo_map_token_budget must be between 1 and %d", ErrInvalidConfig, ast.HardTokenCeiling)
	case out.MaxTestOutputBytes <= 0:
		return Config{}, fmt.Errorf("%w: max_test_output_bytes must be > 0", ErrInvalidConfig)
	case out.MaxCommentBytes <= 0:
		return Config{}, fmt.Errorf("%w: max_comment_bytes must be > 0", ErrInvalidConfig)
	case out.MaxIssueContextByte <= 0:
		return Config{}, fmt.Errorf("%w: max_issue_context_bytes must be > 0", ErrInvalidConfig)
	}
	if _, err := validateBaseURL(out.GitHubWebBaseURL); err != nil {
		return Config{}, fmt.Errorf("%w: github_web_base_url: %w", ErrInvalidConfig, err)
	}
	return out, nil
}

// GitWorkspace represents an isolated host-side repository checkout owned by a job.
type GitWorkspace interface {
	WorkTreePath() string
	Close() error
}

// WorkspaceManager defines the consumer-side host Git contract required by Runner,
// decoupling unit tests from live git clone subprocesses while wrapping
// hostgit.WorkspaceManager in production via WrapHostGit.
type WorkspaceManager interface {
	Clone(ctx context.Context, req hostgit.CloneRequest) (GitWorkspace, error)
	CheckPatch(ctx context.Context, ws GitWorkspace, diff []byte) error
	ApplyAndCommit(ctx context.Context, ws GitWorkspace, req hostgit.CommitRequest) (string, error)
	Push(ctx context.Context, ws GitWorkspace, req hostgit.PushRequest) error
}

type hostGitAdapter struct {
	mgr hostgit.WorkspaceManager
}

// WrapHostGit adapts a production hostgit.WorkspaceManager to agent.WorkspaceManager.
func WrapHostGit(mgr hostgit.WorkspaceManager) WorkspaceManager {
	if mgr == nil {
		return nil
	}
	return &hostGitAdapter{mgr: mgr}
}

func (a *hostGitAdapter) Clone(ctx context.Context, req hostgit.CloneRequest) (GitWorkspace, error) {
	return a.mgr.Clone(ctx, req)
}

func (a *hostGitAdapter) CheckPatch(ctx context.Context, ws GitWorkspace, diff []byte) error {
	hw, ok := ws.(*hostgit.Workspace)
	if !ok {
		return fmt.Errorf("%w: unexpected workspace type %T", ErrInvalidInput, ws)
	}
	return a.mgr.CheckPatch(ctx, hw, diff)
}

func (a *hostGitAdapter) ApplyAndCommit(ctx context.Context, ws GitWorkspace, req hostgit.CommitRequest) (string, error) {
	hw, ok := ws.(*hostgit.Workspace)
	if !ok {
		return "", fmt.Errorf("%w: unexpected workspace type %T", ErrInvalidInput, ws)
	}
	return a.mgr.ApplyAndCommit(ctx, hw, req)
}

func (a *hostGitAdapter) Push(ctx context.Context, ws GitWorkspace, req hostgit.PushRequest) error {
	hw, ok := ws.(*hostgit.Workspace)
	if !ok {
		return fmt.Errorf("%w: unexpected workspace type %T", ErrInvalidInput, ws)
	}
	return a.mgr.Push(ctx, hw, req)
}

// Dependencies injects all Phase 1–2 collaborators into agent.Runner.
type Dependencies struct {
	Store     store.JobExecutionStore
	Queue     queue.Consumer
	Git       WorkspaceManager
	Sandbox   sandbox.SandboxManager
	AST       ast.ASTIndexer
	LLM       llm.LLMClient
	GitHub    GitHubClient
	Telemetry TelemetryPublisher
	Logger    *slog.Logger
	Clock     func() time.Time
	GitBinary string
}

// JobOutcome summarizes the result of a single job execution for callers and tests.
type JobOutcome struct {
	JobID          uuid.UUID
	Skipped        bool
	FinalStatus    store.JobStatus
	PRURL          string
	Branch         string
	CommitSHA      string
	ErrorCode      string
	ErrorMessage   string
	DiscoveryTurns int
	PatchTurns     int
	TestRuns       int
	ParseRepairs   int
}
