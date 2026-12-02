package store_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/HaroldHF/Graft/internal/store"
)

func TestValidateTransitionMatrix(t *testing.T) {
	t.Parallel()

	allowed := map[store.JobStatus]map[store.JobStatus]bool{
		store.JobStatusQueued: {
			store.JobStatusProvisioning: true,
			store.JobStatusFailed:       true,
			store.JobStatusTimeout:      true,
		},
		store.JobStatusProvisioning: {
			store.JobStatusAnalyzing: true,
			store.JobStatusFailed:    true,
			store.JobStatusTimeout:   true,
		},
		store.JobStatusAnalyzing: {
			store.JobStatusPatching: true,
			store.JobStatusFailed:   true,
			store.JobStatusTimeout:  true,
		},
		store.JobStatusPatching: {
			store.JobStatusTesting: true,
			store.JobStatusFailed:  true,
			store.JobStatusTimeout: true,
		},
		store.JobStatusTesting: {
			store.JobStatusPatching: true,
			store.JobStatusPROpened: true,
			store.JobStatusFailed:   true,
			store.JobStatusTimeout:  true,
		},
		store.JobStatusPROpened: {},
		store.JobStatusFailed:   {},
		store.JobStatusTimeout:  {},
	}

	statuses := store.AllJobStatuses()
	if len(statuses) != 8 {
		t.Fatalf("AllJobStatuses() returned %d statuses, want 8", len(statuses))
	}

	for _, from := range statuses {
		for _, to := range statuses {
			wantOK := allowed[from][to]
			name := string(from) + "->" + string(to)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				err := store.ValidateTransition(from, to)
				if wantOK {
					if err != nil {
						t.Fatalf("ValidateTransition(%s, %s) unexpected error: %v", from, to, err)
					}
					return
				}
				if err == nil {
					t.Fatalf("ValidateTransition(%s, %s) expected error, got nil", from, to)
				}
				if !errors.Is(err, store.ErrInvalidTransition) {
					t.Errorf("ValidateTransition(%s, %s) err = %v, want errors.Is(ErrInvalidTransition)", from, to, err)
				}
				if !strings.Contains(err.Error(), "not permitted") {
					t.Errorf("ValidateTransition(%s, %s) err = %q, want substring %q", from, to, err.Error(), "not permitted")
				}
			})
		}
	}
}

func TestValidateTransitionUnknownStatuses(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		from          store.JobStatus
		to            store.JobStatus
		wantErrSubstr string
	}{
		{
			name:          "unknown source status",
			from:          store.JobStatus("RUNNING"),
			to:            store.JobStatusFailed,
			wantErrSubstr: "unknown source status",
		},
		{
			name:          "unknown target status",
			from:          store.JobStatusQueued,
			to:            store.JobStatus("DONE"),
			wantErrSubstr: "unknown target status",
		},
		{
			name:          "empty statuses",
			from:          "",
			to:            "",
			wantErrSubstr: "unknown source status",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := store.ValidateTransition(tc.from, tc.to)
			if err == nil {
				t.Fatalf("ValidateTransition(%q, %q) expected error, got nil", tc.from, tc.to)
			}
			if !errors.Is(err, store.ErrInvalidTransition) {
				t.Errorf("err = %v, want errors.Is(ErrInvalidTransition)", err)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Errorf("err = %q, want substring %q", err.Error(), tc.wantErrSubstr)
			}
		})
	}
}

func TestJobStatusPredicatesAndTriggerTypes(t *testing.T) {
	t.Parallel()

	for _, s := range store.AllJobStatuses() {
		if !s.IsValid() {
			t.Errorf("%q.IsValid() = false, want true", s)
		}
		wantTerminal := s == store.JobStatusPROpened || s == store.JobStatusFailed || s == store.JobStatusTimeout
		if s.IsTerminal() != wantTerminal {
			t.Errorf("%q.IsTerminal() = %v, want %v", s, s.IsTerminal(), wantTerminal)
		}
		wantActive := s == store.JobStatusProvisioning || s == store.JobStatusAnalyzing || s == store.JobStatusPatching || s == store.JobStatusTesting
		if s.IsActiveExecution() != wantActive {
			t.Errorf("%q.IsActiveExecution() = %v, want %v", s, s.IsActiveExecution(), wantActive)
		}
	}

	if store.JobStatus("INVALID").IsValid() {
		t.Error("JobStatus(\"INVALID\").IsValid() = true, want false")
	}
	if !store.TriggerIssueLabel.IsValid() {
		t.Error("TriggerIssueLabel.IsValid() = false, want true")
	}
	if !store.TriggerWorkflowRun.IsValid() {
		t.Error("TriggerWorkflowRun.IsValid() = false, want true")
	}
	if store.TriggerType("push").IsValid() {
		t.Error("TriggerType(\"push\").IsValid() = true, want false")
	}
}
