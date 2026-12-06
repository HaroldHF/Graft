package queue

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/HaroldHF/Graft/internal/store"
	"github.com/google/uuid"
)

const (
	fieldJobID          = "job_id"
	fieldInstallationID = "installation_id"
	fieldRepoFullName   = "repo_full_name"
	fieldTriggerType    = "trigger_type"
	fieldIssueNumber    = "issue_number"
	fieldWorkflowRunID  = "workflow_run_id"
	fieldBaseSHA        = "base_sha"
)

// JobMessage is the zero-secret job dispatch payload stored in Redis Stream graft:jobs.
// Raw GitHub installation tokens, private keys, and LLM API keys MUST NEVER be added
// to this struct (T-03, ADR-005).
type JobMessage struct {
	JobID          uuid.UUID         `json:"job_id"`
	InstallationID int64             `json:"installation_id"`
	RepoFullName   string            `json:"repo_full_name"`
	TriggerType    store.TriggerType `json:"trigger_type"`
	IssueNumber    *int64            `json:"issue_number,omitempty"`
	WorkflowRunID  *int64            `json:"workflow_run_id,omitempty"`
	BaseSHA        string            `json:"base_sha,omitempty"`
}

// Delivery represents a single Redis Stream entry decoded from a consumer group read.
type Delivery struct {
	StreamID string
	Message  JobMessage
}

// Validate checks JobMessage invariants and returns a normalized copy.
func (m JobMessage) Validate() (JobMessage, error) {
	if m.JobID == uuid.Nil {
		return JobMessage{}, fmt.Errorf("%w: job_id is required", ErrInvalidMessage)
	}
	if m.InstallationID <= 0 {
		return JobMessage{}, fmt.Errorf("%w: installation_id must be > 0", ErrInvalidMessage)
	}

	repoFullName, err := validateCleanField(fieldRepoFullName, m.RepoFullName, true)
	if err != nil {
		return JobMessage{}, err
	}
	if hasASCIIControlChar(m.RepoFullName) {
		return JobMessage{}, fmt.Errorf("%w: repo_full_name must not contain ASCII control characters", ErrInvalidMessage)
	}
	owner, repo, hasSlash := strings.Cut(repoFullName, "/")
	if !hasSlash || !isValidGitHubOwner(owner) || !isValidGitHubRepo(repo) {
		return JobMessage{}, fmt.Errorf("%w: repo_full_name must be in valid GitHub owner/repo format", ErrInvalidMessage)
	}

	if !m.TriggerType.IsValid() {
		return JobMessage{}, fmt.Errorf("%w: invalid trigger_type %q", ErrInvalidMessage, m.TriggerType)
	}

	var issueNum *int64
	var workflowRunID *int64
	switch m.TriggerType {
	case store.TriggerIssueLabel:
		if m.IssueNumber == nil || *m.IssueNumber <= 0 {
			return JobMessage{}, fmt.Errorf("%w: issue_number must be > 0 for issue_label trigger", ErrInvalidMessage)
		}
		if m.WorkflowRunID != nil {
			return JobMessage{}, fmt.Errorf("%w: workflow_run_id must be nil for issue_label trigger", ErrInvalidMessage)
		}
		v := *m.IssueNumber
		issueNum = &v
	case store.TriggerWorkflowRun:
		if m.WorkflowRunID == nil || *m.WorkflowRunID <= 0 {
			return JobMessage{}, fmt.Errorf("%w: workflow_run_id must be > 0 for workflow_run trigger", ErrInvalidMessage)
		}
		if m.IssueNumber != nil {
			return JobMessage{}, fmt.Errorf("%w: issue_number must be nil for workflow_run trigger", ErrInvalidMessage)
		}
		v := *m.WorkflowRunID
		workflowRunID = &v
	}

	baseSHA, err := validateCleanField(fieldBaseSHA, m.BaseSHA, false)
	if err != nil {
		return JobMessage{}, err
	}
	if baseSHA != "" && !isHexSHA(baseSHA) {
		return JobMessage{}, fmt.Errorf("%w: base_sha must be a valid hex commit SHA", ErrInvalidMessage)
	}

	return JobMessage{
		JobID:          m.JobID,
		InstallationID: m.InstallationID,
		RepoFullName:   repoFullName,
		TriggerType:    m.TriggerType,
		IssueNumber:    issueNum,
		WorkflowRunID:  workflowRunID,
		BaseSHA:        baseSHA,
	}, nil
}

// Encode serializes a validated JobMessage into an explicit zero-secret Redis Stream field map.
func EncodeJobMessage(msg JobMessage) (map[string]any, error) {
	clean, err := msg.Validate()
	if err != nil {
		return nil, err
	}

	fields := map[string]any{
		fieldJobID:          clean.JobID.String(),
		fieldInstallationID: strconv.FormatInt(clean.InstallationID, 10),
		fieldRepoFullName:   clean.RepoFullName,
		fieldTriggerType:    string(clean.TriggerType),
	}
	if clean.IssueNumber != nil {
		fields[fieldIssueNumber] = strconv.FormatInt(*clean.IssueNumber, 10)
	}
	if clean.WorkflowRunID != nil {
		fields[fieldWorkflowRunID] = strconv.FormatInt(*clean.WorkflowRunID, 10)
	}
	if clean.BaseSHA != "" {
		fields[fieldBaseSHA] = clean.BaseSHA
	}
	return fields, nil
}

