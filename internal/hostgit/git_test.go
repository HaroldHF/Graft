package hostgit

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/HaroldHF/Graft/internal/githubauth"
)

func TestValidateRepoURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		raw           string
		allowLocal    bool
		wantScope     string
		wantErrSubstr string
	}{
		{
			name:      "valid github https url",
			raw:       "https://github.com/HaroldHF/Graft.git",
			wantScope: "https://github.com/",
		},
		{
			name:      "valid https url with port",
			raw:       "https://git.example.com:8443/org/repo.git",
			wantScope: "https://git.example.com:8443/",
		},
		{
			name:          "empty url rejected",
			raw:           "",
			wantErrSubstr: "must not be empty",
		},
		{
			name:          "leading dash option injection rejected",
			raw:           "--upload-pack=sh",
			wantErrSubstr: "must not start with '-'",
		},
		{
			name:          "control char rejected",
			raw:           "https://github.com/org/repo\n.git",
			wantErrSubstr: "control characters",
		},
		{
			name:          "embedded userinfo rejected",
			raw:           "https://user:pass@github.com/org/repo.git",
			wantErrSubstr: "embedded credentials",
		},
		{
			name:          "http scheme rejected by default",
			raw:           "http://github.com/org/repo.git",
			wantErrSubstr: "must use https://",
		},
		{
			name:          "ssh scheme rejected",
			raw:           "ssh://git@github.com/org/repo.git",
			wantErrSubstr: "embedded credentials",
		},
		{
			name:          "file scheme rejected by default",
			raw:           "file:///tmp/repo.git",
			wantErrSubstr: "must use https://",
		},
		{
			name:       "file scheme allowed when allowLocal is true",
			raw:        "file:///tmp/repo.git",
			allowLocal: true,
			wantScope:  "",
		},
		{
			name:       "local path allowed when allowLocal is true",
			raw:        "/tmp/bare-repo.git",
			allowLocal: true,
			wantScope:  "",
		},
		{
			name:          "opaque url rejected",
			raw:           "https:github.com/org/repo",
			wantErrSubstr: "opaque URLs",
		},
		{
			name:          "invalid port rejected",
			raw:           "https://github.com:99999/org/repo.git",
			wantErrSubstr: "invalid port",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scope, err := validateRepoURL(tc.raw, tc.allowLocal)
			if tc.wantErrSubstr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantErrSubstr)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if scope != tc.wantScope {
				t.Fatalf("scope = %q, want %q", scope, tc.wantScope)
			}
		})
	}
}

func TestValidateGitRefAndAuthor(t *testing.T) {
	t.Parallel()

	refTests := []struct {
		name          string
		ref           string
		wantErrSubstr string
	}{
		{name: "valid branch", ref: "graft/fix-issue-14"},
		{name: "empty", ref: "", wantErrSubstr: "must not be empty"},
		{name: "leading dash", ref: "-b", wantErrSubstr: "invalid ref prefix"},
		{name: "double dot", ref: "main..evil", wantErrSubstr: "forbidden git ref"},
		{name: "reflog syntax", ref: "main@{1}", wantErrSubstr: "forbidden git ref"},
		{name: "whitespace", ref: "my branch", wantErrSubstr: "forbidden git ref"},
		{name: "control char", ref: "main\x00", wantErrSubstr: "control characters"},
	}

	for _, tc := range refTests {
		t.Run("ref/"+tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateGitRef(tc.ref)
			if tc.wantErrSubstr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("got err %v, want substring %q", err, tc.wantErrSubstr)
			}
		})
	}

	authorTests := []struct {
		name          string
		authorName    string
		authorEmail   string
		wantErrSubstr string
	}{
		{name: "valid", authorName: "Graft Bot", authorEmail: "graft-bot@example.com"},
		{name: "empty name", authorName: "", authorEmail: "a@b.com", wantErrSubstr: "name must not be empty"},
		{name: "empty email", authorName: "Bot", authorEmail: "", wantErrSubstr: "email must not be empty"},
		{name: "leading dash", authorName: "-evil", authorEmail: "a@b.com", wantErrSubstr: "must not start with '-'"},
		{name: "angle brackets", authorName: "Bot <evil>", authorEmail: "a@b.com", wantErrSubstr: "invalid characters"},
	}

	for _, tc := range authorTests {
		t.Run("author/"+tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateAuthor(tc.authorName, tc.authorEmail)
			if tc.wantErrSubstr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("got err %v, want substring %q", err, tc.wantErrSubstr)
			}
		})
	}
}

