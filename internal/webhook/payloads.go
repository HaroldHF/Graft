package webhook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/HaroldHF/Graft/internal/store"
)

const (
	eventPing        = "ping"
	eventIssues      = "issues"
	eventWorkflowRun = "workflow_run"
)

var errInvalidPayload = errors.New("invalid webhook payload")

type parsedTrigger struct {
	ignored        bool
	ignoreReason   string
	action         string
	triggerType    store.TriggerType
	githubRepoID   int64
	repoFullName   string
	installationID int64
	issueNumber    *int64
	workflowRunID  *int64
	baseSHA        string
}

type githubRepository struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
}

type githubInstallation struct {
	ID int64 `json:"id"`
}

type issuesWebhookPayload struct {
	Action string `json:"action"`
	Label  *struct {
		Name string `json:"name"`
	} `json:"label"`
	Issue *struct {
		Number int64 `json:"number"`
	} `json:"issue"`
	Repository   *githubRepository   `json:"repository"`
	Installation *githubInstallation `json:"installation"`
}

type workflowRunPullRequest struct {
	Head *struct {
		Repo *githubRepository `json:"repo"`
	} `json:"head"`
}

type workflowRunWebhookPayload struct {
	Action      string `json:"action"`
	WorkflowRun *struct {
		ID             int64                    `json:"id"`
		Event          string                   `json:"event"`
		Conclusion     string                   `json:"conclusion"`
		HeadSHA        string                   `json:"head_sha"`
		HeadRepository *githubRepository        `json:"head_repository"`
		PullRequests   []workflowRunPullRequest `json:"pull_requests"`
	} `json:"workflow_run"`
	Repository   *githubRepository   `json:"repository"`
	Installation *githubInstallation `json:"installation"`
}

func parseTrigger(event string, body []byte, triggerLabel string) (parsedTrigger, error) {
	switch event {
	case eventPing:
		return parsedTrigger{ignored: true, ignoreReason: "ping"}, nil
	case eventIssues:
		return parseIssuesTrigger(body, triggerLabel)
	case eventWorkflowRun:
		return parseWorkflowRunTrigger(body)
	default:
		return parsedTrigger{ignored: true, ignoreReason: "unsupported_event"}, nil
	}
}

func parseIssuesTrigger(body []byte, triggerLabel string) (parsedTrigger, error) {
	if !isJSONObject(body) {
		return parsedTrigger{}, fmt.Errorf("%w: issues payload must be a JSON object", errInvalidPayload)
	}
	var p issuesWebhookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return parsedTrigger{}, fmt.Errorf("%w: decode issues payload: %w", errInvalidPayload, err)
	}
	if p.Action != "labeled" {
		return parsedTrigger{ignored: true, ignoreReason: "unsupported_action"}, nil
	}
	if p.Label == nil || strings.TrimSpace(p.Label.Name) != triggerLabel {
		return parsedTrigger{ignored: true, ignoreReason: "label_mismatch"}, nil
	}
	if p.Repository == nil || p.Repository.ID <= 0 || strings.TrimSpace(p.Repository.FullName) == "" {
		return parsedTrigger{}, fmt.Errorf("%w: missing repository metadata", errInvalidPayload)
	}
	if p.Issue == nil || p.Issue.Number <= 0 {
		return parsedTrigger{}, fmt.Errorf("%w: missing or invalid issue number", errInvalidPayload)
	}

	issueNum := p.Issue.Number
	var installID int64
	if p.Installation != nil {
		installID = p.Installation.ID
	}

	return parsedTrigger{
		action:         p.Action,
		triggerType:    store.TriggerIssueLabel,
		githubRepoID:   p.Repository.ID,
		repoFullName:   strings.TrimSpace(p.Repository.FullName),
		installationID: installID,
		issueNumber:    &issueNum,
	}, nil
}

func parseWorkflowRunTrigger(body []byte) (parsedTrigger, error) {
	if !isJSONObject(body) {
		return parsedTrigger{}, fmt.Errorf("%w: workflow_run payload must be a JSON object", errInvalidPayload)
	}
	var p workflowRunWebhookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return parsedTrigger{}, fmt.Errorf("%w: decode workflow_run payload: %w", errInvalidPayload, err)
	}
	if p.Action != "completed" {
		return parsedTrigger{ignored: true, ignoreReason: "unsupported_action"}, nil
	}
	if p.WorkflowRun == nil {
		return parsedTrigger{}, fmt.Errorf("%w: missing workflow_run object", errInvalidPayload)
	}
	if p.WorkflowRun.Conclusion != "failure" {
		return parsedTrigger{ignored: true, ignoreReason: "non_failure_conclusion"}, nil
	}
	if p.Repository == nil || p.Repository.ID <= 0 || strings.TrimSpace(p.Repository.FullName) == "" {
		return parsedTrigger{}, fmt.Errorf("%w: missing repository metadata", errInvalidPayload)
	}
	// Fail-closed fork guard (FR-01, T-11): reject pull_request_target workflows,
	// missing or mismatched head_repository, and any PR whose head repo differs from base.
	if strings.EqualFold(strings.TrimSpace(p.WorkflowRun.Event), "pull_request_target") {
		return parsedTrigger{ignored: true, ignoreReason: "external_fork"}, nil
	}
	if p.WorkflowRun.HeadRepository == nil || p.WorkflowRun.HeadRepository.ID <= 0 ||
		p.WorkflowRun.HeadRepository.ID != p.Repository.ID {
		return parsedTrigger{ignored: true, ignoreReason: "external_fork"}, nil
	}
	for _, pr := range p.WorkflowRun.PullRequests {
		if pr.Head == nil || pr.Head.Repo == nil || pr.Head.Repo.ID <= 0 || pr.Head.Repo.ID != p.Repository.ID {
			return parsedTrigger{ignored: true, ignoreReason: "external_fork"}, nil
		}
	}
	if p.WorkflowRun.ID <= 0 {
		return parsedTrigger{}, fmt.Errorf("%w: missing or invalid workflow_run id", errInvalidPayload)
	}
	baseSHA := strings.TrimSpace(p.WorkflowRun.HeadSHA)
	if !isHexSHA(baseSHA) {
		return parsedTrigger{}, fmt.Errorf("%w: missing or invalid workflow_run head_sha", errInvalidPayload)
	}

	runID := p.WorkflowRun.ID
	var installID int64
	if p.Installation != nil {
		installID = p.Installation.ID
	}

	return parsedTrigger{
		action:         p.Action,
		triggerType:    store.TriggerWorkflowRun,
		githubRepoID:   p.Repository.ID,
		repoFullName:   strings.TrimSpace(p.Repository.FullName),
		installationID: installID,
		workflowRunID:  &runID,
		baseSHA:        baseSHA,
	}, nil
}

func isJSONObject(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	return len(trimmed) > 0 && trimmed[0] == '{'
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
