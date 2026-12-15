package mcp

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSearchReplaceRequiresPriorRead(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	orig := "package calc\n\nfunc Add(a, b int) int {\n\treturn a - b\n}\n"
	diskPath := writeTestFile(t, root, "pkg/calc.go", orig)

	sess, err := NewEditSession(root, nil)
	if err != nil {
		t.Fatalf("NewEditSession: %v", err)
	}

	_, err = sess.SearchReplace(context.Background(), "pkg/calc.go", "return a - b", "return a + b")
	if !errors.Is(err, ErrFileNotRead) {
		t.Fatalf("SearchReplace before read_file err = %v, want ErrFileNotRead", err)
	}
	if CodeOf(err) != CodeFileNotRead {
		t.Fatalf("CodeOf(err) = %s, want %s", CodeOf(err), CodeFileNotRead)
	}

	gotDisk, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatalf("read disk file: %v", err)
	}
	if string(gotDisk) != orig {
		t.Fatalf("workspaceRoot file mutated: got %q, want %q", string(gotDisk), orig)
	}
}

func TestSearchReplaceUniqueMatchAndWorkspaceImmutability(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	orig := "package calc\n\nfunc Add(a, b int) int {\n\treturn a - b\n}\n\nfunc Sub(a, b int) int {\n\treturn a - b\n}\n"
	diskPath := writeTestFile(t, root, "pkg/calc.go", orig)

	sess, err := NewEditSession(root, nil)
	if err != nil {
		t.Fatalf("NewEditSession: %v", err)
	}

	ctx := context.Background()
	readRes, err := sess.ReadFile(ctx, "pkg/calc.go", 0, 0)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if readRes.Content != orig {
		t.Fatalf("ReadFile content mismatch")
	}

	// Edit 1: fix Add.
	res1, err := sess.SearchReplace(ctx, "pkg/calc.go", "func Add(a, b int) int {\n\treturn a - b\n}", "func Add(a, b int) int {\n\treturn a + b\n}")
	if err != nil {
		t.Fatalf("SearchReplace 1: %v", err)
	}
	if !strings.Contains(res1.Diff, "+	return a + b") {
		t.Fatalf("unexpected diff 1:\n%s", res1.Diff)
	}

	// Subsequent read_file must reflect session overlay.
	readAfter1, err := sess.ReadFile(ctx, "pkg/calc.go", 1, 5)
	if err != nil {
		t.Fatalf("ReadFile after edit 1: %v", err)
	}
	if !strings.Contains(readAfter1.Content, "return a + b") {
		t.Fatalf("overlay read did not reflect edit 1: %q", readAfter1.Content)
	}

	// Edit 2: add Mul at end.
	res2, err := sess.SearchReplace(ctx, "pkg/calc.go", "func Sub(a, b int) int {\n\treturn a - b\n}", "func Sub(a, b int) int {\n\treturn a - b\n}\n\nfunc Mul(a, b int) int {\n\treturn a * b\n}")
	if err != nil {
		t.Fatalf("SearchReplace 2: %v", err)
	}
	if !strings.Contains(res2.Diff, "+func Mul(a, b int) int {") {
		t.Fatalf("unexpected diff 2:\n%s", res2.Diff)
	}

	// Workspace root on disk MUST remain completely untouched.
	gotDisk, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatalf("read disk file: %v", err)
	}
	if string(gotDisk) != orig {
		t.Fatalf("workspaceRoot file was mutated on disk!")
	}

	// Cumulative SessionDiff must validate cleanly and apply via git apply --check on a clean copy.
	cumDiff, err := sess.SessionDiff(ctx)
	if err != nil {
		t.Fatalf("SessionDiff: %v", err)
	}
	if err := ValidateUnifiedDiff(root, cumDiff); err != nil {
		t.Fatalf("ValidateUnifiedDiff(SessionDiff): %v", err)
	}

	applyDir := t.TempDir()
	writeTestFile(t, applyDir, "pkg/calc.go", orig)
	applyCmd := exec.CommandContext(ctx, "git", "-C", applyDir, "apply", "--check", "-")
	applyCmd.Stdin = strings.NewReader(cumDiff)
	if out, err := applyCmd.CombinedOutput(); err != nil {
		t.Fatalf("git apply --check on SessionDiff failed: %v (%s)\ndiff:\n%s", err, string(out), cumDiff)
	}
}

