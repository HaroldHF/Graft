package mcp

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeTestFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full
}

func TestValidateToolPath(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTestFile(t, root, "pkg/billing/calc.go", "package billing\n")
	writeTestFile(t, root, "go.mod", "module example.com/test\n")
	writeTestFile(t, root, ".github/workflows/ci.yml", "name: CI\n")
	writeTestFile(t, root, ".github/CODEOWNERS", "* @team\n")
	writeTestFile(t, root, ".env", "SECRET=123\n")
	writeTestFile(t, root, ".env.production", "TOKEN=abc\n")
	writeTestFile(t, root, ".env.example", "TOKEN=changeme\n")
	writeTestFile(t, root, ".env.sample", "TOKEN=changeme\n")
	writeTestFile(t, root, ".env.template", "TOKEN=changeme\n")
	writeTestFile(t, root, ".gitignore", "*.tmp\n")
	writeTestFile(t, root, ".git/config", "[core]\n")
	writeTestFile(t, root, ".git/hooks/pre-commit", "#!/bin/sh\n")
	writeTestFile(t, root, "certs/server.pem", "PEM\n")
	writeTestFile(t, root, "certs/ca.crt", "CRT\n")
	writeTestFile(t, root, "secrets/app.key", "KEY\n")

	tests := []struct {
		name     string
		rawPath  string
		isWrite  bool
		wantPath string
		wantErr  error
		wantCode ErrorCode
	}{
		{
			name:     "valid existing go file read",
			rawPath:  "pkg/billing/calc.go",
			isWrite:  false,
			wantPath: "pkg/billing/calc.go",
		},
		{
			name:     "valid existing go file with dot and double slash",
			rawPath:  "./pkg//billing/calc.go",
			isWrite:  true,
			wantPath: "pkg/billing/calc.go",
		},
		{
			name:     "valid nonexistent file for create_file",
			rawPath:  "pkg/newdir/sub/handler.go",
			isWrite:  true,
			wantPath: "pkg/newdir/sub/handler.go",
		},
		{
			name:     "valid gitignore read and write",
			rawPath:  ".gitignore",
			isWrite:  true,
			wantPath: ".gitignore",
		},
		{
			name:     "github workflow read allowed for CI diagnosis",
			rawPath:  ".github/workflows/ci.yml",
			isWrite:  false,
			wantPath: ".github/workflows/ci.yml",
		},
		{
			name:     "github codeowners read allowed",
			rawPath:  ".github/CODEOWNERS",
			isWrite:  false,
			wantPath: ".github/CODEOWNERS",
		},
		{
			name:     "github workflow write blocked",
			rawPath:  ".github/workflows/ci.yml",
			isWrite:  true,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "github new workflow write blocked",
			rawPath:  ".github/workflows/pwn.yml",
			isWrite:  true,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "github nested .env read blocked",
			rawPath:  ".github/.env",
			isWrite:  false,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "env example allowlisted",
			rawPath:  ".env.example",
			isWrite:  false,
			wantPath: ".env.example",
		},
		{
			name:     "env sample allowlisted",
			rawPath:  ".env.sample",
			isWrite:  true,
			wantPath: ".env.sample",
		},
		{
			name:     "env template allowlisted case-insensitive",
			rawPath:  ".ENV.TEMPLATE",
			isWrite:  false,
			wantPath: ".ENV.TEMPLATE",
		},
		{
			name:     "dotenv read blocked",
			rawPath:  ".env",
			isWrite:  false,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "dotenv production read blocked",
			rawPath:  ".env.production",
			isWrite:  false,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "dotenv example backup blocked",
			rawPath:  ".env.example.bak",
			isWrite:  false,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "nested dotenv blocked",
			rawPath:  "config/.env.local",
			isWrite:  true,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "dotgit config read blocked",
			rawPath:  ".git/config",
			isWrite:  false,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "dotgit hook write blocked",
			rawPath:  ".git/hooks/pre-commit",
			isWrite:  true,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "windows 8.3 git alias blocked",
			rawPath:  "GIT~1/config",
			isWrite:  false,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "pem file blocked",
			rawPath:  "certs/server.pem",
			isWrite:  false,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "crt file blocked",
			rawPath:  "certs/ca.crt",
			isWrite:  false,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "key file blocked",
			rawPath:  "secrets/app.key",
			isWrite:  true,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "envrc blocked",
			rawPath:  ".envrc",
			isWrite:  false,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "env_local blocked",
			rawPath:  ".env_local",
			isWrite:  true,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "env-prod blocked",
			rawPath:  ".env-prod",
			isWrite:  false,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "env tilde backup blocked",
			rawPath:  ".env~",
			isWrite:  false,
			wantErr:  ErrRestrictedPath,
			wantCode: CodeRestrictedPath,
		},
		{
			name:     "empty path rejected",
			rawPath:  "",
			isWrite:  false,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "whitespace path rejected",
			rawPath:  "   \t ",
			isWrite:  false,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "root dot rejected",
			rawPath:  ".",
			isWrite:  false,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "nul byte rejected",
			rawPath:  "pkg/calc.go\x00.txt",
			isWrite:  false,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "parent traversal rejected",
			rawPath:  "../secrets/github_app.pem",
			isWrite:  false,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "nested traversal rejected even if inside root",
			rawPath:  "pkg/billing/../billing/calc.go",
			isWrite:  false,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "posix absolute path rejected",
			rawPath:  "/etc/passwd",
			isWrite:  false,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "windows drive path rejected",
			rawPath:  `C:\Windows\System32\drivers\etc\hosts`,
			isWrite:  false,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "windows drive relative path rejected",
			rawPath:  "D:secret.txt",
			isWrite:  false,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "windows UNC path rejected",
			rawPath:  `\\evil-server\share\payload.txt`,
			isWrite:  false,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "windows ADS colon rejected",
			rawPath:  "pkg/billing/calc.go:Zone.Identifier",
			isWrite:  false,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "trailing dot rejected",
			rawPath:  "pkg/calc.go.",
			isWrite:  true,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "trailing space rejected",
			rawPath:  "pkg/calc.go ",
			isWrite:  true,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "DOS reserved device CON rejected",
			rawPath:  "pkg/CON.go",
			isWrite:  true,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "DOS reserved device NUL rejected",
			rawPath:  "NUL",
			isWrite:  false,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "DOS reserved device COM1 rejected",
			rawPath:  "COM1",
			isWrite:  false,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "DOS reserved device LPT9 rejected",
			rawPath:  "LPT9.txt",
			isWrite:  false,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
		{
			name:     "intermediate file used as directory rejected",
			rawPath:  "go.mod/sub.go",
			isWrite:  true,
			wantErr:  ErrPathTraversal,
			wantCode: CodePathTraversal,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ValidateToolPath(root, tc.rawPath, tc.isWrite)
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("ValidateToolPath(%q, %v) = %q, want error %v", tc.rawPath, tc.isWrite, got, tc.wantErr)
				}
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("ValidateToolPath(%q, %v) error = %v, want %v", tc.rawPath, tc.isWrite, err, tc.wantErr)
				}
				if CodeOf(err) != tc.wantCode {
					t.Fatalf("CodeOf(err) = %s, want %s", CodeOf(err), tc.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateToolPath(%q, %v) unexpected error: %v", tc.rawPath, tc.isWrite, err)
			}
			if !strings.EqualFold(got, tc.wantPath) {
				t.Fatalf("ValidateToolPath(%q, %v) = %q, want %q", tc.rawPath, tc.isWrite, got, tc.wantPath)
			}
		})
	}
}

