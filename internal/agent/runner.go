package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/HaroldHF/Graft/internal/hostgit"
	"github.com/HaroldHF/Graft/internal/queue"
	"github.com/HaroldHF/Graft/internal/sandbox"
	"github.com/HaroldHF/Graft/internal/store"
)

const (
	consumeBatchSize     = int64(1)
	consumeRetryBackoff  = 500 * time.Millisecond
	maxConsumeBackoff    = 5 * time.Second
	maxAuditPayloadBytes = 4096
)

// Runner consumes jobs from Redis Streams and orchestrates the full Phase 1–2
// worker lifecycle with transactional state persistence, heartbeats, isolated
// sandbox execution, post-test diff re-validation, and GitHub PR creation.
type Runner struct {
	cfg    Config
	deps   Dependencies
	logger *slog.Logger
	now    func() time.Time
}

// NewRunner validates cfg and deps and constructs an agent Runner.
func NewRunner(cfg Config, deps Dependencies) (*Runner, error) {
	resolved, err := cfg.withDefaultsAndValidate()
	if err != nil {
		return nil, err
	}

	var missing []string
	if deps.Store == nil {
		missing = append(missing, "store")
	}
	if deps.Git == nil {
		missing = append(missing, "hostgit workspace manager")
	}
	if deps.Sandbox == nil {
		missing = append(missing, "sandbox manager")
	}
	if deps.AST == nil {
		missing = append(missing, "AST indexer")
	}
	if deps.LLM == nil {
		missing = append(missing, "LLM client")
	}
	if deps.GitHub == nil {
		missing = append(missing, "GitHub client")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%w: missing required dependencies: %s", ErrInvalidConfig, strings.Join(missing, ", "))
	}

	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}

	return &Runner{
		cfg:    resolved,
		deps:   deps,
		logger: logger,
		now:    clock,
	}, nil
}

// Run ensures the Redis Stream consumer group exists and continuously consumes
// and executes jobs until ctx is canceled.
func (r *Runner) Run(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ErrInvalidInput)
	}
	if r.deps.Queue == nil {
		return fmt.Errorf("%w: queue consumer is required to run worker loop", ErrInvalidConfig)
	}
	if err := r.deps.Queue.EnsureGroup(ctx); err != nil {
		return fmt.Errorf("ensure queue consumer group: %w", err)
	}

	r.logger.InfoContext(ctx, "agent runner started",
		"consumer", r.cfg.ConsumerName,
		"config", r.cfg,
	)

	backoff := consumeRetryBackoff
	for {
		select {
		case <-ctx.Done():
			r.logger.InfoContext(context.WithoutCancel(ctx), "agent runner stopping due to context cancellation")
			return nil
		default:
		}

		deliveries, err := r.deps.Queue.Consume(ctx, r.cfg.ConsumerName, consumeBatchSize, r.cfg.ConsumeBlock)
		if err != nil {
			if ctx.Err() != nil {
				//nolint:nilerr // Context cancellation during queue poll signals clean worker shutdown.
				return nil
			}
			batchErr, ok := errors.AsType[*queue.BatchDecodeError](err)
			if !ok {
				r.logger.WarnContext(ctx, "queue consume failed; backing off",
					"consumer", r.cfg.ConsumerName,
					"backoff", backoff,
					"err", err,
				)
				if !sleepContext(ctx, backoff) {
					return nil
				}
				backoff = min(backoff*2, maxConsumeBackoff)
				continue
			}
			r.ackPoisonDeliveries(ctx, batchErr)
		}

		backoff = consumeRetryBackoff
		for _, delivery := range deliveries {
			select {
			case <-ctx.Done():
				return nil
			default:
			}
			r.processDelivery(ctx, delivery)
		}
	}
}

func (r *Runner) ackPoisonDeliveries(ctx context.Context, batchErr *queue.BatchDecodeError) {
	poisonIDs := make([]string, 0, len(batchErr.Entries))
	for _, entry := range batchErr.Entries {
		r.logger.WarnContext(ctx, "acknowledging malformed queue delivery",
			"stream_id", entry.StreamID,
			"err", entry.Err,
		)
		if strings.TrimSpace(entry.StreamID) != "" {
			poisonIDs = append(poisonIDs, entry.StreamID)
		}
	}
	if len(poisonIDs) == 0 {
		return
	}
	ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultDBTransitionTimeout)
	defer cancel()
	if ackErr := r.deps.Queue.Ack(ackCtx, poisonIDs...); ackErr != nil {
		r.logger.WarnContext(ackCtx, "failed to ack malformed stream entries", "err", ackErr)
	}
}