func TestSearchReplaceNonOracleFeedback(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	targetContent := "package retry\n\nfunc Backoff(attempt int, maxDelay int) int {\n\td := attempt * 100\n\treturn d\n}\n"
	otherSecretContent := "package secret\nconst OracleMarker = \"DO_NOT_LEAK\"\n"
	writeTestFile(t, root, "pkg/retry.go", targetContent)
	writeTestFile(t, root, "pkg/other.go", otherSecretContent)

	sess, err := NewEditSession(root, nil)
	if err != nil {
		t.Fatalf("NewEditSession: %v", err)
	}

	ctx := context.Background()
	if _, err := sess.ReadFile(ctx, "pkg/retry.go", 0, 0); err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	// 0 matches (e.g., wrong indentation / missing tab).
	_, err = sess.SearchReplace(ctx, "pkg/retry.go", "  d := attempt * 100\n  return d", "\td := attempt * 200")
	if !errors.Is(err, ErrMatchNotFound) {
		t.Fatalf("0-match err = %v, want ErrMatchNotFound", err)
	}
	if CodeOf(err) != CodeMatchNotFound {
		t.Fatalf("CodeOf(err) = %s, want %s", CodeOf(err), CodeMatchNotFound)
	}
	msg := err.Error()
	if !strings.Contains(msg, "read_file") || !strings.Contains(msg, "pkg/retry.go") || !strings.Contains(msg, "d := attempt * 100") {
		t.Fatalf("expected non-oracle repair feedback referencing read_file and target lines, got: %s", msg)
	}
	if strings.Contains(msg, "OracleMarker") || strings.Contains(msg, "pkg/other.go") {
		t.Fatalf("feedback leaked unrelated file info: %s", msg)
	}

	// Ambiguous (> 1) matches.
	dupContent := "package dup\n\nfunc A() int {\n\treturn 0\n}\n\nfunc B() int {\n\treturn 0\n}\n"
	writeTestFile(t, root, "pkg/dup.go", dupContent)
	if _, err := sess.ReadFile(ctx, "pkg/dup.go", 0, 0); err != nil {
		t.Fatalf("ReadFile dup.go: %v", err)
	}
	_, err = sess.SearchReplace(ctx, "pkg/dup.go", "\treturn 0", "\treturn 1")
	if !errors.Is(err, ErrAmbiguousMatch) {
		t.Fatalf("ambiguous-match err = %v, want ErrAmbiguousMatch", err)
	}
	if CodeOf(err) != CodeAmbiguousMatch {
		t.Fatalf("CodeOf(err) = %s, want %s", CodeOf(err), CodeAmbiguousMatch)
	}
	ambMsg := err.Error()
	if !strings.Contains(ambMsg, "2 matches") || !strings.Contains(ambMsg, "L4") || !strings.Contains(ambMsg, "L8") || !strings.Contains(ambMsg, "read_file") {
		t.Fatalf("expected ambiguous match line numbers & read_file instruction, got: %s", ambMsg)
	}
}

func TestCreateFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTestFile(t, root, "pkg/existing.go", "package pkg\n")
	writeTestFile(t, root, ".github/workflows/ci.yml", "name: CI\n")

	sess, err := NewEditSession(root, nil)
	if err != nil {
		t.Fatalf("NewEditSession: %v", err)
	}
	ctx := context.Background()

	// Create new file in nested non-existent directory.
	res, err := sess.CreateFile(ctx, "pkg/newsub/helper.go", "package newsub\n\nfunc Value() int {\n\treturn 1\n}\n")
	if err != nil {
		t.Fatalf("CreateFile: %v", err)
	}
	if !strings.Contains(res.Diff, "new file mode 100644") || !strings.Contains(res.Diff, "+++ b/pkg/newsub/helper.go") {
		t.Fatalf("unexpected create_file diff:\n%s", res.Diff)
	}

	// Workspace root must NOT contain the created file on disk.
	if _, statErr := os.Stat(filepath.Join(root, "pkg", "newsub", "helper.go")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("workspaceRoot mutated by create_file: stat err = %v", statErr)
	}

	// Created file is readable and editable via search_replace in the same session.
	readRes, err := sess.ReadFile(ctx, "pkg/newsub/helper.go", 0, 0)
	if err != nil {
		t.Fatalf("ReadFile created file: %v", err)
	}
	if !strings.Contains(readRes.Content, "return 1") {
		t.Fatalf("unexpected created content: %q", readRes.Content)
	}

	if _, err := sess.SearchReplace(ctx, "pkg/newsub/helper.go", "return 1", "return 42"); err != nil {
		t.Fatalf("SearchReplace on created file: %v", err)
	}

	// Empty new file succeeds too.
	if _, err := sess.CreateFile(ctx, "pkg/newsub/.gitkeep", ""); err != nil {
		t.Fatalf("CreateFile empty: %v", err)
	}

	cumDiff, err := sess.SessionDiff(ctx)
	if err != nil {
		t.Fatalf("SessionDiff: %v", err)
	}
	if !strings.Contains(cumDiff, "+	return 42") || !strings.Contains(cumDiff, "a/pkg/newsub/.gitkeep") {
		t.Fatalf("unexpected cumulative SessionDiff:\n%s", cumDiff)
	}
	if err := ValidateUnifiedDiff(root, cumDiff); err != nil {
		t.Fatalf("ValidateUnifiedDiff(SessionDiff): %v", err)
	}

	// Existing file on disk -> ErrFileExists.
	if _, err := sess.CreateFile(ctx, "pkg/existing.go", "package pkg\n"); !errors.Is(err, ErrFileExists) {
		t.Fatalf("CreateFile existing on disk err = %v, want ErrFileExists", err)
	}
	// Existing file in overlay -> ErrFileExists.
	if _, err := sess.CreateFile(ctx, "pkg/newsub/helper.go", "package newsub\n"); !errors.Is(err, ErrFileExists) {
		t.Fatalf("CreateFile existing in overlay err = %v, want ErrFileExists", err)
	}
	// Existing directory -> ErrFileExists.
	if _, err := sess.CreateFile(ctx, "pkg", "x"); !errors.Is(err, ErrFileExists) {
		t.Fatalf("CreateFile existing dir err = %v, want ErrFileExists", err)
	}
	// Restricted paths -> ErrRestrictedPath.
	for _, restricted := range []string{".github/workflows/evil.yml", ".env.local", ".git/hooks/pre-commit", "certs/dev.pem"} {
		if _, err := sess.CreateFile(ctx, restricted, "evil"); !errors.Is(err, ErrRestrictedPath) {
			t.Fatalf("CreateFile(%q) err = %v, want ErrRestrictedPath", restricted, err)
		}
	}
	// NUL byte -> ErrBinaryFile.
	if _, err := sess.CreateFile(ctx, "pkg/nul.txt", "abc\x00def"); !errors.Is(err, ErrBinaryFile) {
		t.Fatalf("CreateFile NUL err = %v, want ErrBinaryFile", err)
	}
	// > 256 KiB -> ErrPayloadTooLarge.
	if _, err := sess.CreateFile(ctx, "pkg/huge.txt", strings.Repeat("x", MaxFileBytes+1)); !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("CreateFile >256KiB err = %v, want ErrPayloadTooLarge", err)
	}
}