func TestBuildGitEnvAndSecretScrubbing(t *testing.T) {
	t.Parallel()

	dummyToken := "dummy-test-token-0000"
	expectedB64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + dummyToken))

	env, secrets := buildGitEnv("/tmp/emptyhome", "https://github.com/", dummyToken)
	envMap := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			envMap[k] = v
		}
	}

	if envMap["GIT_TERMINAL_PROMPT"] != "0" {
		t.Fatalf("GIT_TERMINAL_PROMPT = %q, want 0", envMap["GIT_TERMINAL_PROMPT"])
	}
	if envMap["GIT_CONFIG_NOSYSTEM"] != "1" {
		t.Fatalf("GIT_CONFIG_NOSYSTEM = %q, want 1", envMap["GIT_CONFIG_NOSYSTEM"])
	}
	if envMap["GIT_CONFIG_GLOBAL"] != os.DevNull {
		t.Fatalf("GIT_CONFIG_GLOBAL = %q, want %q", envMap["GIT_CONFIG_GLOBAL"], os.DevNull)
	}
	if envMap["GIT_CONFIG_COUNT"] != "1" {
		t.Fatalf("GIT_CONFIG_COUNT = %q, want 1", envMap["GIT_CONFIG_COUNT"])
	}
	if envMap["GIT_CONFIG_KEY_0"] != "http.https://github.com/.extraHeader" {
		t.Fatalf("GIT_CONFIG_KEY_0 = %q", envMap["GIT_CONFIG_KEY_0"])
	}
	if envMap["GIT_CONFIG_VALUE_0"] != "Authorization: Basic "+expectedB64 {
		t.Fatalf("GIT_CONFIG_VALUE_0 mismatch")
	}

	rawErr := "fatal: Authentication failed for 'https://github.com/org/repo.git': Authorization: Basic " + expectedB64 + " token=" + dummyToken + " ghs_0000000000"
	err := classifyGitErr(context.Background(), "git clone", errors.New("exit 128"), rawErr, secrets...)
	if !errors.Is(err, githubauth.ErrUnauthorized) {
		t.Fatalf("expected githubauth.ErrUnauthorized, got %v", err)
	}
	msg := err.Error()
	for _, leaked := range []string{dummyToken, expectedB64, "ghs_0000000000"} {
		if strings.Contains(msg, leaked) {
			t.Fatalf("error leaked secret %q: %s", leaked, msg)
		}
	}
	if !strings.Contains(msg, redactedMask) {
		t.Fatalf("expected %q in scrubbed error: %s", redactedMask, msg)
	}
}

func TestManagerLocalBareRepoRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	bareDir := initLocalBareRepo(t)

	mgr := NewManager(WithAllowLocalRepos())
	ws, err := mgr.Clone(ctx, CloneRequest{
		RepoURL: bareDir,
		Depth:   1,
	})
	if err != nil {
		t.Fatalf("Clone failed: %v", err)
	}
	defer func() {
		if err := ws.Close(); err != nil {
			t.Errorf("Workspace.Close failed: %v", err)
		}
	}()

	// Verify physical .git/ separation: zero .git entry inside worktree.
	if _, err := os.Stat(filepath.Join(ws.WorkTreePath(), ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no .git in worktree, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws.GitDirPath(), "HEAD")); err != nil {
		t.Fatalf("expected valid gitdir with HEAD, err = %v", err)
	}

	validDiff := []byte(
		"diff --git a/hello.txt b/hello.txt\n" +
			"--- a/hello.txt\n" +
			"+++ b/hello.txt\n" +
			"@@ -1 +1 @@\n" +
			"-hello world\n" +
			"+hello graft\n",
	)

	if err := mgr.CheckPatch(ctx, ws, validDiff); err != nil {
		t.Fatalf("CheckPatch(valid) failed: %v", err)
	}

	// Oversized diff rejected.
	oversized := bytes.Repeat([]byte("a"), MaxDiffBytes+1)
	if err := mgr.CheckPatch(ctx, ws, oversized); !errors.Is(err, ErrDiffTooLarge) {
		t.Fatalf("CheckPatch(oversized) = %v, want ErrDiffTooLarge", err)
	}

	// Bad diff rejected with ErrPatchFailed.
	badDiff := []byte(
		"diff --git a/hello.txt b/hello.txt\n" +
			"--- a/hello.txt\n" +
			"+++ b/hello.txt\n" +
			"@@ -1 +1 @@\n" +
			"-nonexistent line\n" +
			"+hello graft\n",
	)
	if err := mgr.CheckPatch(ctx, ws, badDiff); !errors.Is(err, ErrPatchFailed) {
		t.Fatalf("CheckPatch(bad) = %v, want ErrPatchFailed", err)
	}

	sha, err := mgr.ApplyAndCommit(ctx, ws, CommitRequest{
		Diff:        validDiff,
		Branch:      "graft/fix-14",
		Message:     "fix: update greeting",
		AuthorName:  "Graft Bot",
		AuthorEmail: "graft-bot@example.com",
	})
	if err != nil {
		t.Fatalf("ApplyAndCommit failed: %v", err)
	}
	if len(sha) != 40 {
		t.Fatalf("commit sha = %q (len %d), want 40 hex chars", sha, len(sha))
	}

	if err := mgr.Push(ctx, ws, PushRequest{Branch: "graft/fix-14"}); err != nil {
		t.Fatalf("Push failed: %v", err)
	}

	// Verify bare repo received the branch with matching SHA.
	cmd := exec.CommandContext(ctx, "git", "--git-dir="+bareDir, "rev-parse", "refs/heads/graft/fix-14")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("verify pushed ref failed: %v (%s)", err, string(out))
	}
	if got := strings.TrimSpace(string(out)); got != sha {
		t.Fatalf("bare repo ref sha = %q, want %q", got, sha)
	}

	// Close is idempotent and removes root directory.
	if err := ws.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if err := ws.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if err := mgr.CheckPatch(ctx, ws, validDiff); !errors.Is(err, ErrWorkspaceClosed) {
		t.Fatalf("CheckPatch after Close = %v, want ErrWorkspaceClosed", err)
	}
}

func TestManagerRequiresTokenManagerForInstallationID(t *testing.T) {
	t.Parallel()

	mgr := NewManager()
	_, err := mgr.Clone(context.Background(), CloneRequest{
		RepoURL:        "https://github.com/HaroldHF/Graft.git",
		InstallationID: 42,
	})
	if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "token manager is required") {
		t.Fatalf("got err %v, want ErrInvalidInput mentioning token manager", err)
	}
}

