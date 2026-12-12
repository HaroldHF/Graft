package hostgit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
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

var (
	gitShortAliasPattern     = regexp.MustCompile(`(?i)^git~[0-9]+$`)
	indexSymlinkPattern      = regexp.MustCompile(`^index [0-9a-fA-F]+\.\.[0-9a-fA-F]+ 120000$`)
	hunkHeaderPattern        = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@`)
	binaryPatchHeaderPattern = regexp.MustCompile(`^(?:literal|delta) [0-9]+$`)
	binaryPatchDataPattern   = regexp.MustCompile("^[A-Za-z][0-9A-Za-z!#$%&()*+\\-;<=>?@^_`{|}~]+$")
)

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

func validateWorkspaceAndDiff(ctx context.Context, ws *Workspace, diff []byte) error {
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ErrInvalidInput)
	}
	if ws == nil {
		return fmt.Errorf("%w: workspace is required", ErrInvalidInput)
	}
	if ws.isClosed() {
		return ErrWorkspaceClosed
	}
	if len(diff) == 0 {
		return fmt.Errorf("%w: diff is required", ErrInvalidInput)
	}
	if len(diff) > MaxDiffBytes {
		return fmt.Errorf("%w: %d bytes exceeds limit of %d bytes", ErrDiffTooLarge, len(diff), MaxDiffBytes)
	}
	return validateDiffSafety(diff)
}

// validateDiffSafety parses unified diffs with exact hunk line tracking and
// fails closed on Git symlink mode 120000, restricted .git paths, absolute
// paths, C-quoted escapes, .. traversal, or malformed/truncated hunks (T-05, FR-10).
func validateDiffSafety(diff []byte) error {
	scanner := bufio.NewScanner(bytes.NewReader(diff))
	scanner.Buffer(make([]byte, 0, 64*1024), MaxDiffBytes+1024)

	var oldRemain, newRemain int
	var inBinaryPatch bool

	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")

		if inBinaryPatch {
			if line == "" || binaryPatchHeaderPattern.MatchString(line) || binaryPatchDataPattern.MatchString(line) {
				continue
			}
			inBinaryPatch = false
		}

		if oldRemain > 0 || newRemain > 0 {
			switch {
			case line == "" || strings.HasPrefix(line, " "):
				if oldRemain == 0 || newRemain == 0 {
					return fmt.Errorf("%w: unexpected context line in diff hunk", ErrInvalidInput)
				}
				oldRemain--
				newRemain--
			case strings.HasPrefix(line, "-"):
				if oldRemain == 0 {
					return fmt.Errorf("%w: unexpected deletion line in diff hunk", ErrInvalidInput)
				}
				oldRemain--
			case strings.HasPrefix(line, "+"):
				if newRemain == 0 {
					return fmt.Errorf("%w: unexpected addition line in diff hunk", ErrInvalidInput)
				}
				newRemain--
			case strings.HasPrefix(line, `\ `):
				// "\ No newline at end of file" consumes 0 lines from both sides.
			default:
				return fmt.Errorf("%w: unexpected line prefix inside diff hunk", ErrInvalidInput)
			}
			continue
		}

		// Header state (outside hunks): match exact column-0 diff headers.
		switch {
		case strings.HasPrefix(line, "@@ "):
			o, n, err := parseHunkCounts(line)
			if err != nil {
				return err
			}
			oldRemain = o
			newRemain = n

		case line == "GIT binary patch":
			inBinaryPatch = true

		case line == "new file mode 120000" ||
			line == "old mode 120000" ||
			line == "new mode 120000" ||
			line == "deleted file mode 120000" ||
			indexSymlinkPattern.MatchString(line):
			return fmt.Errorf("%w: git symlink mode 120000 is forbidden", ErrInvalidInput)

		case strings.HasPrefix(line, "diff --git "):
			if err := validateDiffGitHeader(strings.TrimPrefix(line, "diff --git ")); err != nil {
				return err
			}
		case strings.HasPrefix(line, "--- "):
			if err := validateDiffHeaderPath(strings.TrimPrefix(line, "--- "), "a/"); err != nil {
				return err
			}
		case strings.HasPrefix(line, "+++ "):
			if err := validateDiffHeaderPath(strings.TrimPrefix(line, "+++ "), "b/"); err != nil {
				return err
			}
		case strings.HasPrefix(line, "rename from "):
			if err := validateDiffHeaderPath(strings.TrimPrefix(line, "rename from "), ""); err != nil {
				return err
			}
		case strings.HasPrefix(line, "rename to "):
			if err := validateDiffHeaderPath(strings.TrimPrefix(line, "rename to "), ""); err != nil {
				return err
			}
		case strings.HasPrefix(line, "copy from "):
			if err := validateDiffHeaderPath(strings.TrimPrefix(line, "copy from "), ""); err != nil {
				return err
			}
		case strings.HasPrefix(line, "copy to "):
			if err := validateDiffHeaderPath(strings.TrimPrefix(line, "copy to "), ""); err != nil {
				return err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("%w: scan diff: %w", ErrInvalidInput, err)
	}
	if oldRemain > 0 || newRemain > 0 {
		return fmt.Errorf("%w: truncated diff hunk at EOF", ErrInvalidInput)
	}
	return nil
}

func parseHunkCounts(line string) (int, int, error) {
	m := hunkHeaderPattern.FindStringSubmatch(line)
	if m == nil {
		return 0, 0, fmt.Errorf("%w: malformed diff hunk header", ErrInvalidInput)
	}
	oldCount := 1
	if m[2] != "" {
		v, err := strconv.Atoi(m[2])
		if err != nil || v < 0 {
			return 0, 0, fmt.Errorf("%w: invalid old hunk line count", ErrInvalidInput)
		}
		oldCount = v
	}
	newCount := 1
	if m[4] != "" {
		v, err := strconv.Atoi(m[4])
		if err != nil || v < 0 {
			return 0, 0, fmt.Errorf("%w: invalid new hunk line count", ErrInvalidInput)
		}
		newCount = v
	}
	return oldCount, newCount, nil
}

func validateDiffGitHeader(rest string) error {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return fmt.Errorf("%w: empty diff --git header", ErrInvalidInput)
	}
	if strings.ContainsRune(rest, '"') {
		if strings.ContainsRune(rest, '\\') {
			return fmt.Errorf("%w: quoted diff --git header contains forbidden escape sequence", ErrInvalidInput)
		}
		paths, err := parseQuotedDiffGitPaths(rest)
		if err != nil {
			return err
		}
		if err := validateDiffHeaderPath(paths[0], "a/"); err != nil {
			return err
		}
		return validateDiffHeaderPath(paths[1], "b/")
	}

	if !strings.HasPrefix(rest, "a/") {
		return fmt.Errorf("%w: diff --git header must start with a/", ErrInvalidInput)
	}
	const sep = " b/"
	if !strings.Contains(rest, sep) {
		return fmt.Errorf("%w: diff --git header missing b/ path", ErrInvalidInput)
	}
	// Validate every candidate " b/" split so paths containing " b/" cannot
	// smuggle a restricted path in any interpretation.
	offset := 0
	for {
		idx := strings.Index(rest[offset:], sep)
		if idx < 0 {
			break
		}
		splitAt := offset + idx
		left := rest[:splitAt]
		right := rest[splitAt+1:] // keeps leading "b/"
		if err := validateDiffHeaderPath(left, "a/"); err != nil {
			return err
		}
		if err := validateDiffHeaderPath(right, "b/"); err != nil {
			return err
		}
		offset = splitAt + len(sep)
	}
	return nil
}