func TestConcurrentSessionSafety(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	for i := 0; i < 4; i++ {
		name := filepath.Join("pkg", "f"+string(rune('0'+i))+".go")
		writeTestFile(t, root, filepath.ToSlash(name), "package pkg\n\nconst Val = 0\n")
	}

	sess, err := NewEditSession(root, nil)
	if err != nil {
		t.Fatalf("NewEditSession: %v", err)
	}

	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		rel := "pkg/f" + string(rune('0'+i)) + ".go"
		wg.Add(1)
		go func(p string) {
			defer wg.Done()
			if _, err := sess.ReadFile(ctx, p, 0, 0); err != nil {
				t.Errorf("ReadFile(%s): %v", p, err)
				return
			}
			if _, err := sess.SearchReplace(ctx, p, "const Val = 0", "const Val = 1"); err != nil {
				t.Errorf("SearchReplace(%s): %v", p, err)
				return
			}
			if _, err := sess.SessionDiff(ctx); err != nil {
				t.Errorf("SessionDiff(%s): %v", p, err)
			}
		}(rel)
	}
	wg.Wait()

	finalDiff, err := sess.SessionDiff(ctx)
	if err != nil {
		t.Fatalf("final SessionDiff: %v", err)
	}
	if bytes.Count([]byte(finalDiff), []byte("+const Val = 1")) != 4 {
		t.Fatalf("expected 4 modified files in final SessionDiff:\n%s", finalDiff)
	}
}

