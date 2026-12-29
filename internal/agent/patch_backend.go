package agent

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/HaroldHF/Graft/internal/mcp"
	"github.com/HaroldHF/Graft/internal/sandbox"
)

// sandboxPatchBackend bridges mcp.ScratchGitBackend and a running sandbox.Sandbox.
// Every candidate edit is first validated against the clean host worktree using
// ScratchGitBackend (git diff + git apply --check + ValidateUnifiedDiff) without
// mutating the host clone, and then mirrored into /workspace inside the offline
// container via sandbox.Sandbox.WriteFile.
type sandboxPatchBackend struct {
	scratch *mcp.ScratchGitBackend
	sbx     sandbox.Sandbox

	mu        sync.Mutex
	created   map[string]struct{}
	editCount int
}

var _ mcp.PatchBackend = (*sandboxPatchBackend)(nil)

func newSandboxPatchBackend(workspaceRoot string, sbx sandbox.Sandbox, gitBin string) (*sandboxPatchBackend, error) {
	if sbx == nil {
		return nil, fmt.Errorf("%w: sandbox is required", ErrInvalidInput)
	}
	var opts []mcp.ScratchOption
	if gitBin != "" {
		opts = append(opts, mcp.WithGitBinary(gitBin))
	}
	scratch, err := mcp.NewScratchGitBackend(workspaceRoot, opts...)
	if err != nil {
		return nil, fmt.Errorf("create scratch git backend: %w", err)
	}
	return &sandboxPatchBackend{
		scratch: scratch,
		sbx:     sbx,
		created: make(map[string]struct{}),
	}, nil
}

func (b *sandboxPatchBackend) ReadFile(ctx context.Context, relPath string) ([]byte, error) {
	return b.scratch.ReadFile(ctx, relPath)
}

func (b *sandboxPatchBackend) FileExists(ctx context.Context, relPath string) (bool, error) {
	return b.scratch.FileExists(ctx, relPath)
}

func (b *sandboxPatchBackend) HasOverlay(relPath string) bool {
	return b.scratch.HasOverlay(relPath)
}

func (b *sandboxPatchBackend) ApplyFile(ctx context.Context, edit mcp.FileEdit) (mcp.PatchResult, error) {
	res, err := b.scratch.ApplyFile(ctx, edit)
	if err != nil {
		return mcp.PatchResult{}, err
	}
	if err := b.sbx.WriteFile(ctx, edit.RelPath, []byte(edit.NewContent)); err != nil {
		return mcp.PatchResult{}, fmt.Errorf("sync edited file %q into sandbox: %w", edit.RelPath, err)
	}

	b.mu.Lock()
	b.editCount++
	if edit.IsNew {
		b.created[edit.RelPath] = struct{}{}
	}
	b.mu.Unlock()

	return res, nil
}

func (b *sandboxPatchBackend) SessionDiff(ctx context.Context) (string, error) {
	return b.scratch.SessionDiff(ctx)
}

// CreatedPaths returns a deterministic sorted list of workspace-relative paths
// created via create_file so ExtractDiff can stage them explicitly without
// sweeping untracked test artifacts into the patch.
func (b *sandboxPatchBackend) CreatedPaths() []string {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.created) == 0 {
		return nil
	}
	out := make([]string, 0, len(b.created))
	for p := range b.created {
		out = append(out, p)
	}
	slices.SortFunc(out, cmp.Compare)
	return out
}

// HasEdits reports whether at least one edit was validated and synced into the sandbox.
func (b *sandboxPatchBackend) HasEdits() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.editCount > 0
}