func (r *Runner) processDelivery(ctx context.Context, delivery queue.Delivery) {
	outcome, err := r.ExecuteJob(ctx, delivery.Message)
	if err != nil {
		// On worker shutdown (parent ctx canceled while job was active), do NOT XACK
		// so the Control Plane stale-job reaper can recover/re-enqueue per FR-02.
		if ctx.Err() != nil && outcome.FinalStatus == "" {
			r.logger.WarnContext(context.WithoutCancel(ctx), "job interrupted by worker shutdown; leaving pending for reaper recovery",
				"job_id", delivery.Message.JobID,
				"stream_id", delivery.StreamID,
				"err", err,
			)
			return
		}
		r.logger.ErrorContext(ctx, "job execution finished with error",
			"job_id", delivery.Message.JobID,
			"stream_id", delivery.StreamID,
			"final_status", outcome.FinalStatus,
			"error_code", outcome.ErrorCode,
			"err", err,
		)
	}

	ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultDBTransitionTimeout)
	defer cancel()
	if ackErr := r.deps.Queue.Ack(ackCtx, delivery.StreamID); ackErr != nil {
		r.logger.WarnContext(ackCtx, "failed to ack processed Redis stream entry",
			"job_id", delivery.Message.JobID,
			"stream_id", delivery.StreamID,
			"err", ackErr,
		)
	}
}

