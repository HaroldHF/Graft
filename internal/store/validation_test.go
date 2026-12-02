package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/store/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestBuildPoolConfigDefaultsAndOverrides(t *testing.T) {
	t.Parallel()

	t.Run("applies Graft pool defaults when omitted from URL DSN", func(t *testing.T) {
		t.Parallel()
		cfg, err := buildPoolConfig(config.DSN("postgres://graft:pass@localhost:5432/graft?sslmode=disable"))
		if err != nil {
			t.Fatalf("buildPoolConfig() unexpected error: %v", err)
		}
		if cfg.MaxConnLifetime != defaultMaxConnLifetime {
			t.Errorf("MaxConnLifetime = %v, want %v", cfg.MaxConnLifetime, defaultMaxConnLifetime)
		}
		if cfg.MaxConnIdleTime != defaultMaxConnIdleTime {
			t.Errorf("MaxConnIdleTime = %v, want %v", cfg.MaxConnIdleTime, defaultMaxConnIdleTime)
		}
		if cfg.HealthCheckPeriod != defaultHealthCheckPeriod {
			t.Errorf("HealthCheckPeriod = %v, want %v", cfg.HealthCheckPeriod, defaultHealthCheckPeriod)
		}
	})

	t.Run("preserves explicit URL query overrides", func(t *testing.T) {
		t.Parallel()
		cfg, err := buildPoolConfig(config.DSN(
			"postgres://graft:pass@localhost:5432/graft?sslmode=disable&pool_max_conn_lifetime=12m&pool_max_conn_idle_time=2m&pool_health_check_period=15s",
		))
		if err != nil {
			t.Fatalf("buildPoolConfig() unexpected error: %v", err)
		}
		if cfg.MaxConnLifetime != 12*time.Minute {
			t.Errorf("MaxConnLifetime = %v, want 12m", cfg.MaxConnLifetime)
		}
		if cfg.MaxConnIdleTime != 2*time.Minute {
			t.Errorf("MaxConnIdleTime = %v, want 2m", cfg.MaxConnIdleTime)
		}
		if cfg.HealthCheckPeriod != 15*time.Second {
			t.Errorf("HealthCheckPeriod = %v, want 15s", cfg.HealthCheckPeriod)
		}
	})

	t.Run("applies defaults and preserves overrides for key-value DSN", func(t *testing.T) {
		t.Parallel()
		cfgDefault, err := buildPoolConfig(config.DSN("host=localhost port=5432 dbname=graft user=graft"))
		if err != nil {
			t.Fatalf("buildPoolConfig(kv default) unexpected error: %v", err)
		}
		if cfgDefault.MaxConnLifetime != defaultMaxConnLifetime ||
			cfgDefault.MaxConnIdleTime != defaultMaxConnIdleTime ||
			cfgDefault.HealthCheckPeriod != defaultHealthCheckPeriod {
			t.Errorf("kv defaults mismatch: (%v, %v, %v)", cfgDefault.MaxConnLifetime, cfgDefault.MaxConnIdleTime, cfgDefault.HealthCheckPeriod)
		}

		cfgOverride, err := buildPoolConfig(config.DSN(
			"host=localhost port=5432 dbname=graft user=graft pool_max_conn_lifetime=45m pool_max_conn_idle_time=9m pool_health_check_period=20s",
		))
		if err != nil {
			t.Fatalf("buildPoolConfig(kv override) unexpected error: %v", err)
		}
		if cfgOverride.MaxConnLifetime != 45*time.Minute ||
			cfgOverride.MaxConnIdleTime != 9*time.Minute ||
			cfgOverride.HealthCheckPeriod != 20*time.Second {
			t.Errorf("kv overrides mismatch: (%v, %v, %v)", cfgOverride.MaxConnLifetime, cfgOverride.MaxConnIdleTime, cfgOverride.HealthCheckPeriod)
		}
	})
}