func parseQuotedDiffGitPaths(rest string) ([2]string, error) {
	var out [2]string
	count := 0
	i := 0
	for i < len(rest) {
		for i < len(rest) && rest[i] == ' ' {
			i++
		}
		if i >= len(rest) {
			break
		}
		if count >= 2 {
			return out, fmt.Errorf("%w: diff --git header has more than two paths", ErrInvalidInput)
		}
		if rest[i] == '"' {
			end := strings.IndexByte(rest[i+1:], '"')
			if end < 0 {
				return out, fmt.Errorf("%w: unclosed quote in diff --git header", ErrInvalidInput)
			}
			out[count] = rest[i : i+1+end+1]
			i = i + 1 + end + 1
			if i < len(rest) && rest[i] != ' ' {
				return out, fmt.Errorf("%w: malformed quoted diff --git header", ErrInvalidInput)
			}
		} else {
			start := i
			for i < len(rest) && rest[i] != ' ' {
				if rest[i] == '"' {
					return out, fmt.Errorf("%w: unexpected quote in diff --git header", ErrInvalidInput)
				}
				i++
			}
			out[count] = rest[start:i]
		}
		count++
	}
	if count != 2 {
		return out, fmt.Errorf("%w: diff --git header must contain exactly two paths", ErrInvalidInput)
	}
	return out, nil
}