func TestSymlinkAndWindowsJunctionBlocked(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	outside := t.TempDir()
	outsideSecret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("TOP_SECRET\n"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	var linkCreated bool
	var linkRel string

	symlinkPath := filepath.Join(root, "escape_symlink")
	if err := os.Symlink(outside, symlinkPath); err == nil {
		linkCreated = true
		linkRel = "escape_symlink/secret.txt"
	} else if runtime.GOOS == "windows" {
		// Create an NTFS directory junction without elevated privileges.
		junctionPath := filepath.Join(root, "escape_junction")
		cmd := exec.CommandContext(context.Background(), "cmd", "/c", "mklink", "/J", junctionPath, outside)
		if out, jerr := cmd.CombinedOutput(); jerr == nil {
			linkCreated = true
			linkRel = "escape_junction/secret.txt"
		} else {
			t.Logf("mklink /J unavailable: %v (%s)", jerr, string(out))
		}
	}

	if !linkCreated {
		t.Skip("neither symlink nor NTFS junction creation available in this environment")
	}

	for _, isWrite := range []bool{false, true} {
		_, err := ValidateToolPath(root, linkRel, isWrite)
		if !errors.Is(err, ErrSymlinkEscape) {
			t.Fatalf("ValidateToolPath(%q, %v) err = %v, want ErrSymlinkEscape", linkRel, isWrite, err)
		}
		if CodeOf(err) != CodeSymlinkEscape {
			t.Fatalf("CodeOf(err) = %s, want %s", CodeOf(err), CodeSymlinkEscape)
		}
	}

	// Non-existent file under symlink/junction must also be blocked.
	newUnderLink := strings.TrimSuffix(linkRel, "secret.txt") + "newfile.go"
	_, err := ValidateToolPath(root, newUnderLink, true)
	if !errors.Is(err, ErrSymlinkEscape) {
		t.Fatalf("ValidateToolPath(%q, true) err = %v, want ErrSymlinkEscape", newUnderLink, err)
	}

	// Defense-in-depth unit check for ModeIrregular (Windows NTFS junctions).
	if !isSymlinkOrReparse(fs.ModeIrregular, "") {
		t.Fatal("expected fs.ModeIrregular to be flagged as symlink/reparse point")
	}
	if !isSymlinkOrReparse(os.ModeSymlink, "") {
		t.Fatal("expected os.ModeSymlink to be flagged as symlink/reparse point")
	}
}

func TestWindowsShortNamePostEvalPolicy(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" {
		t.Skip("Windows 8.3 short name test only applies on Windows")
	}

	root := t.TempDir()
	writeTestFile(t, root, ".github/workflows/ci.yml", "name: CI\n")
	writeTestFile(t, root, ".env.production", "SECRET=1\n")

	out, err := exec.CommandContext(context.Background(), "cmd", "/c", "dir", "/x", "/a", root).Output()
	if err != nil {
		t.Skipf("cannot query 8.3 short names: %v", err)
	}

	findAlias := func(longName string) string {
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 5 && strings.EqualFold(fields[len(fields)-1], longName) {
				alias := fields[len(fields)-2]
				if strings.Contains(alias, "~") {
					return alias
				}
			}
		}
		return ""
	}

	tested := false
	if ghAlias := findAlias(".github"); ghAlias != "" {
		tested = true
		if _, err := ValidateToolPath(root, ghAlias+"/workflows/ci.yml", true); !errors.Is(err, ErrRestrictedPath) {
			t.Fatalf("ValidateToolPath(%q, true) err = %v, want ErrRestrictedPath", ghAlias+"/workflows/ci.yml", err)
		}
		canon, err := ValidateToolPath(root, ghAlias+"/workflows/ci.yml", false)
		if err != nil {
			t.Fatalf("ValidateToolPath(%q, false) unexpected err: %v", ghAlias+"/workflows/ci.yml", err)
		}
		if canon != ".github/workflows/ci.yml" {
			t.Fatalf("canonical path = %q, want .github/workflows/ci.yml", canon)
		}
	}

	if envAlias := findAlias(".env.production"); envAlias != "" {
		tested = true
		if _, err := ValidateToolPath(root, envAlias, false); !errors.Is(err, ErrRestrictedPath) {
			t.Fatalf("ValidateToolPath(%q, false) err = %v, want ErrRestrictedPath", envAlias, err)
		}
	}

	// Create 4 entries colliding on GIT~1..GIT~4 plus .git to trigger NTFS hash short name.
	gitRoot := t.TempDir()
	for _, name := range []string{"g i t", "g  i t", "g   i t", "g    i t"} {
		writeTestFile(t, gitRoot, name, "collision\n")
	}
	writeTestFile(t, gitRoot, ".git/config", "[core]\n")
	if gitOut, gerr := exec.CommandContext(context.Background(), "cmd", "/c", "dir", "/x", "/a", gitRoot).Output(); gerr == nil {
		for _, line := range strings.Split(string(gitOut), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 5 && strings.EqualFold(fields[len(fields)-1], ".git") {
				alias := fields[len(fields)-2]
				if strings.Contains(alias, "~") {
					tested = true
					if _, err := ValidateToolPath(gitRoot, alias+"/config", false); !errors.Is(err, ErrRestrictedPath) {
						t.Fatalf("ValidateToolPath(%q, false) err = %v, want ErrRestrictedPath", alias+"/config", err)
					}
				}
			}
		}
	}

	if !tested {
		t.Skip("8.3 short names are disabled on this volume")
	}
}

