// Package sandbox manages ephemeral, network-isolated Docker containers via
// the Moby Engine Go SDK (FR-04, FR-05, NFR-01–NFR-04, T-01–T-03, T-08, T-10,
// ADR-002).
package sandbox

import (
	"context"
	"time"
)

const (
	// WorkspaceMountPath is the in-container path where the clean working tree
	// is mounted or copied.
	WorkspaceMountPath = "/workspace"
	// MaxDiffBytes is the maximum unified diff size extracted from a sandbox (1 MiB).
	MaxDiffBytes = 1 << 20
	// MaxWriteFileBytes is the maximum single-file payload written into /workspace (256 KiB).
	MaxWriteFileBytes = 256 * 1024
	// DefaultCleanupTimeout bounds forced container teardown on Close/timeout.
	DefaultCleanupTimeout = 15 * time.Second
	// DefaultExecTimeout is applied when ExecRequest.Timeout is zero.
	DefaultExecTimeout = 5 * time.Minute
	// DefaultMaxOutputBytes is the per-stream (stdout/stderr) capture cap (1 MiB).
	DefaultMaxOutputBytes = 1 << 20

	// LabelManaged marks containers managed by Graft for crash-recovery reaping.
	LabelManaged = "graft.managed"
	// LabelJobID associates a managed container with its Graft job UUID.
	LabelJobID = "graft.job_id"
)

// TransportMode selects how a host working tree is provisioned into /workspace.
type TransportMode string

const (
	// TransportAuto selects TransportBindMount on Linux and TransportCopy on
	// Windows and other non-Linux hosts (ADR-002).
	TransportAuto TransportMode = "auto"
	// TransportBindMount copies the clean working tree (excluding .git) into an
	// ephemeral staging directory and bind-mounts it to /workspace.
	TransportBindMount TransportMode = "bind"
	// TransportCopy streams a 256 KiB-buffered TAR archive (excluding .git) into
	// /workspace via CopyToContainer.
	TransportCopy TransportMode = "copy"
)

// SandboxManager provisions and tears down ephemeral sandbox containers.
type SandboxManager interface {
	// Create provisions, starts, and populates an isolated sandbox container.
	Create(ctx context.Context, req CreateRequest) (Sandbox, error)

	// ForceRemove forcibly removes a container and its anonymous volumes using
	// an independent bounded cleanup context.
	ForceRemove(ctx context.Context, containerID string) error

	// Close releases underlying Docker SDK client resources.
	Close() error
}

// Sandbox represents a running, network-isolated ephemeral container.
type Sandbox interface {
	// ID returns the Docker container ID.
	ID() string

	// Exec runs a command inside the sandbox under a strict timeout. If the
	// timeout or context expires during execution, the sandbox is immediately
	// torn down via Close before returning an error (ADR-002).
	Exec(ctx context.Context, req ExecRequest) (ExecResult, error)

	// WriteFile writes content to workspace-relative relPath inside /workspace
	// via CopyToContainer without invoking a container shell, validating path
	// containment and enforcing MaxWriteFileBytes (256 KiB).
	WriteFile(ctx context.Context, relPath string, content []byte) error

	// ExtractDiff extracts a unified diff of working tree changes against the
	// clean container-local baseline, enforcing the 1 MiB MaxDiffBytes cap.
	ExtractDiff(ctx context.Context, opts ...ExtractDiffOption) ([]byte, error)

	// Close forcibly removes the container, its volumes, and any host staging
	// directory. Close is idempotent.
	Close(ctx context.Context) error
}

// CacheMount defines an optional pre-hydrated dependency cache mounted
// read-only (:ro) inside the sandbox container.
type CacheMount struct {
	Source string
	Target string
}

// CreateRequest configures an ephemeral sandbox container.
type CreateRequest struct {
	// JobID identifies the owning Graft job (recorded as graft.job_id label).
	JobID string
	// Image is the Docker image reference to run.
	Image string
	// SourceDir is the host directory containing the clean working tree.
	SourceDir string
	// Transport optionally overrides the manager's default transport mode.
	Transport TransportMode
	// CacheMounts are optional dependency caches, always forced ReadOnly: true.
	CacheMounts []CacheMount
}

// ExecRequest configures a command execution inside a sandbox container.
type ExecRequest struct {
	// Cmd is the command and arguments to execute.
	Cmd []string
	// WorkDir overrides the container working directory (defaults to /workspace).
	WorkDir string
	// Timeout bounds command execution (defaults to DefaultExecTimeout).
	Timeout time.Duration
	// MaxOutputBytes caps stdout and stderr individually (defaults to 1 MiB).
	MaxOutputBytes int
}

// ExecResult holds the exit code and demultiplexed output of a sandbox command.
type ExecResult struct {
	ExitCode  int
	Stdout    []byte
	Stderr    []byte
	Truncated bool
}

type extractDiffConfig struct {
	includeUntracked bool
	stagePaths       []string
}

// ExtractDiffOption customizes ExtractDiff behavior.
type ExtractDiffOption func(*extractDiffConfig)

// WithIncludeUntracked marks untracked files with intent-to-add (`git add -N -- .`)
// before generating the unified diff.
func WithIncludeUntracked() ExtractDiffOption {
	return func(c *extractDiffConfig) {
		c.includeUntracked = true
	}
}

// WithStagePaths marks specific relative paths with intent-to-add
// (`git add -N -- <paths...>`) before generating the unified diff.
func WithStagePaths(paths ...string) ExtractDiffOption {
	return func(c *extractDiffConfig) {
		c.stagePaths = append(c.stagePaths, paths...)
	}
}

var (
	_ SandboxManager = (*Manager)(nil)
	_ Sandbox        = (*containerSandbox)(nil)
)
