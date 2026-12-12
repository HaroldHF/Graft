// Package hostgit executes hardened, host-side Git operations with physical
// .git/ separation from sandbox working trees and ephemeral GitHub App token
// injection (FR-04, T-02, T-03, ADR-002, ADR-005).
package hostgit

import "context"

// MaxDiffBytes is the maximum unified diff size accepted by CheckPatch and
// ApplyAndCommit (1 MiB).
const MaxDiffBytes = 1 << 20

// WorkspaceManager manages host-side Git clones, patch validation, commits,
// and authenticated pushes without exposing .git/ metadata or credentials to
// sandbox containers.
type WorkspaceManager interface {
	// Clone clones a repository into an isolated workspace whose .git directory
	// is physically separated from the working tree.
	Clone(ctx context.Context, req CloneRequest) (*Workspace, error)

	// CheckPatch validates that diff applies cleanly to the workspace working
	// tree without modifying files.
	CheckPatch(ctx context.Context, ws *Workspace, diff []byte) error

	// ApplyAndCommit checks out req.Branch, applies req.Diff, creates a commit,
	// and returns the resulting commit SHA.
	ApplyAndCommit(ctx context.Context, ws *Workspace, req CommitRequest) (string, error)

	// Push pushes req.Branch to the remote repository using ephemeral
	// credentials when configured.
	Push(ctx context.Context, ws *Workspace, req PushRequest) error
}

// CloneRequest configures a host-side repository clone.
type CloneRequest struct {
	// RepoURL is the remote repository URL (HTTPS only by default).
	RepoURL string
	// Ref is an optional branch or tag name to clone. When empty, the remote's
	// default branch is cloned.
	Ref string
	// Depth is the shallow clone depth. Zero defaults to 1.
	Depth int
	// InstallationID is the GitHub App installation ID used to mint an
	// ephemeral Installation Access Token. Zero performs an unauthenticated clone.
	InstallationID int64
}

// CommitRequest configures patch application and commit creation on the host.
type CommitRequest struct {
	// Diff is the unified diff to apply (capped at MaxDiffBytes).
	Diff []byte
	// Branch is the target branch name to create or reset before committing.
	Branch string
	// Message is the commit message.
	Message string
	// AuthorName is the Git author and committer name.
	AuthorName string
	// AuthorEmail is the Git author and committer email.
	AuthorEmail string
}

// PushRequest configures pushing a committed branch to the remote repository.
type PushRequest struct {
	// RepoURL optionally overrides the workspace's cloned repository URL.
	RepoURL string
	// Branch is the local and remote branch name to push.
	Branch string
	// InstallationID is the GitHub App installation ID used to mint an
	// ephemeral Installation Access Token.
	InstallationID int64
	// Force enables force-pushing the branch when true.
	Force bool
}

var _ WorkspaceManager = (*Manager)(nil)
