package hostgit

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/HaroldHF/Graft/internal/githubauth"
)

const (
	redactedMask      = "[REDACTED]"
	maxErrOutputBytes = 4096
)

var (
	// ErrInvalidInput indicates a caller passed invalid or unsafe parameters.
	ErrInvalidInput = errors.New("invalid hostgit input")
	// ErrDiffTooLarge indicates a unified diff exceeds MaxDiffBytes.
	ErrDiffTooLarge = errors.New("diff exceeds maximum size")
	// ErrPatchFailed indicates git apply could not validate or apply the diff.
	ErrPatchFailed = errors.New("git patch failed")
	// ErrGitCommand indicates a host git subprocess failed.
	ErrGitCommand = errors.New("git command failed")
	// ErrWorkspaceClosed indicates an operation was attempted on a closed workspace.
	ErrWorkspaceClosed = errors.New("workspace is closed")
)

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`gh[spour]_[A-Za-z0-9_]+`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]+`),
	regexp.MustCompile(`(?i)authorization:\s*basic\s+[A-Za-z0-9+/=]+`),
	regexp.MustCompile(`(?i)authorization:\s*bearer\s+\S+`),
	regexp.MustCompile(`(?i)x-access-token:[^\s@'"\\]+`),
	regexp.MustCompile(`://[^/\s:@]+:[^/\s@]+@`),
}

// scrubOutput removes any known secrets and common GitHub token / auth header
// patterns from subprocess output and caps the error preview length (T-03).
func scrubOutput(raw string, secrets ...string) string {
	out := raw
	for _, s := range secrets {
		if s != "" {
			out = strings.ReplaceAll(out, s, redactedMask)
		}
	}
	for _, re := range secretPatterns {
		out = re.ReplaceAllString(out, redactedMask)
	}
	out = strings.TrimSpace(out)
	if len(out) > maxErrOutputBytes {
		out = out[:maxErrOutputBytes] + "... [truncated]"
	}
	return out
}

// isGitUnauthorized reports whether git stderr indicates an HTTP 401 or
// authentication failure that should trigger a single token refresh via
// githubauth.DoWithRetry.
func isGitUnauthorized(output string) bool {
	lower := strings.ToLower(output)
	indicators := []string{
		"authentication failed",
		"invalid username or password",
		"the requested url returned error: 401",
		"http 401",
		"401 unauthorized",
		"could not read username",
		"terminal prompts disabled",
	}
	for _, ind := range indicators {
		if strings.Contains(lower, ind) {
			return true
		}
	}
	return false
}

// classifyGitErr wraps a failed git invocation with scrubbed output and maps
// context cancellation and authentication failures to their canonical sentinels.
func classifyGitErr(ctx context.Context, op string, runErr error, output string, secrets ...string) error {
	if ctx != nil && ctx.Err() != nil {
		return fmt.Errorf("%s: %w", op, ctx.Err())
	}
	if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", op, runErr)
	}

	cleaned := scrubOutput(output, secrets...)
	if cleaned == "" && runErr != nil {
		cleaned = scrubOutput(runErr.Error(), secrets...)
	}

	if isGitUnauthorized(output) {
		if cleaned != "" {
			return fmt.Errorf("%s: %w: %s", op, githubauth.ErrUnauthorized, cleaned)
		}
		return fmt.Errorf("%s: %w", op, githubauth.ErrUnauthorized)
	}

	if cleaned != "" {
		return fmt.Errorf("%s: %w: %s", op, ErrGitCommand, cleaned)
	}
	return fmt.Errorf("%s: %w", op, ErrGitCommand)
}