func TestReadFileBoundedCapsAndPerformance(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	exact := strings.Repeat("a", MaxFileBytes)
	oversized := strings.Repeat("b", MaxFileBytes+1)
	oneMiB := strings.Repeat("c", 1024*1024)

	writeTestFile(t, root, "exact.txt", exact)
	writeTestFile(t, root, "oversized.txt", oversized)
	writeTestFile(t, root, "big_1mib.txt", oneMiB)
	writeTestFile(t, root, "binary.bin", "hello\x00world")
	if err := os.MkdirAll(filepath.Join(root, "subdir"), 0o750); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}

	realRoot, err := resolveRealRoot(root)
	if err != nil {
		t.Fatalf("resolveRealRoot: %v", err)
	}

	data, err := readFileBounded(realRoot, "exact.txt", MaxFileBytes)
	if err != nil {
		t.Fatalf("readFileBounded exact 256 KiB failed: %v", err)
	}
	if len(data) != MaxFileBytes {
		t.Fatalf("len(data) = %d, want %d", len(data), MaxFileBytes)
	}

	// Verify >256 KiB and 1 MiB file reads fail fast (<= 5ms steady-state target).
	for _, target := range []string{"oversized.txt", "big_1mib.txt"} {
		var minElapsed time.Duration
		for i := 0; i < 3; i++ {
			start := time.Now()
			_, err := readFileBounded(realRoot, target, MaxFileBytes)
			elapsed := time.Since(start)
			if !errors.Is(err, ErrPayloadTooLarge) {
				t.Fatalf("readFileBounded(%q) err = %v, want ErrPayloadTooLarge", target, err)
			}
			if CodeOf(err) != CodePayloadTooLarge {
				t.Fatalf("CodeOf(err) = %s, want %s", CodeOf(err), CodePayloadTooLarge)
			}
			if i == 0 || elapsed < minElapsed {
				minElapsed = elapsed
			}
		}
		if minElapsed > 25*time.Millisecond {
			t.Fatalf("readFileBounded(%q) min elapsed %v, expected fast pre-read rejection", target, minElapsed)
		}
	}

	if _, err := readFileBounded(realRoot, "binary.bin", MaxFileBytes); !errors.Is(err, ErrBinaryFile) {
		t.Fatalf("readFileBounded(binary) err = %v, want ErrBinaryFile", err)
	}
	if _, err := readFileBounded(realRoot, "missing.go", MaxFileBytes); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("readFileBounded(missing) err = %v, want ErrFileNotFound", err)
	}
	if _, err := readFileBounded(realRoot, "subdir", MaxFileBytes); !errors.Is(err, ErrPathTraversal) {
		t.Fatalf("readFileBounded(subdir) err = %v, want ErrPathTraversal", err)
	}
}

func BenchmarkReadFileBoundedOversized(b *testing.B) {
	root := b.TempDir()
	full := filepath.Join(root, "big_1mib.txt")
	if err := os.WriteFile(full, []byte(strings.Repeat("x", 1024*1024)), 0o600); err != nil {
		b.Fatalf("write fixture: %v", err)
	}
	realRoot, err := resolveRealRoot(root)
	if err != nil {
		b.Fatalf("resolveRealRoot: %v", err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := readFileBounded(realRoot, "big_1mib.txt", MaxFileBytes); !errors.Is(err, ErrPayloadTooLarge) {
			b.Fatalf("unexpected err: %v", err)
		}
	}
}