func validateDiffHeaderPath(raw, stripPrefix string) error {
	p := strings.TrimSpace(raw)
	if idx := strings.IndexByte(p, '\t'); idx >= 0 {
		p = p[:idx]
	}
	if strings.HasPrefix(p, `"`) {
		if strings.ContainsRune(p, '\\') {
			return fmt.Errorf("%w: quoted diff path %q contains forbidden escape sequence", ErrInvalidInput, p)
		}
		p = strings.Trim(p, `"`)
	}
	if p == "" || p == "/dev/null" {
		return nil
	}
	if stripPrefix != "" && strings.HasPrefix(p, stripPrefix) {
		p = strings.TrimPrefix(p, stripPrefix)
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) || hasWindowsDrivePrefix(p) {
		return fmt.Errorf("%w: diff path %q must be relative", ErrInvalidInput, p)
	}
	norm := strings.ReplaceAll(p, `\`, "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return fmt.Errorf("%w: diff path %q contains path traversal", ErrInvalidInput, p)
		}
		trimmed := strings.TrimRight(seg, ". ")
		if strings.EqualFold(trimmed, ".git") || gitShortAliasPattern.MatchString(trimmed) {
			return fmt.Errorf("%w: diff path %q targets restricted .git path", ErrInvalidInput, p)
		}
	}
	cleaned := path.Clean(norm)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("%w: diff path %q escapes repository root", ErrInvalidInput, p)
	}
	return nil
}

func hasWindowsDrivePrefix(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	c := p[0]
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func validateRepoURL(raw string, allowLocal bool) (string, error) {
	if raw == "" {
		return "", errors.New("must not be empty")
	}
	if strings.HasPrefix(raw, "-") {
		return "", errors.New("must not start with '-'")
	}
	if hasControlChars(raw) {
		return "", errors.New("must not contain control characters")
	}

	if allowLocal && !strings.Contains(raw, "://") {
		if strings.HasPrefix(strings.ToLower(raw), "ext::") {
			return "", errors.New("ext:: transport is not allowed")
		}
		// Reject SCP-style remote syntax (e.g. git@host:repo or host:repo),
		// while permitting Windows drive paths like C:\repo or C:/repo.
		if colonIdx := strings.IndexByte(raw, ':'); colonIdx >= 0 && !hasWindowsDrivePrefix(raw) {
			return "", errors.New("scp-style remote syntax is not allowed")
		}
		return "", nil
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("must be a valid URL")
	}
	if u.Opaque != "" {
		return "", errors.New("opaque URLs are not allowed")
	}
	if u.User != nil {
		return "", errors.New("embedded credentials are not allowed")
	}
	if u.RawQuery != "" {
		return "", errors.New("query strings are not allowed")
	}
	if u.Fragment != "" {
		return "", errors.New("fragments are not allowed")
	}

	scheme := strings.ToLower(u.Scheme)
	if allowLocal && scheme == "file" {
		return "", nil
	}
	if scheme != "https" || u.Hostname() == "" {
		return "", errors.New("must use https:// scheme with a non-empty host")
	}
	if strings.ContainsAny(u.Host, "*? \t") || strings.HasSuffix(u.Host, ":") {
		return "", errors.New("invalid host")
	}
	if port := u.Port(); port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return "", errors.New("invalid port")
		}
	}

	return fmt.Sprintf("%s://%s/", scheme, strings.ToLower(u.Host)), nil
}

func validateGitRef(ref string) error {
	if ref == "" {
		return errors.New("must not be empty")
	}
	if ref == "@" {
		return errors.New("invalid ref '@'")
	}
	if strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") {
		return errors.New("invalid ref prefix or suffix")
	}
	if hasControlChars(ref) {
		return errors.New("must not contain control characters")
	}
	if strings.Contains(ref, "..") || strings.Contains(ref, "//") || strings.Contains(ref, "@{") || strings.ContainsAny(ref, " \t~^:?*[\\") {
		return errors.New("contains forbidden git ref characters")
	}
	for _, seg := range strings.Split(ref, "/") {
		if strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return errors.New("invalid ref path segment")
		}
	}
	return nil
}

func validateAuthor(name, email string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("name must not be empty")
	}
	if strings.TrimSpace(email) == "" {
		return errors.New("email must not be empty")
	}
	if strings.HasPrefix(name, "-") || strings.HasPrefix(email, "-") {
		return errors.New("must not start with '-'")
	}
	if hasControlChars(name) || hasControlChars(email) {
		return errors.New("must not contain control characters")
	}
	if strings.ContainsAny(name, "<>") || strings.ContainsAny(email, "<> \t") {
		return errors.New("contains invalid characters")
	}
	return nil
}

func validateCommitMessage(msg string) error {
	if strings.TrimSpace(msg) == "" {
		return errors.New("must not be empty")
	}
	if strings.ContainsRune(msg, '\x00') {
		return errors.New("must not contain NUL bytes")
	}
	return nil
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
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
