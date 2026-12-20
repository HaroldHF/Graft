package hostgit

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/HaroldHF/Graft/internal/githubauth"
)

const (
	defaultCloneDepth  = 1
	maxGitCaptureBytes = 256 * 1024 // 256 KiB cap on host git stdout/stderr buffers.
)

// hardenedGitFlags are prepended to every host git invocation to disable
// repository-controlled hooks, fsmonitor, CRLF mangling, submodules,
// credential helpers, and non-HTTPS protocols (ADR-002, T-02, T-03).
var hardenedGitFlags = []string{
	"-c", "core.autocrlf=false",
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.fsmonitor=false",
	"-c", "submodule.recurse=false",
	"-c", "credential.helper=",
	"-c", "protocol.allow=never",
	"-c", "protocol.https.allow=always",
}

// Option configures a hostgit Manager.
type Option func(*Manager)

// WithTokenManager configures the GitHub App Installation Access Token manager
// used for authenticated clone and push operations (ADR-005).
func WithTokenManager(tm githubauth.TokenManager) Option {
	return func(m *Manager) {
		m.tokens = tm
	}
}

// WithBaseDir sets the parent directory under which ephemeral workspace roots
// are created. Defaults to os.TempDir().
func WithBaseDir(dir string) Option {
	return func(m *Manager) {
		m.baseDir = dir
	}
}

// WithGitBinary overrides the git executable path. Defaults to "git".
func WithGitBinary(path string) Option {
	return func(m *Manager) {
		m.gitBin = path
	}
}

// WithAllowLocalRepos permits cloning and pushing against local filesystem
// paths and file:// URLs. Intended strictly for tests; production defaults
// enforce HTTPS-only remote URLs.
func WithAllowLocalRepos() Option {
	return func(m *Manager) {
		m.allowLocalRepos = true
	}
}

// Manager implements WorkspaceManager using hardened host-side git subprocesses.
type Manager struct {
	tokens          githubauth.TokenManager
	baseDir         string
	gitBin          string
	allowLocalRepos bool
}

// NewManager constructs a hostgit Manager with optional configuration.
func NewManager(opts ...Option) *Manager {
	m := &Manager{
		gitBin: "git",
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

// Clone clones req.RepoURL into an ephemeral workspace with physical .git/
// separation. The <worktree>/.git pointer file is removed immediately after
// clone so the working tree contains zero .git entries.
func (m *Manager) Clone(ctx context.Context, req CloneRequest) (*Workspace, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: context is required", ErrInvalidInput)
	}
	authScope, err := validateRepoURL(req.RepoURL, m.allowLocalRepos)
	if err != nil {
		return nil, fmt.Errorf("%w: repo_url: %w", ErrInvalidInput, err)
	}
	if req.Ref != "" {
		if err := validateGitRef(req.Ref); err != nil {
			return nil, fmt.Errorf("%w: ref: %w", ErrInvalidInput, err)
		}
	}
	if req.Depth < 0 {
		return nil, fmt.Errorf("%w: depth must be >= 0", ErrInvalidInput)
	}
	depth := req.Depth
	if depth == 0 {
		depth = defaultCloneDepth
	}
	if req.InstallationID < 0 {
		return nil, fmt.Errorf("%w: installation_id must be >= 0", ErrInvalidInput)
	}

	rootDir, err := os.MkdirTemp(m.baseDir, "graft-ws-*")
	if err != nil {
		return nil, fmt.Errorf("create workspace root: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = removeAllWritable(rootDir)
		}
	}()

	gitDir := filepath.Join(rootDir, "gitdir")
	workTree := filepath.Join(rootDir, "worktree")
	homeDir := filepath.Join(rootDir, "home")
	if err := os.Mkdir(homeDir, 0o700); err != nil {
		return nil, fmt.Errorf("create isolated home: %w", err)
	}

	args := make([]string, 0, 12)
	args = append(args, "clone", "--no-checkout", "--separate-git-dir="+gitDir, "--depth", strconv.Itoa(depth))
	if req.Ref != "" {
		args = append(args, "--branch", req.Ref, "--single-branch")
	}
	args = append(args, "--", req.RepoURL, workTree)

	// Clean any partial gitdir/worktree before each attempt (important on 401 retry).
	prepareClone := func() error {
		if err := removeAllWritable(gitDir); err != nil {
			return fmt.Errorf("reset partial gitdir: %w", err)
		}
		if err := removeAllWritable(workTree); err != nil {
			return fmt.Errorf("reset partial worktree: %w", err)
		}
		return nil
	}

	if err := m.runAuthGit(ctx, req.InstallationID, authScope, homeDir, "git clone", args, prepareClone); err != nil {
		return nil, err
	}

	// Remove the .git pointer file created by --separate-git-dir so worktree
	// contains zero .git entries before checkout or sandbox transfer.
	dotGitPointer := filepath.Join(workTree, ".git")
	if err := os.Remove(dotGitPointer); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove worktree .git pointer: %w", err)
	}

	// Only checkout HEAD when the cloned repository has at least one commit
	// (avoids failing opaquely on empty remote repositories with unborn HEAD).
	verifyArgs := []string{
		"--git-dir=" + gitDir,
		"rev-parse", "--verify", "--quiet", "HEAD",
	}
	if _, err := m.runGit(ctx, "", homeDir, "", "", nil, "git rev-parse HEAD", verifyArgs); err == nil {
		checkoutArgs := []string{
			"--git-dir=" + gitDir,
			"--work-tree=" + workTree,
			"checkout", "--force", "HEAD", "--",
		}
		if _, err := m.runGit(ctx, workTree, homeDir, "", "", nil, "git checkout", checkoutArgs); err != nil {
			return nil, err
		}
	} else if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}

	cleanup = false
	return &Workspace{
		rootDir:  rootDir,
		gitDir:   gitDir,
		workTree: workTree,
		homeDir:  homeDir,
		repoURL:  req.RepoURL,
	}, nil
}