// DecodeJobMessage parses and validates a Redis Stream field map into a JobMessage.
func DecodeJobMessage(values map[string]any) (JobMessage, error) {
	if len(values) == 0 {
		return JobMessage{}, fmt.Errorf("%w: empty stream entry", ErrInvalidMessage)
	}

	jobIDRaw, ok, err := readStringField(values, fieldJobID)
	if err != nil {
		return JobMessage{}, err
	}
	if !ok || strings.TrimSpace(jobIDRaw) == "" {
		return JobMessage{}, fmt.Errorf("%w: missing %s", ErrInvalidMessage, fieldJobID)
	}
	jobID, err := uuid.Parse(strings.TrimSpace(jobIDRaw))
	if err != nil {
		return JobMessage{}, fmt.Errorf("%w: invalid %s: %w", ErrInvalidMessage, fieldJobID, err)
	}

	installID, ok, err := readInt64Field(values, fieldInstallationID)
	if err != nil {
		return JobMessage{}, err
	}
	if !ok {
		return JobMessage{}, fmt.Errorf("%w: missing %s", ErrInvalidMessage, fieldInstallationID)
	}

	repoFullName, ok, err := readStringField(values, fieldRepoFullName)
	if err != nil {
		return JobMessage{}, err
	}
	if !ok {
		return JobMessage{}, fmt.Errorf("%w: missing %s", ErrInvalidMessage, fieldRepoFullName)
	}

	triggerRaw, ok, err := readStringField(values, fieldTriggerType)
	if err != nil {
		return JobMessage{}, err
	}
	if !ok {
		return JobMessage{}, fmt.Errorf("%w: missing %s", ErrInvalidMessage, fieldTriggerType)
	}

	var issueNum *int64
	if v, present, err := readInt64Field(values, fieldIssueNumber); err != nil {
		return JobMessage{}, err
	} else if present {
		issueNum = &v
	}

	var workflowRunID *int64
	if v, present, err := readInt64Field(values, fieldWorkflowRunID); err != nil {
		return JobMessage{}, err
	} else if present {
		workflowRunID = &v
	}

	baseSHA, _, err := readStringField(values, fieldBaseSHA)
	if err != nil {
		return JobMessage{}, err
	}

	msg := JobMessage{
		JobID:          jobID,
		InstallationID: installID,
		RepoFullName:   repoFullName,
		TriggerType:    store.TriggerType(strings.TrimSpace(triggerRaw)),
		IssueNumber:    issueNum,
		WorkflowRunID:  workflowRunID,
		BaseSHA:        baseSHA,
	}
	return msg.Validate()
}

func validateCleanField(name, val string, required bool) (string, error) {
	if strings.IndexByte(val, 0) >= 0 {
		return "", fmt.Errorf("%w: %s must not contain NUL bytes", ErrInvalidMessage, name)
	}
	if !utf8.ValidString(val) {
		return "", fmt.Errorf("%w: %s must be valid UTF-8", ErrInvalidMessage, name)
	}
	trimmed := strings.TrimSpace(val)
	if required && trimmed == "" {
		return "", fmt.Errorf("%w: %s is required", ErrInvalidMessage, name)
	}
	return trimmed, nil
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

// isValidGitHubOwner enforces ^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$.
func isValidGitHubOwner(owner string) bool {
	if len(owner) == 0 || len(owner) > 39 {
		return false
	}
	if !isASCIIAlphaNum(owner[0]) {
		return false
	}
	for i := 1; i < len(owner); i++ {
		b := owner[i]
		if !isASCIIAlphaNum(b) && b != '-' {
			return false
		}
	}
	return true
}

// isValidGitHubRepo enforces ^[A-Za-z0-9._-]{1,100}$ while rejecting ".", "..", and leading "-".
func isValidGitHubRepo(repo string) bool {
	if len(repo) == 0 || len(repo) > 100 {
		return false
	}
	if repo == "." || repo == ".." || repo[0] == '-' {
		return false
	}
	for i := 0; i < len(repo); i++ {
		b := repo[i]
		if !isASCIIAlphaNum(b) && b != '.' && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

func isHexSHA(s string) bool {
	if len(s) < 7 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func readStringField(values map[string]any, key string) (string, bool, error) {
	raw, exists := values[key]
	if !exists || raw == nil {
		return "", false, nil
	}
	switch v := raw.(type) {
	case string:
		return v, true, nil
	case []byte:
		return string(v), true, nil
	default:
		return "", false, fmt.Errorf("%w: field %s has unexpected type %T", ErrInvalidMessage, key, raw)
	}
}

func readInt64Field(values map[string]any, key string) (int64, bool, error) {
	raw, exists := values[key]
	if !exists || raw == nil {
		return 0, false, nil
	}
	switch v := raw.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return 0, false, nil
		}
		parsed, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil {
			return 0, false, fmt.Errorf("%w: invalid %s: %w", ErrInvalidMessage, key, err)
		}
		return parsed, true, nil
	case []byte:
		trimmed := strings.TrimSpace(string(v))
		if trimmed == "" {
			return 0, false, nil
		}
		parsed, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil {
			return 0, false, fmt.Errorf("%w: invalid %s: %w", ErrInvalidMessage, key, err)
		}
		return parsed, true, nil
	case int64:
		return v, true, nil
	case int:
		return int64(v), true, nil
	default:
		return 0, false, fmt.Errorf("%w: field %s has unexpected type %T", ErrInvalidMessage, key, raw)
	}
}