func TestSearchReplaceEdgeCasesAndFeedback(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTestFile(t, root, "pkg/crlf.go", "package pkg\r\n\r\nfunc F() int {\r\n\treturn 1\r\n}\r\n")
	writeTestFile(t, root, "pkg/no_eof_nl.go", "line1\nline2\nline3")
	writeTestFile(t, root, "pkg/empty.txt", "")
	writeTestFile(t, root, "pkg/longline.txt", "prefix "+strings.Repeat("z", 400)+"\n")
	writeTestFile(t, root, "pkg/many_dups.txt", strings.Repeat("dup\n", 15))
	writeTestFile(t, root, "pkg/dos_perf.txt", strings.Repeat("a\n", 50000))
	writeTestFile(t, root, "app/users/[id]/page.tsx", "export default function Page() { return null; }\n")
	writeTestFile(t, root, "app/users/i/page.tsx", "export default function Other() { return null; }\n")

	backend, err := NewScratchGitBackend(root)
	if err != nil {
		t.Fatalf("NewScratchGitBackend: %v", err)
	}
	sess, err := NewEditSession(root, backend)
	if err != nil {
		t.Fatalf("NewEditSession: %v", err)
	}
	ctx := context.Background()

	// 1. Out-of-bounds read_file must NOT mark file as read.
	oobRes, err := sess.ReadFile(ctx, "pkg/no_eof_nl.go", 10, 20)
	if err != nil {
		t.Fatalf("ReadFile OOB: %v", err)
	}
	if oobRes.Content != "" || oobRes.StartLine != 0 || oobRes.EndLine != 0 || oobRes.TotalLines != 3 {
		t.Fatalf("unexpected OOB ReadFile result: %+v", oobRes)
	}
	if _, err := sess.SearchReplace(ctx, "pkg/no_eof_nl.go", "line1", "LINE1"); !errors.Is(err, ErrFileNotRead) {
		t.Fatalf("SearchReplace after OOB read err = %v, want ErrFileNotRead", err)
	}

	// 2. Partial slice on file without trailing newline preserves newline after line 2.
	sliceRes, err := sess.ReadFile(ctx, "./pkg/no_eof_nl.go", 1, 2)
	if err != nil {
		t.Fatalf("ReadFile 1..2: %v", err)
	}
	if sliceRes.Content != "line1\nline2\n" || sliceRes.StartLine != 1 || sliceRes.EndLine != 2 || sliceRes.TotalLines != 3 {
		t.Fatalf("unexpected slice 1..2 result: %+v", sliceRes)
	}

	// 3. Path normalization across read_file ("./pkg/no_eof_nl.go") -> search_replace ("pkg\\no_eof_nl.go").
	// Also test no-op search == replace rejection and revert-to-original pruning.
	if _, err := sess.SearchReplace(ctx, `pkg\no_eof_nl.go`, "line1", "line1"); !errors.Is(err, ErrInvalidDiff) {
		t.Fatalf("no-op search == replace err = %v, want ErrInvalidDiff", err)
	}
	if backend.HasOverlay("pkg/no_eof_nl.go") {
		t.Fatal("no-op search_replace should not create overlay entry")
	}
	if _, err := sess.SearchReplace(ctx, `pkg\no_eof_nl.go`, "line1", "LINE1"); err != nil {
		t.Fatalf("SearchReplace forward: %v", err)
	}
	if !backend.HasOverlay("pkg/no_eof_nl.go") {
		t.Fatal("expected overlay entry after edit")
	}
	if _, err := sess.SearchReplace(ctx, "pkg/no_eof_nl.go", "LINE1", "line1"); err != nil {
		t.Fatalf("SearchReplace revert: %v", err)
	}
	if backend.HasOverlay("pkg/no_eof_nl.go") {
		t.Fatal("reverted edit should prune overlay entry")
	}

	// 4. Empty replace deletion works cleanly.
	if _, err := sess.SearchReplace(ctx, "pkg/no_eof_nl.go", "line2\n", ""); err != nil {
		t.Fatalf("SearchReplace empty replace deletion: %v", err)
	}

	// 5. Empty 0-byte file read marks readable and can be edited? (read succeeds cleanly).
	emptyRes, err := sess.ReadFile(ctx, "pkg/empty.txt", 0, 0)
	if err != nil || emptyRes.TotalLines != 0 || emptyRes.Content != "" {
		t.Fatalf("ReadFile empty.txt = (%+v, %v)", emptyRes, err)
	}

	// 6. CRLF hint + \r stripping on multi-line LF mismatch, and NO CRLF hint on single-line miss.
	if _, err := sess.ReadFile(ctx, "pkg/crlf.go", 0, 0); err != nil {
		t.Fatalf("ReadFile crlf.go: %v", err)
	}
	_, err = sess.SearchReplace(ctx, "pkg/crlf.go", "func F() int {\n\treturn 1\n}", "x")
	if !errors.Is(err, ErrMatchNotFound) || !strings.Contains(err.Error(), "CRLF") || strings.Contains(err.Error(), "\r") {
		t.Fatalf("unexpected CRLF feedback: %v", err)
	}
	_, err = sess.SearchReplace(ctx, "pkg/crlf.go", "nonexistentSingleLine", "x")
	if !errors.Is(err, ErrMatchNotFound) || strings.Contains(err.Error(), "CRLF") {
		t.Fatalf("single-line miss should not emit CRLF hint: %v", err)
	}

	// 7. Long line >256B truncation in feedback.
	if _, err := sess.ReadFile(ctx, "pkg/longline.txt", 0, 0); err != nil {
		t.Fatalf("ReadFile longline.txt: %v", err)
	}
	_, err = sess.SearchReplace(ctx, "pkg/longline.txt", "prefix missing", "x")
	if !errors.Is(err, ErrMatchNotFound) || !strings.Contains(err.Error(), "...") {
		t.Fatalf("expected truncated long line quote with '...', got: %v", err)
	}

	// 8. >10 ambiguous matches formatting.
	if _, err := sess.ReadFile(ctx, "pkg/many_dups.txt", 0, 0); err != nil {
		t.Fatalf("ReadFile many_dups.txt: %v", err)
	}
	_, err = sess.SearchReplace(ctx, "pkg/many_dups.txt", "dup\n", "x\n")
	if !errors.Is(err, ErrAmbiguousMatch) || !strings.Contains(err.Error(), "(and 5 more)") {
		t.Fatalf("expected ambiguous match truncation note, got: %v", err)
	}

	// 9. O(N*M) comparison budget prevents CPU stall in findClosestLineWindow.
	if _, err := sess.ReadFile(ctx, "pkg/dos_perf.txt", 0, 0); err != nil {
		t.Fatalf("ReadFile dos_perf.txt: %v", err)
	}
	bigSearch := strings.Repeat("b\n", 40000)
	_, err = sess.SearchReplace(ctx, "pkg/dos_perf.txt", bigSearch, "c\n")
	if !errors.Is(err, ErrMatchNotFound) {
		t.Fatalf("dos_perf err = %v, want ErrMatchNotFound", err)
	}

	// 10. Literal pathspecs: Next.js [id] path works without globbing sibling.
	if _, err := sess.ReadFile(ctx, "app/users/[id]/page.tsx", 0, 0); err != nil {
		t.Fatalf("ReadFile [id]/page.tsx: %v", err)
	}
	resBracket, err := sess.SearchReplace(ctx, "app/users/[id]/page.tsx", "return null;", "return 1;")
	if err != nil {
		t.Fatalf("SearchReplace [id]/page.tsx: %v", err)
	}
	if strings.Contains(resBracket.Diff, "app/users/i/page.tsx") {
		t.Fatalf("git glob expanded [id] to sibling file:\n%s", resBracket.Diff)
	}
}