func TestValidateDiffSafety(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		diff          string
		wantErrSubstr string
	}{
		{
			name: "valid diff",
			diff: "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -1 +1 @@\n-a\n+b\n",
		},
		{
			name:          "new file mode 120000 rejected",
			diff:          "diff --git a/link b/link\nnew file mode 120000\n--- /dev/null\n+++ b/link\n",
			wantErrSubstr: "symlink mode 120000",
		},
		{
			name:          "new mode 120000 rejected",
			diff:          "diff --git a/link b/link\nold mode 100644\nnew mode 120000\n",
			wantErrSubstr: "symlink mode 120000",
		},
		{
			name:          "index 120000 rejected",
			diff:          "diff --git a/link b/link\nindex e69de29..1234567 120000\n",
			wantErrSubstr: "symlink mode 120000",
		},
		{
			name:          "target .git/config rejected",
			diff:          "diff --git a/.git/config b/.git/config\n--- a/.git/config\n+++ b/.git/config\n",
			wantErrSubstr: "restricted .git",
		},
		{
			name:          "case insensitive .GIT rejected",
			diff:          "diff --git a/.GIT/hooks/post-checkout b/.GIT/hooks/post-checkout\n+++ b/.GIT/hooks/post-checkout\n",
			wantErrSubstr: "restricted .git",
		},
		{
			name:          "windows short alias GIT~1 rejected",
			diff:          "rename to GIT~1/config\n",
			wantErrSubstr: "restricted .git",
		},
		{
			name:          "path traversal rejected",
			diff:          "+++ b/../outside.txt\n",
			wantErrSubstr: "path traversal",
		},
		{
			name:          "absolute path rejected",
			diff:          "+++ /etc/passwd\n",
			wantErrSubstr: "must be relative",
		},
		{
			name:          "c-quoted octal .git bypass rejected",
			diff:          "+++ \"b/sub/\\056git/config\"\n",
			wantErrSubstr: "forbidden escape sequence",
		},
		{
			name:          "c-quoted octal traversal rejected",
			diff:          "+++ \"b/\\056\\056/evil\"\n",
			wantErrSubstr: "forbidden escape sequence",
		},
		{
			name:          "diff --git empty file targeting .git rejected",
			diff:          "diff --git a/sub/.git b/sub/.git\nnew file mode 100644\n",
			wantErrSubstr: "restricted .git",
		},
		{
			name:          "diff --git unquoted path with spaces targeting .git rejected",
			diff:          "diff --git a/ok b/.git/hooks/my file\nnew file mode 100644\n",
			wantErrSubstr: "restricted .git",
		},
		{
			name:          "diff --git quoted path with spaces and octal escape rejected",
			diff:          "diff --git \"a/foo sub/\\056git/config\" \"b/foo sub/\\056git/config\"\nnew file mode 100644\n",
			wantErrSubstr: "forbidden escape sequence",
		},
		{
			name: "hunk deleting SQL/Lua comments passes",
			diff: "diff --git a/schema.sql b/schema.sql\n--- a/schema.sql\n+++ b/schema.sql\n@@ -1,2 +1,1 @@\n--- /etc/hosts\n--- ../README.md\n+SELECT 1;\n",
		},
		{
			name: "hunk context containing new file mode 120000 passes",
			diff: "diff --git a/git_test.go b/git_test.go\n--- a/git_test.go\n+++ b/git_test.go\n@@ -1,2 +1,2 @@\n new file mode 120000\n-old\n+new\n",
		},
		{
			name:          "malformed hunk header rejected",
			diff:          "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -bad +1 @@\n",
			wantErrSubstr: "malformed diff hunk header",
		},
		{
			name:          "truncated hunk at EOF rejected",
			diff:          "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1,2 +1,2 @@\n-only one\n",
			wantErrSubstr: "truncated diff hunk at EOF",
		},
		{
			name:          "GIT binary patch followed by restricted diff --git rejected",
			diff:          "diff --git a/img.bin b/img.bin\nGIT binary patch\nliteral 4\nLcmZQzU|<0R00031\n\ndiff --git a/.git/config b/.git/config\n--- a/.git/config\n+++ b/.git/config\n",
			wantErrSubstr: "restricted .git",
		},
		{
			name:          "bare GIT binary patch preamble followed by traditional unified diff traversal rejected",
			diff:          "GIT binary patch\n--- /dev/null\n+++ b/../outside.txt\n@@ -0,0 +1 @@\n+pwned\n",
			wantErrSubstr: "path traversal",
		},
		{
			name:          "valid GIT binary patch followed by traditional unified diff targeting .git rejected",
			diff:          "diff --git a/img.bin b/img.bin\nGIT binary patch\nliteral 4\nLcmZQzU|<0R00031\n\n--- a/.git/config\n+++ b/.git/config\n@@ -1 +1 @@\n-a\n+b\n",
			wantErrSubstr: "restricted .git",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateDiffSafety([]byte(tc.diff))
			if tc.wantErrSubstr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("got err %v, want ErrInvalidInput containing %q", err, tc.wantErrSubstr)
			}
		})
	}
}