// ExecuteJob runs the complete lifecycle for a single JobMessage from optimistic
// claim through provisioning, AST/MCP/LLM loop, sandbox testing, post-test diff
// re-validation, host Git push, and PR creation (or failure comment & teardown).
func (r *Runner) ExecuteJob(ctx context.Context, msg queue.JobMessage) (JobOutcome, error) {
	if ctx == nil {
		return JobOutcome{}, fmt.Errorf("%w: context is required", ErrInvalidInput)
	}
	cleanMsg, err := msg.Validate()
	if err != nil {
		return JobOutcome{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}

	outcome := JobOutcome{JobID: cleanMsg.JobID}

	// 1. Optimistically claim the job: QUEUED -> PROVISIONING (FR-02).
	expectedQueued := store.JobStatusQueued
	job, err := r.deps.Store.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:              cleanMsg.JobID,
		ExpectedFromStatus: &expectedQueued,
		ToStatus:           store.JobStatusProvisioning,
		EventType:          "job.claimed",
		Payload:            mustMarshalPayload(map[string]any{"consumer": r.cfg.ConsumerName}),
		Now:                r.now().UTC(),
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
			outcome.Skipped = true
			r.logger.InfoContext(ctx, "skipping job claim: already claimed, terminal, or missing",
				"job_id", cleanMsg.JobID,
				"err", err,
			)
			return outcome, nil
		}
		return outcome, fmt.Errorf("claim job %s: %w", cleanMsg.JobID, err)
	}

	currentPhase := store.JobStatusProvisioning
	r.emitTelemetry(ctx, job.ID, currentPhase, "job.claimed", "worker claimed job")

	// Load repository profile before starting timeout-bounded execution so we honor
	// per-repository max_job_timeout_sec when configured (FR-02).
	repo, err := r.deps.Store.GetRepositoryByID(ctx, job.RepositoryID)
	if err != nil {
		if ctx.Err() != nil {
			return outcome, ctx.Err()
		}
		return r.finalizeFailure(ctx, job, &repo, nil, currentPhase, newPhaseError(
			store.JobStatusProvisioning,
			ErrorCodeProvisioningFailed,
			fmt.Sprintf("load repository configuration: %v", err),
			err,
		), outcome)
	}

	maxTimeout := r.resolveJobTimeout(repo)
	jobCtx, cancelJob := context.WithTimeout(ctx, maxTimeout)
	defer cancelJob()

	// Start background heartbeat renewal (FR-02). If TouchJobHeartbeat reports
	// ErrJobNotActive (reaped externally), cancel jobCtx immediately to prevent
	// orphan sandbox work or PR creation.
	hbCtx, cancelHB := context.WithCancel(jobCtx)
	var hbLost sync.Once
	var lostOwnership bool
	var hbMu sync.Mutex
	var hbWG sync.WaitGroup
	hbWG.Go(func() {
		r.runHeartbeatLoop(hbCtx, job.ID, func() {
			hbLost.Do(func() {
				hbMu.Lock()
				lostOwnership = true
				hbMu.Unlock()
				cancelJob()
			})
		})
	})
	stopHeartbeat := func() {
		cancelHB()
		hbWG.Wait()
	}
	defer stopHeartbeat()

	// Guarantee unconditional teardown of both sandbox container and host clone
	// via an independent bounded cleanup context on every exit path (FR-05, ADR-002).
	var ws GitWorkspace
	var sbx sandbox.Sandbox
	defer func() {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), r.cfg.CleanupTimeout)
		defer cancelCleanup()

		if sbx != nil {
			if closeErr := sbx.Close(cleanupCtx); closeErr != nil {
				r.logger.WarnContext(cleanupCtx, "failed to force-remove sandbox container",
					"job_id", job.ID,
					"sandbox_id", sbx.ID(),
					"err", closeErr,
				)
			}
		}
		if ws != nil {
			if closeErr := ws.Close(); closeErr != nil {
				r.logger.WarnContext(cleanupCtx, "failed to remove host workspace",
					"job_id", job.ID,
					"err", closeErr,
				)
			}
		}
	}()

	// Validate repository execution settings fail-closed.
	sandboxImage := strings.TrimSpace(repo.SandboxImage)
	if sandboxImage == "" {
		sandboxImage = strings.TrimSpace(r.cfg.DefaultSandboxImage)
	}
	if sandboxImage == "" {
		return r.finalizeFailure(ctx, job, &repo, nil, currentPhase, newPhaseError(
			store.JobStatusProvisioning,
			ErrorCodeProvisioningFailed,
			"repository sandbox_image is empty and no default sandbox image is configured",
			ErrInvalidInput,
		), outcome)
	}
	if strings.TrimSpace(repo.TestCmd) == "" || strings.IndexByte(repo.TestCmd, 0) >= 0 {
		return r.finalizeFailure(ctx, job, &repo, nil, currentPhase, newPhaseError(
			store.JobStatusProvisioning,
			ErrorCodeProvisioningFailed,
			"repository test_cmd is invalid or empty",
			ErrInvalidInput,
		), outcome)
	}

	// Fetch untrusted trigger context from GitHub REST API exclusively on the Worker Host.
	var issueCtx *IssueContext
	var runCtx *WorkflowRunContext
	baseBranch := repo.DefaultBranch
	switch job.TriggerType {
	case store.TriggerIssueLabel:
		if job.IssueNumber == nil || *job.IssueNumber <= 0 {
			return r.finalizeFailure(ctx, job, &repo, nil, currentPhase, newPhaseError(
				store.JobStatusProvisioning, ErrorCodeProvisioningFailed, "missing issue_number for issue_label job", ErrInvalidInput,
			), outcome)
		}
		fetched, fetchErr := r.deps.GitHub.GetIssue(jobCtx, repo.FullName, repo.InstallationID, *job.IssueNumber)
		if fetchErr != nil {
			return r.handleJobError(ctx, jobCtx, job, &repo, nil, currentPhase, &hbMu, &lostOwnership, newPhaseError(
				store.JobStatusProvisioning, ErrorCodeProvisioningFailed, fmt.Sprintf("fetch GitHub issue #%d: %v", *job.IssueNumber, fetchErr), fetchErr,
			), outcome)
		}
		issueCtx = &fetched

	case store.TriggerWorkflowRun:
		if job.WorkflowRunID == nil || *job.WorkflowRunID <= 0 {
			return r.finalizeFailure(ctx, job, &repo, nil, currentPhase, newPhaseError(
				store.JobStatusProvisioning, ErrorCodeProvisioningFailed, "missing workflow_run_id for workflow_run job", ErrInvalidInput,
			), outcome)
		}
		fetched, fetchErr := r.deps.GitHub.GetWorkflowRun(jobCtx, repo.FullName, repo.InstallationID, *job.WorkflowRunID)
		if fetchErr != nil {
			return r.handleJobError(ctx, jobCtx, job, &repo, nil, currentPhase, &hbMu, &lostOwnership, newPhaseError(
				store.JobStatusProvisioning, ErrorCodeProvisioningFailed, fmt.Sprintf("fetch GitHub workflow run %d: %v", *job.WorkflowRunID, fetchErr), fetchErr,
			), outcome)
		}
		runCtx = &fetched
		if trimmed := strings.TrimSpace(fetched.HeadBranch); trimmed != "" {
			baseBranch = trimmed
		}
	}

	// Clone repository on the Worker Host with hardened flags and physically separated .git/ (FR-04).
	repoURL := fmt.Sprintf("%s/%s.git", r.cfg.GitHubWebBaseURL, repo.FullName)
	ws, err = r.deps.Git.Clone(jobCtx, hostgit.CloneRequest{
		RepoURL:        repoURL,
		Ref:            baseBranch,
		Depth:          1,
		InstallationID: repo.InstallationID,
	})
	if err != nil {
		return r.handleJobError(ctx, jobCtx, job, &repo, issueCtx, currentPhase, &hbMu, &lostOwnership, newPhaseError(
			store.JobStatusProvisioning, ErrorCodeProvisioningFailed, fmt.Sprintf("clone repository: %v", err), err,
		), outcome)
	}

	// Provision NetworkMode: "none" sandbox container (FR-05, ADR-002).
	sbx, err = r.deps.Sandbox.Create(jobCtx, sandbox.CreateRequest{
		JobID:     job.ID.String(),
		Image:     sandboxImage,
		SourceDir: ws.WorkTreePath(),
	})
	if err != nil {
		return r.handleJobError(ctx, jobCtx, job, &repo, issueCtx, currentPhase, &hbMu, &lostOwnership, newPhaseError(
			store.JobStatusProvisioning, ErrorCodeProvisioningFailed, fmt.Sprintf("provision offline sandbox: %v", err), err,
		), outcome)
	}

	// Transition PROVISIONING -> ANALYZING.
	lc := &loopContext{
		job:         job,
		repo:        repo,
		ws:          ws,
		sbx:         sbx,
		issue:       issueCtx,
		workflowRun: runCtx,
		phase:       &currentPhase,
	}
	if err := r.transitionPhase(jobCtx, lc, store.JobStatusAnalyzing, "job.analyzing_started", map[string]any{
		"sandbox_id":  sbx.ID(),
		"base_branch": baseBranch,
	}); err != nil {
		return r.handleJobError(ctx, jobCtx, job, &repo, issueCtx, currentPhase, &hbMu, &lostOwnership, err, outcome)
	}

	// Execute autonomous discovery -> patching -> testing -> post-test diff validation loop.
	res, loopErr := r.runAgentLoop(jobCtx, lc)
	outcome.DiscoveryTurns = res.stats.discoveryTurns
	outcome.PatchTurns = res.stats.patchTurns
	outcome.TestRuns = res.stats.testRuns
	outcome.ParseRepairs = res.stats.parseRepairs
	if loopErr != nil {
		return r.handleJobError(ctx, jobCtx, job, &repo, issueCtx, currentPhase, &hbMu, &lostOwnership, loopErr, outcome)
	}

	// Post-test diff passed security validation and host git apply --check.
	// Apply to clean host clone, commit on feature branch, push, and open PR (FR-10).
	branch := fmt.Sprintf("graft/job-%s", job.ID.String())
	prReq := buildPRContent(job, branch, repo.TestCmd, issueCtx, runCtx)
	prReq.Base = baseBranch

	commitSHA, err := r.deps.Git.ApplyAndCommit(jobCtx, ws, hostgit.CommitRequest{
		Diff:        res.diff,
		Branch:      branch,
		Message:     prReq.Title,
		AuthorName:  r.cfg.AuthorName,
		AuthorEmail: r.cfg.AuthorEmail,
	})
	if err != nil {
		return r.handleJobError(ctx, jobCtx, job, &repo, issueCtx, currentPhase, &hbMu, &lostOwnership, newPhaseError(
			store.JobStatusTesting, ErrorCodePRCreationFailed, fmt.Sprintf("apply and commit validated patch on host: %v", err), err,
		), outcome)
	}

	if err := r.deps.Git.Push(jobCtx, ws, hostgit.PushRequest{
		RepoURL:        repoURL,
		Branch:         branch,
		InstallationID: repo.InstallationID,
	}); err != nil {
		return r.handleJobError(ctx, jobCtx, job, &repo, issueCtx, currentPhase, &hbMu, &lostOwnership, newPhaseError(
			store.JobStatusTesting, ErrorCodePRCreationFailed, fmt.Sprintf("push branch %q: %v", branch, err), err,
		), outcome)
	}

	pr, err := r.deps.GitHub.CreatePullRequest(jobCtx, repo.FullName, repo.InstallationID, prReq)
	if err != nil {
		return r.handleJobError(ctx, jobCtx, job, &repo, issueCtx, currentPhase, &hbMu, &lostOwnership, newPhaseError(
			store.JobStatusTesting, ErrorCodePRCreationFailed, fmt.Sprintf("open GitHub pull request: %v", err), err,
		), outcome)
	}

	stopHeartbeat()

	transCtx, cancelTrans := context.WithTimeout(context.WithoutCancel(ctx), DefaultDBTransitionTimeout)
	defer cancelTrans()
	expectedFrom := currentPhase
	if _, err := r.deps.Store.TransitionJobStatus(transCtx, store.TransitionJobParams{
		JobID:              job.ID,
		ExpectedFromStatus: &expectedFrom,
		ToStatus:           store.JobStatusPROpened,
		EventType:          "job.pr_opened",
		PRURL:              pr.URL,
		Payload: mustMarshalPayload(map[string]any{
			"pr_url":     pr.URL,
			"pr_number":  pr.Number,
			"branch":     branch,
			"commit_sha": commitSHA,
		}),
		Now: r.now().UTC(),
	}); err != nil {
		return outcome, fmt.Errorf("transition job %s to PR_OPENED: %w", job.ID, err)
	}

	outcome.FinalStatus = store.JobStatusPROpened
	outcome.PRURL = pr.URL
	outcome.Branch = branch
	outcome.CommitSHA = commitSHA
	r.emitTelemetry(transCtx, job.ID, store.JobStatusPROpened, "job.pr_opened", pr.URL)
	return outcome, nil
}