func TestScratchGitBackendDirectHardeningAndCollisions(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTestFile(t, root, "pkg/a.go", "package pkg\n")
	writeTestFile(t, root, ".env", "SECRET=1\n")

	b, err := NewScratchGitBackend(root)
	if err != nil {
		t.Fatalf("NewScratchGitBackend: %v", err)
	}
	ctx := context.Background()

	// Direct calls enforce ValidateToolPath.
	if _, err := b.ReadFile(ctx, ".env"); !errors.Is(err, ErrRestrictedPath) {
		t.Fatalf("direct ReadFile(.env) err = %v, want ErrRestrictedPath", err)
	}
	if _, err := b.ApplyFile(ctx, FileEdit{RelPath: "../escape.go", OldContent: "a", NewContent: "b"}); !errors.Is(err, ErrPathTraversal) {
		t.Fatalf("direct ApplyFile traversal err = %v, want ErrPathTraversal", err)
	}

	// Direct calls enforce OldContent size and NUL guards too.
	if _, err := b.ApplyFile(ctx, FileEdit{RelPath: "pkg/a.go", OldContent: strings.Repeat("x", MaxFileBytes+1), NewContent: "b"}); !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("direct ApplyFile oversized OldContent err = %v, want ErrPayloadTooLarge", err)
	}
	if _, err := b.ApplyFile(ctx, FileEdit{RelPath: "pkg/a.go", OldContent: "a\x00b", NewContent: "b"}); !errors.Is(err, ErrBinaryFile) {
		t.Fatalf("direct ApplyFile NUL OldContent err = %v, want ErrBinaryFile", err)
	}

	// Overlay collision checks: case collision and file/dir prefix collision.
	if _, err := b.ApplyFile(ctx, FileEdit{RelPath: "pkg/NewFile.go", NewContent: "package pkg\n", IsNew: true}); err != nil {
		t.Fatalf("ApplyFile NewFile.go: %v", err)
	}
	if _, err := b.ApplyFile(ctx, FileEdit{RelPath: "pkg/newfile.go", NewContent: "package pkg\n", IsNew: true}); !errors.Is(err, ErrFileExists) {
		t.Fatalf("case-colliding ApplyFile err = %v, want ErrFileExists", err)
	}
	if _, err := b.ApplyFile(ctx, FileEdit{RelPath: "pkg/sub", NewContent: "x", IsNew: true}); !errors.Is(err, ErrFileExists) {
		// ok, pkg/sub created; now try child under pkg/sub
		if _, err2 := b.ApplyFile(ctx, FileEdit{RelPath: "pkg/sub/child.go", NewContent: "x", IsNew: true}); !errors.Is(err2, ErrFileExists) {
			t.Fatalf("file/dir prefix collision err = %v, want ErrFileExists", err2)
		}
	}

	// Stale OldContent conflict check.
	if _, err := b.ApplyFile(ctx, FileEdit{RelPath: "pkg/NewFile.go", OldContent: "wrong", NewContent: "updated"}); !errors.Is(err, ErrInvalidDiff) {
		t.Fatalf("stale OldContent err = %v, want ErrInvalidDiff", err)
	}

	// Canceled context propagates cleanly.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := b.SessionDiff(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("SessionDiff canceled err = %v, want context.Canceled", err)
	}
}