func TestHardenedValidationAndErrorHandling(t *testing.T) {
	t.Parallel()

	// Repo URL hardening.
	badURLs := []struct {
		raw        string
		allowLocal bool
		substr     string
	}{
		{"https://github.com/org/repo.git?token=x", false, "query strings"},
		{"https://*.github.com/org/repo.git", false, "invalid host"},
		{"https://github.com:/org/repo.git", false, "invalid host"},
		{"ext::sh -c evil", true, "ext::"},
		{"git@github.com:org/repo.git", true, "scp-style"},
	}
	for _, tc := range badURLs {
		_, err := validateRepoURL(tc.raw, tc.allowLocal)
		if err == nil || !strings.Contains(err.Error(), tc.substr) {
			t.Errorf("validateRepoURL(%q) = %v, want substring %q", tc.raw, err, tc.substr)
		}
	}

	// Ref hardening with explicit error substring assertions.
	badRefs := []struct {
		ref    string
		substr string
	}{
		{"@", "invalid ref '@'"},
		{"a//b", "forbidden git ref"},
		{".hidden", "invalid ref path segment"},
		{"a/.b", "invalid ref path segment"},
		{"branch.", "invalid ref prefix or suffix"},
		{"branch.lock", "invalid ref path segment"},
	}
	for _, tc := range badRefs {
		if err := validateGitRef(tc.ref); err == nil || !strings.Contains(err.Error(), tc.substr) {
			t.Errorf("validateGitRef(%q) = %v, want substring %q", tc.ref, err, tc.substr)
		}
	}

	// Secret scrubbing patterns + empty output fallback + context cancellation.
	scrubbed := scrubOutput("err gho_0000000000 Authorization: Bearer dummy-bearer https://u:p@example.com/r")
	for _, secret := range []string{"gho_0000000000", "dummy-bearer", "u:p@"} {
		if strings.Contains(scrubbed, secret) {
			t.Errorf("scrubOutput leaked %q: %s", secret, scrubbed)
		}
	}
	emptyOutErr := classifyGitErr(context.Background(), "git clone", errors.New("executable file not found"), "")
	if !errors.Is(emptyOutErr, ErrGitCommand) || !strings.Contains(emptyOutErr.Error(), "executable file not found") {
		t.Errorf("classifyGitErr empty output = %v, want ErrGitCommand with runErr", emptyOutErr)
	}
	ctxCanceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := classifyGitErr(ctxCanceled, "git clone", errors.New("killed"), ""); !errors.Is(err, context.Canceled) {
		t.Errorf("classifyGitErr canceled = %v, want context.Canceled", err)
	}

	// CRLF in token rejected.
	mgr := NewManager()
	if _, err := mgr.runGit(context.Background(), "", t.TempDir(), "https://github.com/", "bad\ntoken", nil, "git test", []string{"status"}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("runGit CRLF token = %v, want ErrInvalidInput", err)
	}
}

func TestCloneEmptyBareRepo(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	bareDir := filepath.Join(t.TempDir(), "empty.git")
	cmd := exec.CommandContext(ctx, "git", "init", "--bare", bareDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, string(out))
	}

	mgr := NewManager(WithAllowLocalRepos())
	ws, err := mgr.Clone(ctx, CloneRequest{RepoURL: bareDir})
	if err != nil {
		t.Fatalf("Clone empty repo failed: %v", err)
	}
	defer func() { _ = ws.Close() }()
}

func TestWorkspaceCloseRemovesReadOnlyGitObjects(t *testing.T) {
	t.Parallel()

	rootDir := filepath.Join(t.TempDir(), "ws-ro")
	objDir := filepath.Join(rootDir, "gitdir", "objects", "ab")
	if err := os.MkdirAll(objDir, 0o700); err != nil {
		t.Fatalf("mkdir objDir: %v", err)
	}
	roFile := filepath.Join(objDir, "cdef1234")
	if err := os.WriteFile(roFile, []byte("packdata"), 0o444); err != nil {
		t.Fatalf("write read-only object: %v", err)
	}

	ws := &Workspace{rootDir: rootDir}
	if err := ws.Close(); err != nil {
		t.Fatalf("Workspace.Close failed on read-only git object: %v", err)
	}
	if _, err := os.Stat(rootDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected rootDir removed, stat err = %v", err)
	}
}

type fakeTokenManager struct {
	tokenCalls      atomic.Int32
	invalidateCalls atomic.Int32
	lastInvalidated atomic.Int64
}

func (f *fakeTokenManager) Token(_ context.Context, _ int64) (string, error) {
	if f.tokenCalls.Add(1) == 1 {
		return "dummy-token-1", nil
	}
	return "dummy-token-2", nil
}

func (f *fakeTokenManager) Invalidate(installationID int64) {
	f.invalidateCalls.Add(1)
	f.lastInvalidated.Store(installationID)
}