// CheckPatch validates that diff applies cleanly to ws without modifying files.
func (m *Manager) CheckPatch(ctx context.Context, ws *Workspace, diff []byte) error {
	if err := validateWorkspaceAndDiff(ctx, ws, diff); err != nil {
		return err
	}

	args := []string{
		"--git-dir=" + ws.gitDir,
		"--work-tree=" + ws.workTree,
		"apply", "--check", "--whitespace=nowarn", "-",
	}
	if _, err := m.runGit(ctx, ws.workTree, ws.homeDir, "", "", diff, "git apply --check", args); err != nil {
		if ctx.Err() != nil {
			return err
		}
		return fmt.Errorf("%w: %w", ErrPatchFailed, err)
	}
	return nil
}

// ApplyAndCommit checks out req.Branch, applies req.Diff to the index and
// working tree, commits the result, and returns the new HEAD commit SHA.
func (m *Manager) ApplyAndCommit(ctx context.Context, ws *Workspace, req CommitRequest) (string, error) {
	if err := validateWorkspaceAndDiff(ctx, ws, req.Diff); err != nil {
		return "", err
	}
	if err := validateGitRef(req.Branch); err != nil {
		return "", fmt.Errorf("%w: branch: %w", ErrInvalidInput, err)
	}
	if err := validateCommitMessage(req.Message); err != nil {
		return "", fmt.Errorf("%w: message: %w", ErrInvalidInput, err)
	}
	if err := validateAuthor(req.AuthorName, req.AuthorEmail); err != nil {
		return "", fmt.Errorf("%w: author: %w", ErrInvalidInput, err)
	}

	baseArgs := []string{
		"--git-dir=" + ws.gitDir,
		"--work-tree=" + ws.workTree,
	}

	checkoutArgs := append(append([]string{}, baseArgs...), "checkout", "-B", req.Branch, "--")
	if _, err := m.runGit(ctx, ws.workTree, ws.homeDir, "", "", nil, "git checkout", checkoutArgs); err != nil {
		return "", err
	}

	applyArgs := append(append([]string{}, baseArgs...), "apply", "--index", "--whitespace=nowarn", "-")
	if _, err := m.runGit(ctx, ws.workTree, ws.homeDir, "", "", req.Diff, "git apply", applyArgs); err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return "", fmt.Errorf("%w: %w", ErrPatchFailed, err)
	}

	commitArgs := append(append([]string{}, baseArgs...),
		"-c", "user.name="+req.AuthorName,
		"-c", "user.email="+req.AuthorEmail,
		"commit", "--no-gpg-sign", "--file=-",
	)
	if _, err := m.runGit(ctx, ws.workTree, ws.homeDir, "", "", []byte(req.Message), "git commit", commitArgs); err != nil {
		return "", err
	}

	revArgs := append(append([]string{}, baseArgs...), "rev-parse", "HEAD")
	out, err := m.runGit(ctx, ws.workTree, ws.homeDir, "", "", nil, "git rev-parse", revArgs)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// Push pushes req.Branch to the remote repository using ephemeral token
