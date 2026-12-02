package store

import "fmt"

// JobStatus represents a frozen Phase 0 job lifecycle state (RFC-001 / FR-02).
type JobStatus string

const (
	JobStatusQueued       JobStatus = "QUEUED"
	JobStatusProvisioning JobStatus = "PROVISIONING"
	JobStatusAnalyzing    JobStatus = "ANALYZING"
	JobStatusPatching     JobStatus = "PATCHING"
	JobStatusTesting      JobStatus = "TESTING"
	JobStatusPROpened     JobStatus = "PR_OPENED"
	JobStatusFailed       JobStatus = "FAILED"
	JobStatusTimeout      JobStatus = "TIMEOUT"
)

// TriggerType identifies the GitHub webhook event kind that created a job.
type TriggerType string

const (
	TriggerIssueLabel  TriggerType = "issue_label"
	TriggerWorkflowRun TriggerType = "workflow_run"
)

var allowedTransitions = map[JobStatus]map[JobStatus]struct{}{
	JobStatusQueued: {
		JobStatusProvisioning: {},
		JobStatusFailed:       {},
		JobStatusTimeout:      {},
	},
	JobStatusProvisioning: {
		JobStatusAnalyzing: {},
		JobStatusFailed:    {},
		JobStatusTimeout:   {},
	},
	JobStatusAnalyzing: {
		JobStatusPatching: {},
		JobStatusFailed:   {},
		JobStatusTimeout:  {},
	},
	JobStatusPatching: {
		JobStatusTesting: {},
		JobStatusFailed:  {},
		JobStatusTimeout: {},
	},
	JobStatusTesting: {
		JobStatusPatching: {},
		JobStatusPROpened: {},
		JobStatusFailed:   {},
		JobStatusTimeout:  {},
	},
	JobStatusPROpened: {},
	JobStatusFailed:   {},
	JobStatusTimeout:  {},
}

// AllJobStatuses returns all 8 frozen Phase 0 job statuses in lifecycle order.
func AllJobStatuses() []JobStatus {
	return []JobStatus{
		JobStatusQueued,
		JobStatusProvisioning,
		JobStatusAnalyzing,
		JobStatusPatching,
		JobStatusTesting,
		JobStatusPROpened,
		JobStatusFailed,
		JobStatusTimeout,
	}
}

// IsValid reports whether s is one of the 8 frozen job statuses.
func (s JobStatus) IsValid() bool {
	_, ok := allowedTransitions[s]
	return ok
}

// IsTerminal reports whether s is a terminal state with zero outgoing transitions.
func (s JobStatus) IsTerminal() bool {
	switch s {
	case JobStatusPROpened, JobStatusFailed, JobStatusTimeout:
		return true
	default:
		return false
	}
}

// IsActiveExecution reports whether s represents an actively executing worker phase
// whose heartbeat is tracked and checked by the reaper.
func (s JobStatus) IsActiveExecution() bool {
	switch s {
	case JobStatusProvisioning, JobStatusAnalyzing, JobStatusPatching, JobStatusTesting:
		return true
	default:
		return false
	}
}

// ValidateTransition verifies whether transitioning from -> to is permitted
// by the frozen Phase 0 job state machine (RFC-001 Section 4).
func ValidateTransition(from, to JobStatus) error {
	if !from.IsValid() {
		return fmt.Errorf("%w: unknown source status %q", ErrInvalidTransition, from)
	}
	if !to.IsValid() {
		return fmt.Errorf("%w: unknown target status %q", ErrInvalidTransition, to)
	}
	targets := allowedTransitions[from]
	if _, ok := targets[to]; !ok {
		return fmt.Errorf("%w: %s -> %s is not permitted", ErrInvalidTransition, from, to)
	}
	return nil
}

// IsValid reports whether t is a supported job trigger type.
func (t TriggerType) IsValid() bool {
	switch t {
	case TriggerIssueLabel, TriggerWorkflowRun:
		return true
	default:
		return false
	}
}
