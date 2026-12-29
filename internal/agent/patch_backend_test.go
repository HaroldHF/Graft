package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/HaroldHF/Graft/internal/mcp"
	"github.com/HaroldHF/Graft/internal/sandbox"
)

type stubSandbox struct {
	mu         sync.Mutex
	id         string
	files      map[string][]byte
	writeErr   error
	execFn     func(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error)
	diffBytes  []byte
	diffErr    error
	diffOpts   int
	closed     bool
	closeCount int
	closeErr   error
}

func (s *stubSandbox) ID() string { return s.id }

func (s *stubSandbox) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	if s.execFn != nil {
		return s.execFn(ctx, req)
	}
	return sandbox.ExecResult{ExitCode: 0}, nil
}

func (s *stubSandbox) WriteFile(_ context.Context, relPath string, content []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return s.writeErr
	}
	if s.files == nil {
		s.files = make(map[string][]byte)
	}
	s.files[relPath] = append([]byte(nil), content...)
	return nil
}

func (s *stubSandbox) ExtractDiff(_ context.Context, opts ...sandbox.ExtractDiffOption) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.diffOpts = len(opts)
	if s.diffErr != nil {
		return nil, s.diffErr
	}
	return append([]byte(nil), s.diffBytes...), nil
}

func (s *stubSandbox) Close(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.closeCount++
	return s.closeErr
}

func TestSandboxPatchBackend_SyncsToSandboxWithoutMutatingHost(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	orig := "package calc\n\nfunc Add(a, b int) int { return a - b }\n"
	if err := os.WriteFile(filepath.Join(root, "calc.go"), []byte(orig), 0o600); err != nil {
		t.Fatalf("write calc.go: %v", err)
	}

	sbx := &stubSandbox{id: "sbx-1"}
	backend, err := newSandboxPatchBackend(root, sbx, "")
	if err != nil {
		t.Fatalf("newSandboxPatchBackend: %v", err)
	}

	updated := "package calc\n\nfunc Add(a, b int) int { return a + b }\n"
	res, err := backend.ApplyFile(t.Context(), mcp.FileEdit{
		RelPath:    "calc.go",
		OldContent: orig,
		NewContent: updated,
		IsNew:      false,
	})
	if err != nil {
		t.Fatalf("ApplyFile modify: %v", err)
	}
	if !strings.Contains(res.Diff, "+func Add(a, b int) int { return a + b }") {
		t.Fatalf("unexpected diff: %s", res.Diff)
	}

	// Host worktree file must stay completely untouched.
	hostBytes, err := os.ReadFile(filepath.Join(root, "calc.go"))
	if err != nil {
		t.Fatalf("read host calc.go: %v", err)
	}
	if string(hostBytes) != orig {
		t.Fatalf("host worktree was mutated: got %q, want %q", string(hostBytes), orig)
	}

	// Sandbox received synced edited content.
	if got := string(sbx.files["calc.go"]); got != updated {
		t.Fatalf("sandbox calc.go = %q, want %q", got, updated)
	}
	if !backend.HasEdits() {
		t.Fatal("expected HasEdits() == true")
	}

	// Create new file and verify CreatedPaths tracking.
	if _, err := backend.ApplyFile(t.Context(), mcp.FileEdit{
		RelPath:    "pkg/helper.go",
		NewContent: "package pkg\n",
		IsNew:      true,
	}); err != nil {
		t.Fatalf("ApplyFile create: %v", err)
	}
	created := backend.CreatedPaths()
	if len(created) != 1 || created[0] != "pkg/helper.go" {
		t.Fatalf("CreatedPaths() = %v, want [pkg/helper.go]", created)
	}

	// Sandbox WriteFile error propagates cleanly.
	sbx.writeErr = errors.New("container pipe broken")
	_, err = backend.ApplyFile(t.Context(), mcp.FileEdit{
		RelPath:    "calc.go",
		OldContent: updated,
		NewContent: "package calc\n\nfunc Add(a, b int) int { return a + b + 0 }\n",
		IsNew:      false,
	})
	if err == nil || !strings.Contains(err.Error(), "sync edited file") {
		t.Fatalf("expected sync error, got %v", err)
	}
}