// injection via GIT_CONFIG_* environment variables.
func (m *Manager) Push(ctx context.Context, ws *Workspace, req PushRequest) error {
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ErrInvalidInput)
	}
	if ws == nil {
		return fmt.Errorf("%w: workspace is required", ErrInvalidInput)
	}
	if ws.isClosed() {
		return ErrWorkspaceClosed
	}
	if err := validateGitRef(req.Branch); err != nil {
		return fmt.Errorf("%w: branch: %w", ErrInvalidInput, err)
	}
	if req.InstallationID < 0 {
		return fmt.Errorf("%w: installation_id must be >= 0", ErrInvalidInput)
	}

	repoURL := req.RepoURL
	if repoURL == "" {
		repoURL = ws.repoURL
	}
	authScope, err := validateRepoURL(repoURL, m.allowLocalRepos)
	if err != nil {
		return fmt.Errorf("%w: repo_url: %w", ErrInvalidInput, err)
	}

	args := []string{
		"--git-dir=" + ws.gitDir,
		"--work-tree=" + ws.workTree,
		"push",
	}
	if req.Force {
		args = append(args, "--force")
	}
	refspec := "refs/heads/" + req.Branch + ":refs/heads/" + req.Branch
	args = append(args, "--", repoURL, refspec)

	return m.runAuthGit(ctx, req.InstallationID, authScope, ws.homeDir, "git push", args, nil)
}

func (m *Manager) runAuthGit(
	ctx context.Context,
	installationID int64,
	authScope string,
	homeDir string,
	op string,
	args []string,
	beforeAttempt func() error,
) error {
	if installationID > 0 {
		if m.tokens == nil {
			return fmt.Errorf("%w: token manager is required when installation_id > 0", ErrInvalidInput)
		}
		return githubauth.DoWithRetry(ctx, m.tokens, installationID, func(retryCtx context.Context, token string) error {
			if beforeAttempt != nil {
				if err := beforeAttempt(); err != nil {
					return err
				}
			}
			_, err := m.runGit(retryCtx, "", homeDir, authScope, token, nil, op, args)
			return err
		})
	}
	if beforeAttempt != nil {
		if err := beforeAttempt(); err != nil {
			return err
		}
	}
	_, err := m.runGit(ctx, "", homeDir, "", "", nil, op, args)
	return err
}

func (m *Manager) runGit(
	ctx context.Context,
	workDir string,
	homeDir string,
	authScope string,
	token string,
	stdin []byte,
	op string,
	args []string,
) (string, error) {
	if token != "" && strings.ContainsAny(token, "\r\n\x00") {
		return "", fmt.Errorf("%w: token contains control characters", ErrInvalidInput)
	}

	fullArgs := make([]string, 0, len(hardenedGitFlags)+2+len(args))
	fullArgs = append(fullArgs, hardenedGitFlags...)
	if m.allowLocalRepos {
		fullArgs = append(fullArgs, "-c", "protocol.file.allow=always")
	}
	fullArgs = append(fullArgs, args...)

	//nolint:gosec // G204: git binary and hardened flags are controlled; all user inputs are validated and separated with --.
	cmd := exec.CommandContext(ctx, m.gitBin, fullArgs...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	env, secrets := buildGitEnv(homeDir, authScope, token)
	cmd.Env = env
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}

	stdout := &limitedBuffer{limit: maxGitCaptureBytes}
	stderr := &limitedBuffer{limit: maxGitCaptureBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		combined := stderr.String()
		if combined == "" {
			combined = stdout.String()
		}
		return "", classifyGitErr(ctx, op, err, combined, secrets...)
	}
	return stdout.String(), nil
}

// buildGitEnv constructs a strictly allowlisted environment for host git
// subprocesses so worker secrets (DB DSN, Redis password, LLM keys, PEM paths)
// are never inherited from os.Environ() (T-03).
func buildGitEnv(homeDir, authScope, token string) ([]string, []string) {
	env := make([]string, 0, 12)

	// Allowlist only minimal OS variables required to locate and execute git.
	allowKeys := []string{"PATH"}
	if runtime.GOOS == "windows" {
		allowKeys = append(allowKeys, "SYSTEMROOT", "COMSPEC", "TEMP", "TMP")
	}
	for _, k := range allowKeys {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			env = append(env, k+"="+v)
		}
	}

	env = append(env,
		"HOME="+homeDir,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
	)

	var secrets []string
	if token != "" && authScope != "" {
		encoded := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		header := "Authorization: Basic " + encoded
		env = append(env,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http."+authScope+".extraHeader",
			"GIT_CONFIG_VALUE_0="+header,
		)
		secrets = append(secrets, token, encoded, header)
	}
	return env, secrets
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.limit {
		remain := b.limit - b.buf.Len()
		if len(p) <= remain {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:remain])
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}
