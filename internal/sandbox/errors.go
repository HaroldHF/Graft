package sandbox

import "errors"

var (
	// ErrInvalidInput indicates a caller passed invalid or unsafe parameters.
	ErrInvalidInput = errors.New("invalid sandbox input")
	// ErrExecTimeout indicates a sandbox command exceeded its deadline and the
	// container was forcibly torn down.
	ErrExecTimeout = errors.New("sandbox exec timed out")
	// ErrDiffTooLarge indicates the extracted unified diff exceeded MaxDiffBytes.
	ErrDiffTooLarge = errors.New("sandbox diff exceeds maximum size")
	// ErrSandboxClosed indicates an operation was attempted on a closed sandbox.
	ErrSandboxClosed = errors.New("sandbox is closed")
	// ErrSymlinkEscape indicates a symlink in the source workspace resolves
	// outside the workspace root.
	ErrSymlinkEscape = errors.New("symlink escapes workspace root")
)
