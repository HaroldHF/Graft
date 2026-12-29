package agent

import (
	"context"
	"errors"
	"fmt"

	"github.com/HaroldHF/Graft/internal/llm"
	"github.com/HaroldHF/Graft/internal/sandbox"
	"github.com/HaroldHF/Graft/internal/store"
)

// Deterministic PostgreSQL jobs.error_code values recorded on terminal failures.
const (
	ErrorCodeProvisioningFailed = "PROVISIONING_FAILED"
	ErrorCodeAnalyzingFailed    = "ANALYZING_FAILED"
	ErrorCodeContextTruncated   = "CONTEXT_TRUNCATED"
	ErrorCodePatchFailed        = "PATCH_FAILED"
	ErrorCodeTestsFailed        = "TESTS_FAILED"
	ErrorCodeDiffValidation     = "DIFF_VALIDATION_FAILED"
	ErrorCodePRCreationFailed   = "PR_CREATION_FAILED"
	ErrorCodeJobTimeout         = "JOB_TIMEOUT"
	ErrorCodeJobInactive        = "JOB_INACTIVE"
	ErrorCodeInternal           = "INTERNAL_ERROR"
)

var (
	// ErrInvalidConfig indicates invalid Runner or client configuration.
	ErrInvalidConfig = errors.New("invalid agent configuration")
	// ErrInvalidInput indicates invalid runtime arguments or repository configuration.
	ErrInvalidInput = errors.New("invalid agent input")
	// ErrJobTimeout indicates a job exceeded its configured max_job_timeout.
	ErrJobTimeout = errors.New("job execution timed out")
	// ErrJobInactive indicates the job lost active ownership (e.g., reaped to TIMEOUT).
	ErrJobInactive = errors.New("job is no longer active")
	// ErrRetriesExhausted indicates bounded test or patch retries were exhausted.
	ErrRetriesExhausted = errors.New("agent retries exhausted")
	// ErrNoPatchProduced indicates the model finished or hit turn caps without producing an edit.
	ErrNoPatchProduced = errors.New("agent produced no code changes")
	// ErrDiffRejected indicates post-test diff re-validation rejected the sandbox patch.
	ErrDiffRejected = errors.New("post-test diff validation rejected patch")
	// ErrGitHubAPI indicates a GitHub REST API request failed.
	ErrGitHubAPI = errors.New("github api request failed")
)

// PhaseError associates a failure with the lifecycle phase and deterministic error code.
type PhaseError struct {
	Phase   store.JobStatus
	Code    string
	Message string
	Err     error
}

// Error returns a concise, sanitized description of the phase failure.
func (e *PhaseError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return fmt.Sprintf("%s (%s): %s", e.Phase, e.Code, e.Message)
	}
	if e.Err != nil {
		return fmt.Sprintf("%s (%s): %v", e.Phase, e.Code, e.Err)
	}
	return fmt.Sprintf("%s (%s)", e.Phase, e.Code)
}

// Unwrap exposes the underlying sentinel error for errors.Is / errors.AsType.
func (e *PhaseError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func newPhaseError(phase store.JobStatus, code, msg string, err error) *PhaseError {
	return &PhaseError{
		Phase:   phase,
		Code:    code,
		Message: RedactAndTruncate(msg, 1024),
		Err:     err,
	}
}

func classifyTerminalError(err error, currentPhase store.JobStatus) (store.JobStatus, string, string) {
	if err == nil {
		return store.JobStatusFailed, ErrorCodeInternal, "unknown error"
	}

	if pe, ok := errors.AsType[*PhaseError](err); ok {
		status := store.JobStatusFailed
		if pe.Code == ErrorCodeJobTimeout || errors.Is(pe, ErrJobTimeout) {
			status = store.JobStatusTimeout
		}
		msg := pe.Message
		if msg == "" {
			msg = pe.Error()
		}
		return status, pe.Code, RedactAndTruncate(msg, 1024)
	}

	switch {
	case errors.Is(err, ErrJobTimeout), errors.Is(err, context.DeadlineExceeded), errors.Is(err, sandbox.ErrExecTimeout):
		return store.JobStatusTimeout, ErrorCodeJobTimeout, RedactAndTruncate(err.Error(), 1024)
	case errors.Is(err, ErrJobInactive):
		return store.JobStatusTimeout, ErrorCodeJobInactive, RedactAndTruncate(err.Error(), 1024)
	case errors.Is(err, llm.ErrPromptTruncated):
		return store.JobStatusFailed, ErrorCodeContextTruncated, RedactAndTruncate(err.Error(), 1024)
	case errors.Is(err, ErrDiffRejected):
		return store.JobStatusFailed, ErrorCodeDiffValidation, RedactAndTruncate(err.Error(), 1024)
	}

	code := defaultCodeForPhase(currentPhase)
	return store.JobStatusFailed, code, RedactAndTruncate(err.Error(), 1024)
}

func defaultCodeForPhase(phase store.JobStatus) string {
	switch phase {
	case store.JobStatusProvisioning:
		return ErrorCodeProvisioningFailed
	case store.JobStatusAnalyzing:
		return ErrorCodeAnalyzingFailed
	case store.JobStatusPatching:
		return ErrorCodePatchFailed
	case store.JobStatusTesting:
		return ErrorCodeTestsFailed
	default:
		return ErrorCodeInternal
	}
}