func TestValidateUpsertRepositoryParams(t *testing.T) {
	t.Parallel()

	badTimeout := int32(0)
	tooLargeTimeout := MaxAllowedJobTimeoutSec + 1
	goodTimeout := int32(300)

	cases := []struct {
		name          string
		params        UpsertRepositoryParams
		wantErrSubstr string
		wantBranch    string
	}{
		{
			name: "valid with default branch fallback",
			params: UpsertRepositoryParams{
				GitHubRepoID:     10,
				FullName:         "org/repo",
				InstallationID:   20,
				TestCmd:          "go test ./...",
				MaxJobTimeoutSec: &goodTimeout,
			},
			wantBranch: "main",
		},
		{
			name: "non-positive github_repo_id",
			params: UpsertRepositoryParams{
				GitHubRepoID:   0,
				FullName:       "org/repo",
				InstallationID: 20,
				TestCmd:        "go test ./...",
			},
			wantErrSubstr: "github_repo_id must be > 0",
		},
		{
			name: "missing full_name",
			params: UpsertRepositoryParams{
				GitHubRepoID:   10,
				FullName:       "   ",
				InstallationID: 20,
				TestCmd:        "go test ./...",
			},
			wantErrSubstr: "full_name is required",
		},
		{
			name: "NUL byte in full_name",
			params: UpsertRepositoryParams{
				GitHubRepoID:   10,
				FullName:       "org/repo\x00evil",
				InstallationID: 20,
				TestCmd:        "go test ./...",
			},
			wantErrSubstr: "full_name must not contain NUL bytes",
		},
		{
			name: "invalid UTF-8 in test_cmd",
			params: UpsertRepositoryParams{
				GitHubRepoID:   10,
				FullName:       "org/repo",
				InstallationID: 20,
				TestCmd:        string([]byte{0xff, 0xfe}),
			},
			wantErrSubstr: "test_cmd must be valid UTF-8",
		},
		{
			name: "NUL byte in default_branch",
			params: UpsertRepositoryParams{
				GitHubRepoID:   10,
				FullName:       "org/repo",
				InstallationID: 20,
				DefaultBranch:  "main\x00",
				TestCmd:        "go test ./...",
			},
			wantErrSubstr: "default_branch must not contain NUL bytes",
		},
		{
			name: "NUL byte in sandbox_image",
			params: UpsertRepositoryParams{
				GitHubRepoID:   10,
				FullName:       "org/repo",
				InstallationID: 20,
				SandboxImage:   "alpine\x00:3.21",
				TestCmd:        "go test ./...",
			},
			wantErrSubstr: "sandbox_image must not contain NUL bytes",
		},
		{
			name: "non-positive installation_id",
			params: UpsertRepositoryParams{
				GitHubRepoID:   10,
				FullName:       "org/repo",
				InstallationID: 0,
				TestCmd:        "go test ./...",
			},
			wantErrSubstr: "installation_id must be > 0",
		},
		{
			name: "missing test_cmd",
			params: UpsertRepositoryParams{
				GitHubRepoID:   10,
				FullName:       "org/repo",
				InstallationID: 20,
				TestCmd:        "",
			},
			wantErrSubstr: "test_cmd is required",
		},
		{
			name: "non-positive max_job_timeout_sec",
			params: UpsertRepositoryParams{
				GitHubRepoID:     10,
				FullName:         "org/repo",
				InstallationID:   20,
				TestCmd:          "go test ./...",
				MaxJobTimeoutSec: &badTimeout,
			},
			wantErrSubstr: "max_job_timeout_sec must be between 1 and 86400",
		},
		{
			name: "excessive max_job_timeout_sec",
			params: UpsertRepositoryParams{
				GitHubRepoID:     10,
				FullName:         "org/repo",
				InstallationID:   20,
				TestCmd:          "go test ./...",
				MaxJobTimeoutSec: &tooLargeTimeout,
			},
			wantErrSubstr: "max_job_timeout_sec must be between 1 and 86400",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, branch, _, _, err := validateUpsertRepositoryParams(tc.params)
			if tc.wantErrSubstr != "" {
				if !errors.Is(err, ErrInvalidInput) {
					t.Fatalf("err = %v, want errors.Is(ErrInvalidInput)", err)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if branch != tc.wantBranch {
				t.Errorf("branch = %q, want %q", branch, tc.wantBranch)
			}
		})
	}
}

func TestValidateRegisterWebhookJobParams(t *testing.T) {
	t.Parallel()

	repoID := uuid.New()
	pos := int64(5)
	zero := int64(0)

	cases := []struct {
		name          string
		params        RegisterWebhookJobParams
		wantErrSubstr string
	}{
		{
			name: "valid issue_label defaults empty payload",
			params: RegisterWebhookJobParams{
				DeliveryID:   "deliv-1",
				EventType:    "issues",
				RepositoryID: repoID,
				TriggerType:  TriggerIssueLabel,
				IssueNumber:  &pos,
			},
		},
		{
			name: "valid workflow_run",
			params: RegisterWebhookJobParams{
				DeliveryID:    "deliv-2",
				EventType:     "workflow_run",
				RepositoryID:  repoID,
				TriggerType:   TriggerWorkflowRun,
				WorkflowRunID: &pos,
				Payload:       json.RawMessage(`{"run":5}`),
			},
		},
		{
			name: "valid payload with escaped backslash before u0000",
			params: RegisterWebhookJobParams{
				DeliveryID:   "deliv-2b",
				EventType:    "issues",
				RepositoryID: repoID,
				TriggerType:  TriggerIssueLabel,
				IssueNumber:  &pos,
				Payload:      json.RawMessage(`{"literal":"\\u0000"}`),
			},
		},
		{
			name: "empty delivery_id",
			params: RegisterWebhookJobParams{
				EventType:    "issues",
				RepositoryID: repoID,
				TriggerType:  TriggerIssueLabel,
				IssueNumber:  &pos,
			},
			wantErrSubstr: "delivery_id is required",
		},
		{
			name: "NUL byte in delivery_id",
			params: RegisterWebhookJobParams{
				DeliveryID:   "deliv\x00-1",
				EventType:    "issues",
				RepositoryID: repoID,
				TriggerType:  TriggerIssueLabel,
				IssueNumber:  &pos,
			},
			wantErrSubstr: "delivery_id must not contain NUL bytes",
		},
		{
			name: "NUL byte in base_sha",
			params: RegisterWebhookJobParams{
				DeliveryID:   "deliv-sha",
				EventType:    "issues",
				RepositoryID: repoID,
				TriggerType:  TriggerIssueLabel,
				IssueNumber:  &pos,
				BaseSHA:      "abc\x00def",
			},
			wantErrSubstr: "base_sha must not contain NUL bytes",
		},
		{
			name: "empty event_type",
			params: RegisterWebhookJobParams{
				DeliveryID:   "deliv-3",
				RepositoryID: repoID,
				TriggerType:  TriggerIssueLabel,
				IssueNumber:  &pos,
			},
			wantErrSubstr: "event_type is required",
		},
		{
			name: "nil repository_id",
			params: RegisterWebhookJobParams{
				DeliveryID:  "deliv-4",
				EventType:   "issues",
				TriggerType: TriggerIssueLabel,
				IssueNumber: &pos,
			},
			wantErrSubstr: "repository_id is required",
		},
		{
			name: "invalid trigger_type",
			params: RegisterWebhookJobParams{
				DeliveryID:   "deliv-5",
				EventType:    "push",
				RepositoryID: repoID,
				TriggerType:  TriggerType("push"),
			},
			wantErrSubstr: "invalid trigger_type",
		},
		{
			name: "issue_label missing issue_number",
			params: RegisterWebhookJobParams{
				DeliveryID:   "deliv-6",
				EventType:    "issues",
				RepositoryID: repoID,
				TriggerType:  TriggerIssueLabel,
				IssueNumber:  &zero,
			},
			wantErrSubstr: "issue_number must be > 0",
		},
		{
			name: "issue_label rejects non-nil workflow_run_id",
			params: RegisterWebhookJobParams{
				DeliveryID:    "deliv-6b",
				EventType:     "issues",
				RepositoryID:  repoID,
				TriggerType:   TriggerIssueLabel,
				IssueNumber:   &pos,
				WorkflowRunID: &pos,
			},
			wantErrSubstr: "workflow_run_id must be nil for issue_label trigger",
		},
		{
			name: "workflow_run missing workflow_run_id",
			params: RegisterWebhookJobParams{
				DeliveryID:    "deliv-7",
				EventType:     "workflow_run",
				RepositoryID:  repoID,
				TriggerType:   TriggerWorkflowRun,
				WorkflowRunID: &zero,
			},
			wantErrSubstr: "workflow_run_id must be > 0",
		},
		{
			name: "workflow_run rejects non-nil issue_number",
			params: RegisterWebhookJobParams{
				DeliveryID:    "deliv-7b",
				EventType:     "workflow_run",
				RepositoryID:  repoID,
				TriggerType:   TriggerWorkflowRun,
				IssueNumber:   &pos,
				WorkflowRunID: &pos,
			},
			wantErrSubstr: "issue_number must be nil for workflow_run trigger",
		},
		{
			name: "invalid json payload",
			params: RegisterWebhookJobParams{
				DeliveryID:   "deliv-8",
				EventType:    "issues",
				RepositoryID: repoID,
				TriggerType:  TriggerIssueLabel,
				IssueNumber:  &pos,
				Payload:      json.RawMessage(`{invalid`),
			},
			wantErrSubstr: "invalid event payload",
		},
		{
			name: "json payload with unicode NUL escape in value rejected",
			params: RegisterWebhookJobParams{
				DeliveryID:   "deliv-9",
				EventType:    "issues",
				RepositoryID: repoID,
				TriggerType:  TriggerIssueLabel,
				IssueNumber:  &pos,
				Payload:      json.RawMessage(`{"msg":"bad\u0000str"}`),
			},
			wantErrSubstr: "NUL escapes",
		},
		{
			name: "json payload with unicode NUL escape in key rejected",
			params: RegisterWebhookJobParams{
				DeliveryID:   "deliv-10",
				EventType:    "issues",
				RepositoryID: repoID,
				TriggerType:  TriggerIssueLabel,
				IssueNumber:  &pos,
				Payload:      json.RawMessage(`{"bad\u0000key":1}`),
			},
			wantErrSubstr: "NUL escapes",
		},
		{
			name: "json payload exceeding 256 KiB rejected",
			params: RegisterWebhookJobParams{
				DeliveryID:   "deliv-11",
				EventType:    "issues",
				RepositoryID: repoID,
				TriggerType:  TriggerIssueLabel,
				IssueNumber:  &pos,
				Payload:      json.RawMessage(`{"big":"` + strings.Repeat("a", maxPayloadBytes) + `"}`),
			},
			wantErrSubstr: "exceeds",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, _, payload, err := validateRegisterWebhookJobParams(tc.params)
			if tc.wantErrSubstr != "" {
				if !errors.Is(err, ErrInvalidInput) {
					t.Fatalf("err = %v, want errors.Is(ErrInvalidInput)", err)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !json.Valid(payload) {
				t.Errorf("returned payload %q is not valid JSON", string(payload))
			}
		})
	}
}

func TestValidateTransitionJobParamsAndSanitizeErrorMessage(t *testing.T) {
	t.Parallel()

	jobID := uuid.New()
	badStatus := JobStatus("BOGUS")
	zeroAttempt := int32(0)

	cases := []struct {
		name          string
		params        TransitionJobParams
		wantErrSubstr string
	}{
		{
			name: "invalid expected_from_status",
			params: TransitionJobParams{
				JobID:              jobID,
				ExpectedFromStatus: &badStatus,
				ToStatus:           JobStatusProvisioning,
			},
			wantErrSubstr: "unknown expected_from_status",
		},
		{
			name: "invalid expected_attempt < 1",
			params: TransitionJobParams{
				JobID:           jobID,
				ExpectedAttempt: &zeroAttempt,
				ToStatus:        JobStatusProvisioning,
			},
			wantErrSubstr: "expected_attempt must be >= 1",
		},
		{
			name: "PR_OPENED missing pr_url",
			params: TransitionJobParams{
				JobID:    jobID,
				ToStatus: JobStatusPROpened,
			},
			wantErrSubstr: "pr_url is required",
		},
		{
			name: "PR_OPENED non-https pr_url",
			params: TransitionJobParams{
				JobID:    jobID,
				ToStatus: JobStatusPROpened,
				PRURL:    "http://github.com/org/repo/pull/1",
			},
			wantErrSubstr: "valid https:// URL",
		},
		{
			name: "PR_OPENED embedded userinfo rejected",
			params: TransitionJobParams{
				JobID:    jobID,
				ToStatus: JobStatusPROpened,
				PRURL:    "https://token@github.com/org/repo/pull/1",
			},
			wantErrSubstr: "valid https:// URL",
		},
		{
			name: "PR_OPENED valid https URL passes",
			params: TransitionJobParams{
				JobID:    jobID,
				ToStatus: JobStatusPROpened,
				PRURL:    "https://github.com/org/repo/pull/42",
			},
		},
		{
			name: "NUL byte in error_code rejected",
			params: TransitionJobParams{
				JobID:     jobID,
				ToStatus:  JobStatusFailed,
				ErrorCode: "BAD\x00CODE",
			},
			wantErrSubstr: "error_code must not contain NUL bytes",
		},
		{
			name: "FAILED sanitizes NUL and invalid UTF-8 in ErrorMessage without failing",
			params: TransitionJobParams{
				JobID:        jobID,
				ToStatus:     JobStatusFailed,
				ErrorCode:    "TEST_FAIL",
				ErrorMessage: "fail\x00-" + string([]byte{0xff, 0xfe}) + "-" + strings.Repeat("é", 5000),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cleaned, _, err := validateTransitionJobParams(tc.params)
			if tc.wantErrSubstr != "" {
				if !errors.Is(err, ErrInvalidInput) {
					t.Fatalf("err = %v, want errors.Is(ErrInvalidInput)", err)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(cleaned.ErrorMessage) > maxErrorMessageBytes {
				t.Errorf("len(ErrorMessage) = %d, want <= %d", len(cleaned.ErrorMessage), maxErrorMessageBytes)
			}
			if strings.ContainsRune(cleaned.ErrorMessage, '\x00') {
				t.Errorf("ErrorMessage still contains NUL byte")
			}
			if !utf8.ValidString(cleaned.ErrorMessage) {
				t.Errorf("ErrorMessage is not valid UTF-8")
			}
		})
	}

	if _, err := resolveListEventsLimit(0); err != nil {
		t.Fatalf("resolveListEventsLimit(0) error: %v", err)
	}
	if _, err := resolveListEventsLimit(maxListEventsLimit + 1); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("resolveListEventsLimit(>2000) err = %v, want ErrInvalidInput", err)
	}
}

func TestSanitizeConnErrorAndStoreSanitizeErr(t *testing.T) {
	t.Parallel()

	sentinelUnderlying := errors.New("raw pgx dial failure")

	cases := []struct {
		name         string
		rawErr       error
		dsn          config.DSN
		parsedPass   string
		wantCtxErr   error
		forbidden    []string
		wantSubstr   string
		rejectUnwrap error
	}{
		{
			name:         "scrubs percent-encoded password and preserves context.Canceled",
			rawErr:       fmt.Errorf("%w: %w: p%%40ss and p@ss", context.Canceled, sentinelUnderlying),
			dsn:          config.DSN("postgres://graft:p%40ss@db.internal:5432/graft"),
			parsedPass:   "p@ss",
			wantCtxErr:   context.Canceled,
			forbidden:    []string{"p%40ss", "p@ss"},
			wantSubstr:   "connect to database (postgres://graft:[REDACTED]@db.internal:5432/graft):",
			rejectUnwrap: sentinelUnderlying,
		},
		{
			name:       "preserves plus in userinfo via PathUnescape",
			rawErr:     errors.New("auth failed for a+b@c"),
			dsn:        config.DSN("postgres://graft:a+b%40c@db.internal:5432/graft"),
			parsedPass: "a+b@c",
			forbidden:  []string{"a+b@c", "a+b%40c"},
			wantSubstr: "connect to database (postgres://graft:[REDACTED]@db.internal:5432/graft):",
		},
		{
			name:       "scrubs fragment bypass password",
			rawErr:     errors.New("dial failed for 5432#fragsecret"),
			dsn:        config.DSN("postgres://graft:5432#fragsecret@db.internal:5432/graft"),
			forbidden:  []string{"5432#fragsecret", "fragsecret"},
			wantSubstr: "connect to database ([REDACTED]):",
		},
		{
			name:       "scrubs longer secret before shorter prefix",
			rawErr:     errors.New("failed with abcdef and abc"),
			dsn:        config.DSN("postgres://graft:abcdef@db.internal:5432/graft?sslpassword=abc"),
			parsedPass: "abcdef",
			forbidden:  []string{"abcdef", "abc", "def"},
			wantSubstr: "failed with [REDACTED] and [REDACTED]",
		},
		{
			name:       "scrubs percent-encoded query sslpassword",
			rawErr:     fmt.Errorf("%w: failed with my%%40secret or my@secret", context.DeadlineExceeded),
			dsn:        config.DSN("postgres://graft@db.internal:5432/graft?sslpassword=my%40secret"),
			wantCtxErr: context.DeadlineExceeded,
			forbidden:  []string{"my%40secret", "my@secret"},
			wantSubstr: "sslpassword=[REDACTED]",
		},
		{
			name:       "scrubs password from malformed query string even when ParseQuery fails",
			rawErr:     errors.New("connect failed: rawsecret123"),
			dsn:        config.DSN("postgres://graft@db.internal:5432/graft?bad=%ZZ&password=rawsecret123"),
			forbidden:  []string{"rawsecret123"},
			wantSubstr: "connect to database ([REDACTED]):",
		},
		{
			name:       "scrubs key-value sslpassword, quoted password, and backslash-escaped spaces",
			rawErr:     errors.New("auth failed for secret_kv, quoted secret, and escaped space secret"),
			dsn:        config.DSN(`host=db.internal sslpassword=secret_kv password='quoted secret' pass=escaped\ space\ secret`),
			forbidden:  []string{"secret_kv", "quoted secret", "escaped space secret"},
			wantSubstr: "connect to database ([REDACTED]):",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := sanitizeConnError(tc.rawErr, tc.dsn, tc.parsedPass)
			if err == nil {
				t.Fatal("sanitizeConnError() returned nil")
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("err = %q, want substring %q", err.Error(), tc.wantSubstr)
			}
			for _, f := range tc.forbidden {
				if strings.Contains(err.Error(), f) {
					t.Errorf("err = %q leaked secret %q", err.Error(), f)
				}
			}
			if tc.wantCtxErr != nil && !errors.Is(err, tc.wantCtxErr) {
				t.Errorf("errors.Is(err, %v) = false, want true", tc.wantCtxErr)
			}
			if tc.rejectUnwrap != nil && errors.Is(err, tc.rejectUnwrap) {
				t.Errorf("errors.Is(err, raw underlying error) = true, want false")
			}
		})
	}

	t.Run("Store.sanitizeErr scrubs real *pgconn.ConnectError and keeps *pgconn.PgError unwrapped", func(t *testing.T) {
		t.Parallel()

		const connSecret = "connect_err_super_secret_99"
		pgCfg, parseErr := pgconn.ParseConfig("postgres://graft:" + connSecret + "@127.0.0.1:5432/graft")
		if parseErr != nil {
			t.Fatalf("pgconn.ParseConfig() unexpected error: %v", parseErr)
		}
		pgCfg.DialFunc = func(context.Context, string, string) (net.Conn, error) {
			return nil, fmt.Errorf("%w: dial tcp 127.0.0.1:5432 with %s: connection refused", context.DeadlineExceeded, connSecret)
		}

		s := &Store{
			redactedDSN:  "postgres://graft:[REDACTED]@127.0.0.1:5432/graft",
			scrubSecrets: collectSecretsToScrub("postgres://graft:"+connSecret+"@127.0.0.1:5432/graft", connSecret),
		}

		_, connectErr := pgconn.ConnectConfig(context.Background(), pgCfg)
		if connectErr == nil {
			t.Fatal("pgconn.ConnectConfig() expected error, got nil")
		}
		var rawCE *pgconn.ConnectError
		if !errors.As(connectErr, &rawCE) {
			t.Fatalf("pgconn.ConnectConfig() err = %T, want *pgconn.ConnectError", connectErr)
		}

		sanitized := s.sanitizeErr(connectErr)
		if sanitized == nil {
			t.Fatal("sanitizeErr(connectErr) returned nil")
		}
		var unwrappedCE *pgconn.ConnectError
		if errors.As(sanitized, &unwrappedCE) {
			t.Fatalf("sanitizeErr() must NOT wrap *pgconn.ConnectError")
		}
		if !errors.Is(sanitized, context.DeadlineExceeded) {
			t.Errorf("sanitizeErr() lost context.DeadlineExceeded sentinel")
		}

		var jsonLog, textLog bytes.Buffer
		slog.New(slog.NewJSONHandler(&jsonLog, nil)).Error("db connect err", "err", sanitized)
		slog.New(slog.NewTextHandler(&textLog, nil)).Error("db connect err", "err", sanitized)
		marshaled, _ := json.Marshal(sanitized.Error())

		for label, out := range map[string]string{
			"Error()":      sanitized.Error(),
			"%v":           fmt.Sprintf("%v", sanitized),
			"%+v":          fmt.Sprintf("%+v", sanitized),
			"%#v":          fmt.Sprintf("%#v", sanitized),
			"slog.JSON":    jsonLog.String(),
			"slog.Text":    textLog.String(),
			"json.Marshal": string(marshaled),
		} {
			if strings.Contains(out, connSecret) {
				t.Errorf("%s leaked ConnectError password: %q", label, out)
			}
		}

		pgErr := &pgconn.PgError{Code: pgCodeUniqueViolation, ConstraintName: constraintJobDeliveryID}
		if got := s.sanitizeErr(pgErr); !isPgConstraint(got, pgCodeUniqueViolation, constraintJobDeliveryID) {
			t.Errorf("sanitizeErr(pgErr) altered *pgconn.PgError: %v", got)
		}
	})
}

func TestBuildTransitionUpdateArgs(t *testing.T) {
	t.Parallel()

	jobID := uuid.New()
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t0.Add(2 * time.Minute)
	t3 := t0.Add(3 * time.Minute)
	t4 := t0.Add(4 * time.Minute)
	t5 := t0.Add(5 * time.Minute)

	// 1. QUEUED -> PROVISIONING populates BaseSHA, StartedAt, HeartbeatAt.
	queued := db.Job{
		ID:      jobID,
		Status:  string(JobStatusQueued),
		Attempt: 1,
	}
	prov := buildTransitionUpdateArgs(queued, JobStatusQueued, TransitionJobParams{
		JobID:    jobID,
		ToStatus: JobStatusProvisioning,
		BaseSHA:  "  deadbeef1234  ",
		Now:      t1,
	}, t1)
	if prov.BaseSha != "deadbeef1234" {
		t.Errorf("prov.BaseSha = %q, want %q", prov.BaseSha, "deadbeef1234")
	}
	if prov.StartedAt == nil || !prov.StartedAt.Equal(t1) {
		t.Errorf("prov.StartedAt = %v, want %v", prov.StartedAt, t1)
	}
	if prov.HeartbeatAt == nil || !prov.HeartbeatAt.Equal(t1) {
		t.Errorf("prov.HeartbeatAt = %v, want %v", prov.HeartbeatAt, t1)
	}
	if prov.Attempt != 1 {
		t.Errorf("prov.Attempt = %d, want 1", prov.Attempt)
	}

	// 2. ANALYZING preserves BaseSHA, StartedAt, and keeps HeartbeatAt/UpdatedAt monotonic when now is older.
	futureHB := t2.Add(5 * time.Minute)
	provJob := db.Job{
		ID:          jobID,
		Status:      string(JobStatusProvisioning),
		Attempt:     1,
		BaseSha:     prov.BaseSha,
		StartedAt:   prov.StartedAt,
		HeartbeatAt: &futureHB,
		UpdatedAt:   futureHB,
	}
	analyzing := buildTransitionUpdateArgs(provJob, JobStatusProvisioning, TransitionJobParams{
		JobID:    jobID,
		ToStatus: JobStatusAnalyzing,
		Now:      t2,
	}, t2)
	if analyzing.BaseSha != "deadbeef1234" {
		t.Errorf("analyzing.BaseSha = %q, want preserved %q", analyzing.BaseSha, "deadbeef1234")
	}
	if analyzing.StartedAt == nil || !analyzing.StartedAt.Equal(t1) {
		t.Errorf("analyzing.StartedAt = %v, want preserved %v", analyzing.StartedAt, t1)
	}
	if analyzing.HeartbeatAt == nil || !analyzing.HeartbeatAt.Equal(futureHB) {
		t.Errorf("analyzing.HeartbeatAt = %v, want monotonic %v", analyzing.HeartbeatAt, futureHB)
	}
	if !analyzing.UpdatedAt.Equal(futureHB) {
		t.Errorf("analyzing.UpdatedAt = %v, want monotonic %v", analyzing.UpdatedAt, futureHB)
	}

	// 3. TESTING -> PATCHING increments Attempt and clears ErrorCode/ErrorMessage.
	testingJob := db.Job{
		ID:           jobID,
		Status:       string(JobStatusTesting),
		Attempt:      1,
		BaseSha:      "deadbeef1234",
		ErrorCode:    "PREV_ERR",
		ErrorMessage: "prev msg",
		StartedAt:    &t1,
		HeartbeatAt:  &t2,
	}
	retry := buildTransitionUpdateArgs(testingJob, JobStatusTesting, TransitionJobParams{
		JobID:    jobID,
		ToStatus: JobStatusPatching,
		Now:      t3,
	}, t3)
	if retry.Attempt != 2 {
		t.Errorf("retry.Attempt = %d, want 2", retry.Attempt)
	}
	if retry.ErrorCode != "" || retry.ErrorMessage != "" {
		t.Errorf("retry error fields = (%q, %q), want cleared", retry.ErrorCode, retry.ErrorMessage)
	}

	// 4. TESTING -> PR_OPENED sets PRURL, clears ErrorCode/ErrorMessage, sets FinishedAt, preserves HeartbeatAt.
	pr := buildTransitionUpdateArgs(testingJob, JobStatusTesting, TransitionJobParams{
		JobID:    jobID,
		ToStatus: JobStatusPROpened,
		PRURL:    " https://github.com/org/repo/pull/7 ",
		Now:      t4,
	}, t4)
	if pr.PrUrl != "https://github.com/org/repo/pull/7" {
		t.Errorf("pr.PrUrl = %q", pr.PrUrl)
	}
	if pr.ErrorCode != "" || pr.ErrorMessage != "" {
		t.Errorf("pr error fields = (%q, %q), want cleared", pr.ErrorCode, pr.ErrorMessage)
	}
	if pr.FinishedAt == nil || !pr.FinishedAt.Equal(t4) {
		t.Errorf("pr.FinishedAt = %v, want %v", pr.FinishedAt, t4)
	}
	if pr.HeartbeatAt == nil || !pr.HeartbeatAt.Equal(t2) {
		t.Errorf("pr.HeartbeatAt = %v, want preserved %v", pr.HeartbeatAt, t2)
	}

	// 5. PATCHING -> FAILED sets ErrorCode, sanitized ErrorMessage, FinishedAt.
	failed := buildTransitionUpdateArgs(testingJob, JobStatusPatching, TransitionJobParams{
		JobID:        jobID,
		ToStatus:     JobStatusFailed,
		ErrorCode:    " PATCH_FAIL ",
		ErrorMessage: "cannot\x00 apply",
		Now:          t5,
	}, t5)
	if failed.ErrorCode != "PATCH_FAIL" || failed.ErrorMessage != "cannot apply" {
		t.Errorf("failed error = (%q, %q)", failed.ErrorCode, failed.ErrorMessage)
	}
	if failed.FinishedAt == nil || !failed.FinishedAt.Equal(t5) {
		t.Errorf("failed.FinishedAt = %v, want %v", failed.FinishedAt, t5)
	}
}

func TestClassifyReapReason(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	staleBefore := now.Add(-2 * time.Minute)
	old := now.Add(-5 * time.Minute)
	fresh := now.Add(-30 * time.Second)

	cases := []struct {
		name       string
		job        db.Job
		wantReason string
	}{
		{
			name: "active with stale HeartbeatAt",
			job: db.Job{
				Status:      string(JobStatusAnalyzing),
				HeartbeatAt: &old,
				StartedAt:   &fresh,
				CreatedAt:   fresh,
			},
			wantReason: "stale_heartbeat",
		},
		{
			name: "active with nil HeartbeatAt falls back to StartedAt",
			job: db.Job{
				Status:    string(JobStatusProvisioning),
				StartedAt: &old,
				CreatedAt: fresh,
			},
			wantReason: "stale_heartbeat",
		},
		{
			name: "active with nil HeartbeatAt and StartedAt falls back to CreatedAt",
			job: db.Job{
				Status:    string(JobStatusPatching),
				CreatedAt: old,
			},
			wantReason: "stale_heartbeat",
		},
		{
			name: "active with fresh HeartbeatAt falls back to max_timeout",
			job: db.Job{
				Status:      string(JobStatusTesting),
				HeartbeatAt: &fresh,
				CreatedAt:   now.Add(-30 * time.Minute),
			},
			wantReason: "max_timeout",
		},
		{
			name: "queued job always classifies as max_timeout",
			job: db.Job{
				Status:    string(JobStatusQueued),
				CreatedAt: now.Add(-30 * time.Minute),
			},
			wantReason: "max_timeout",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reason, msg := classifyReapReason(tc.job, staleBefore)
			if reason != tc.wantReason {
				t.Errorf("reason = %q, want %q", reason, tc.wantReason)
			}
			if msg == "" {
				t.Error("message is empty")
			}
		})
	}
}

func TestValidateReapParams(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 12, 0, 0, 123456789, time.UTC)
	validStale := now.Add(-2 * time.Minute)
	validMax := now.Add(-20 * time.Minute)

	cases := []struct {
		name             string
		staleBefore      time.Time
		maxTimeoutBefore time.Time
		now              time.Time
		wantErrSubstr    string
	}{
		{
			name:             "valid cutoffs truncated to microsecond",
			staleBefore:      validStale,
			maxTimeoutBefore: validMax,
			now:              now,
		},
		{
			name:             "zero staleBefore",
			staleBefore:      time.Time{},
			maxTimeoutBefore: validMax,
			now:              now,
			wantErrSubstr:    "must be non-zero",
		},
		{
			name:             "zero maxTimeoutBefore",
			staleBefore:      validStale,
			maxTimeoutBefore: time.Time{},
			now:              now,
			wantErrSubstr:    "must be non-zero",
		},
		{
			name:             "zero now",
			staleBefore:      validStale,
			maxTimeoutBefore: validMax,
			now:              time.Time{},
			wantErrSubstr:    "must be non-zero",
		},
		{
			name:             "staleBefore after now",
			staleBefore:      now.Add(time.Second),
			maxTimeoutBefore: validMax,
			now:              now,
			wantErrSubstr:    "staleBefore must not be after now",
		},
		{
			name:             "maxTimeoutBefore after now",
			staleBefore:      validStale,
			maxTimeoutBefore: now.Add(time.Second),
			now:              now,
			wantErrSubstr:    "maxTimeoutBefore must not be after now",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, nowOut, err := validateReapParams(tc.staleBefore, tc.maxTimeoutBefore, tc.now)
			if tc.wantErrSubstr != "" {
				if !errors.Is(err, ErrInvalidInput) {
					t.Fatalf("err = %v, want errors.Is(ErrInvalidInput)", err)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if nowOut.Nanosecond()%1000 != 0 {
				t.Errorf("nowOut = %v, expected microsecond truncation", nowOut)
			}
		})
	}
}