func TestClone401RetryAndPrepareCloneCleanup(t *testing.T) {
	t.Parallel()

	// Build a tiny cross-platform fake git binary in t.TempDir() that works
	// inside the sandbox without sh.exe or .bat scripts.
	binDir := t.TempDir()
	srcFile := filepath.Join(binDir, "main.go")
	fakeGitSrc := `package main

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	args := os.Args[1:]
	var subcmd, gitDir, workTree string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "--separate-git-dir=") {
			gitDir = strings.TrimPrefix(args[i], "--separate-git-dir=")
		}
		if args[i] == "clone" || args[i] == "rev-parse" || args[i] == "checkout" {
			subcmd = args[i]
		}
	}
	if subcmd == "rev-parse" {
		os.Exit(1) // unborn HEAD so Clone skips checkout
	}
	if subcmd != "clone" {
		os.Exit(0)
	}
	workTree = args[len(args)-1]

	authVal := os.Getenv("GIT_CONFIG_VALUE_0")
	tok1 := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:dummy-token-1"))
	tok2 := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:dummy-token-2"))

	switch authVal {
	case tok1:
		// Leave partial files (including a read-only 0444 file) to verify prepareClone wipes them.
		_ = os.MkdirAll(filepath.Join(gitDir, "objects", "00"), 0o700)
		_ = os.WriteFile(filepath.Join(gitDir, "objects", "00", "partial"), []byte("partial"), 0o444)
		_ = os.MkdirAll(workTree, 0o700)
		_ = os.WriteFile(filepath.Join(workTree, "stale.txt"), []byte("stale"), 0o444)
		fmt.Fprintln(os.Stderr, "fatal: Authentication failed for 'https://github.com/org/repo.git'")
		os.Exit(128)
	case tok2:
		// Verify prepareClone wiped partial files from attempt 1.
		if _, err := os.Stat(filepath.Join(workTree, "stale.txt")); err == nil {
			fmt.Fprintln(os.Stderr, "stale file survived prepareClone")
			os.Exit(1)
		}
		_ = os.MkdirAll(gitDir, 0o700)
		_ = os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600)
		_ = os.MkdirAll(workTree, 0o700)
		_ = os.WriteFile(filepath.Join(workTree, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o600)
		os.Exit(0)
	default:
		fmt.Fprintf(os.Stderr, "unexpected GIT_CONFIG_VALUE_0: %q\n", authVal)
		os.Exit(1)
	}
}
`
	if err := os.WriteFile(srcFile, []byte(fakeGitSrc), 0o600); err != nil {
		t.Fatalf("write fake git source: %v", err)
	}
	fakeBin := filepath.Join(binDir, "fake-git")
	if runtime.GOOS == "windows" {
		fakeBin += ".exe"
	}
	buildCmd := exec.CommandContext(context.Background(), "go", "build", "-o", fakeBin, srcFile)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake git binary: %v\n%s", err, string(out))
	}

	tm := &fakeTokenManager{}
	mgr := NewManager(WithGitBinary(fakeBin), WithTokenManager(tm))

	ws, err := mgr.Clone(context.Background(), CloneRequest{
		RepoURL:        "https://github.com/HaroldHF/Graft.git",
		InstallationID: 42,
	})
	if err != nil {
		t.Fatalf("Clone with 401 retry failed: %v", err)
	}
	defer func() { _ = ws.Close() }()

	if tm.tokenCalls.Load() != 2 {
		t.Fatalf("Token() calls = %d, want 2", tm.tokenCalls.Load())
	}
	if tm.invalidateCalls.Load() != 1 || tm.lastInvalidated.Load() != 42 {
		t.Fatalf("Invalidate calls=%d id=%d, want 1 and 42", tm.invalidateCalls.Load(), tm.lastInvalidated.Load())
	}
	if _, err := os.Stat(filepath.Join(ws.WorkTreePath(), ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected <worktree>/.git removed, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws.GitDirPath(), "HEAD")); err != nil {
		t.Fatalf("expected <gitdir>/HEAD to exist, err = %v", err)
	}
}

func initLocalBareRepo(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	bareDir := filepath.Join(tmp, "remote.git")
	seedDir := filepath.Join(tmp, "seed")

	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		if dir != "" {
			cmd.Dir = dir
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	run("", "init", "--bare", bareDir)
	run("", "init", seedDir)
	if err := os.WriteFile(filepath.Join(seedDir, "hello.txt"), []byte("hello world\n"), 0o600); err != nil {
		t.Fatalf("write seed file: %v", err)
	}
	run(seedDir, "add", "hello.txt")
	run(seedDir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-m", "initial")
	run(seedDir, "remote", "add", "origin", bareDir)
	run(seedDir, "push", "origin", "HEAD:refs/heads/main")
	run("", "--git-dir="+bareDir, "symbolic-ref", "HEAD", "refs/heads/main")

	return bareDir
}
