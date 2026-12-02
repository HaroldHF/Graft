package store

import (
	"encoding/json"
	"time"

	"github.com/HaroldHF/Graft/internal/store/db"
	"github.com/google/uuid"
)

// Repository represents a registered GitHub repository and its execution profile.
type Repository struct {
	ID               uuid.UUID
	GitHubRepoID     int64
	FullName         string
	InstallationID   int64
	DefaultBranch    string
	SandboxImage     string
	TestCmd          string
	MaxJobTimeoutSec *int32
	Enabled          bool
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// UpsertRepositoryParams configures creation or update of a repository record.
type UpsertRepositoryParams struct {
	GitHubRepoID     int64
	FullName         string
	InstallationID   int64
	DefaultBranch    string
	SandboxImage     string
	TestCmd          string
	MaxJobTimeoutSec *int32
	Enabled          bool
}

// Job represents an automated issue-patching job tracked in PostgreSQL.
type Job struct {
	ID            uuid.UUID
	RepositoryID  uuid.UUID
	DeliveryID    string
	TriggerType   TriggerType
	IssueNumber   *int64
	WorkflowRunID *int64
	BaseSHA       string
	Status        JobStatus
	Attempt       int32
	PRURL         string
	ErrorCode     string
	ErrorMessage  string
	HeartbeatAt   *time.Time
	StartedAt     *time.Time
	FinishedAt    *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// RegisterWebhookJobParams provides inputs to atomically deduplicate a webhook
// delivery, create a QUEUED job, and record the initial audit event.
type RegisterWebhookJobParams struct {
	DeliveryID    string
	EventType     string
	RepositoryID  uuid.UUID
	TriggerType   TriggerType
	IssueNumber   *int64
	WorkflowRunID *int64
	BaseSHA       string
	Payload       json.RawMessage
	Now           time.Time
}

// TransitionJobParams provides inputs to atomically transition a job's status
// and append an audit row to job_events.
type TransitionJobParams struct {
	JobID              uuid.UUID
	ExpectedFromStatus *JobStatus
	ExpectedAttempt    *int32
	ToStatus           JobStatus
	EventType          string
	BaseSHA            string
	PRURL              string
	ErrorCode          string
	ErrorMessage       string
	Payload            json.RawMessage
	Now                time.Time
}

// JobEvent represents an immutable audit trail entry for a job state change.
type JobEvent struct {
	ID         int64
	JobID      uuid.UUID
	FromStatus *JobStatus
	ToStatus   JobStatus
	EventType  string
	Payload    json.RawMessage
	CreatedAt  time.Time
}

func fromDBRepository(r db.Repository) Repository {
	return Repository{
		ID:               r.ID,
		GitHubRepoID:     r.GithubRepoID,
		FullName:         r.FullName,
		InstallationID:   r.InstallationID,
		DefaultBranch:    r.DefaultBranch,
		SandboxImage:     r.SandboxImage,
		TestCmd:          r.TestCmd,
		MaxJobTimeoutSec: r.MaxJobTimeoutSec,
		Enabled:          r.Enabled,
		CreatedAt:        r.CreatedAt,
		UpdatedAt:        r.UpdatedAt,
	}
}

func fromDBJob(j db.Job) Job {
	return Job{
		ID:            j.ID,
		RepositoryID:  j.RepositoryID,
		DeliveryID:    j.DeliveryID,
		TriggerType:   TriggerType(j.TriggerType),
		IssueNumber:   j.IssueNumber,
		WorkflowRunID: j.WorkflowRunID,
		BaseSHA:       j.BaseSha,
		Status:        JobStatus(j.Status),
		Attempt:       j.Attempt,
		PRURL:         j.PrUrl,
		ErrorCode:     j.ErrorCode,
		ErrorMessage:  j.ErrorMessage,
		HeartbeatAt:   j.HeartbeatAt,
		StartedAt:     j.StartedAt,
		FinishedAt:    j.FinishedAt,
		CreatedAt:     j.CreatedAt,
		UpdatedAt:     j.UpdatedAt,
	}
}

func fromDBJobEvent(e db.JobEvent) JobEvent {
	var from *JobStatus
	if e.FromStatus != nil {
		s := JobStatus(*e.FromStatus)
		from = &s
	}
	return JobEvent{
		ID:         e.ID,
		JobID:      e.JobID,
		FromStatus: from,
		ToStatus:   JobStatus(e.ToStatus),
		EventType:  e.EventType,
		Payload:    e.Payload,
		CreatedAt:  e.CreatedAt,
	}
}
