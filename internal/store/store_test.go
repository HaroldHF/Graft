package store_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/store"
	"github.com/google/uuid"
)

func TestOpenValidationAndSecretNonLeakage(t *testing.T) {
	t.Parallel()

	const (
		embeddedSecret       = "test-db-pass-aaa"
		encodedUserPass      = "p%40ss_secret_888"
		decodedUserPass      = "p@ss_secret_888"
		querySecret          = "qparam_s3cr3t_777"
		encodedQuerySecret   = "my%40query_s3cr3t_666"
		decodedQuerySecret   = "my@query_s3cr3t_666"
		malformedQuerySecret = "rawsecret_malformed_444"
		kvSecret             = "kv_s3cr3t_555"
		kvQuotedSecret       = "kv quoted s3cr3t 222"
		kvSSLSecret          = "kv_ssl_s3cr3t_333"
		fragBypassSecret     = "test-frag-pass-aaa"
	)

	cases := []struct {
		name          string
		ctx           func() (context.Context, context.CancelFunc)
		dsn           config.DSN
		wantErrTarget error
		wantErrSubstr string
		forbidden     []string
	}{
		{
			name: "nil context",
			ctx: func() (context.Context, context.CancelFunc) {
				return nil, func() {}
			},
			dsn:           config.DSN("postgres://graft:" + embeddedSecret + "@127.0.0.1:5432/graft?sslmode=disable"),
			wantErrTarget: store.ErrInvalidInput,
			wantErrSubstr: "nil context",
			forbidden:     []string{embeddedSecret},
		},
		{
			name: "empty DSN",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), time.Second)
			},
			dsn:           config.DSN(""),
			wantErrTarget: store.ErrInvalidInput,
			wantErrSubstr: "database DSN is required",
		},
		{
			name: "malformed URL with embedded password",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), time.Second)
			},
			dsn:           config.DSN("postgres://graft:" + embeddedSecret + "@:badport/graft"),
			wantErrTarget: store.ErrInvalidInput,
			wantErrSubstr: "invalid database DSN",
			forbidden:     []string{embeddedSecret, "[REDACTED]@:badport"},
		},
		{
			name: "malformed URL with percent-encoded password",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), time.Second)
			},
			dsn:           config.DSN("postgres://graft:" + encodedUserPass + "@:badport/graft"),
			wantErrTarget: store.ErrInvalidInput,
			wantErrSubstr: "invalid database DSN",
			forbidden:     []string{encodedUserPass, decodedUserPass},
		},
		{
			name: "fragment bypass password in URL does not leak",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 200*time.Millisecond)
			},
			dsn:           config.DSN("postgres://graft:5432#" + fragBypassSecret + "@127.0.0.1:1/graft"),
			wantErrSubstr: "invalid database DSN",
			forbidden:     []string{fragBypassSecret},
		},
		{
			name: "malformed key-value DSN with password",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), time.Second)
			},
			dsn:           config.DSN("host=localhost password=" + kvSecret + " port=notaport"),
			wantErrTarget: store.ErrInvalidInput,
			wantErrSubstr: "invalid database DSN",
			forbidden:     []string{kvSecret},
		},
		{
			name: "malformed key-value DSN with quoted password",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), time.Second)
			},
			dsn:           config.DSN("host=localhost password='" + kvQuotedSecret + "' port=notaport"),
			wantErrTarget: store.ErrInvalidInput,
			wantErrSubstr: "invalid database DSN",
			forbidden:     []string{kvQuotedSecret},
		},
		{
			name: "malformed key-value DSN with sslpassword",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), time.Second)
			},
			dsn:           config.DSN("host=localhost sslpassword=" + kvSSLSecret + " port=notaport"),
			wantErrTarget: store.ErrInvalidInput,
			wantErrSubstr: "invalid database DSN",
			forbidden:     []string{kvSSLSecret},
		},
		{
			name: "unreachable postgres with embedded percent-encoded password",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 200*time.Millisecond)
			},
			dsn:           config.DSN("postgres://graft:" + encodedUserPass + "@127.0.0.1:1/graft?sslmode=disable"),
			wantErrSubstr: "connect to database",
			forbidden:     []string{encodedUserPass, decodedUserPass},
		},
		{
			name: "unreachable postgres with query sslpassword",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 200*time.Millisecond)
			},
			dsn:           config.DSN("postgres://graft@127.0.0.1:1/graft?sslmode=disable&sslpassword=" + querySecret),
			wantErrSubstr: "connect to database",
			forbidden:     []string{querySecret},
		},
		{
			name: "unreachable postgres with percent-encoded query sslpassword",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 200*time.Millisecond)
			},
			dsn:           config.DSN("postgres://graft@127.0.0.1:1/graft?sslmode=disable&sslpassword=" + encodedQuerySecret),
			wantErrSubstr: "connect to database",
			forbidden:     []string{encodedQuerySecret, decodedQuerySecret},
		},
		{
			name: "malformed query with password param",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 200*time.Millisecond)
			},
			dsn:           config.DSN("postgres://graft@127.0.0.1:1/graft?bad=%ZZ&password=" + malformedQuerySecret),
			wantErrTarget: store.ErrInvalidInput,
			wantErrSubstr: "invalid database DSN",
			forbidden:     []string{malformedQuerySecret},
		},
		{
			name: "canceled context preserves context.Canceled without leaking password",
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, func() {}
			},
			dsn:           config.DSN("postgres://graft:" + embeddedSecret + "@127.0.0.1:5432/graft?sslmode=disable"),
			wantErrTarget: context.Canceled,
			wantErrSubstr: "connect to database",
			forbidden:     []string{embeddedSecret},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := tc.ctx()
			defer cancel()

			s, err := store.Open(ctx, tc.dsn)
			if s != nil {
				s.Close()
			}
			if err == nil {
				t.Fatal("Open() expected error, got nil")
			}
			if tc.wantErrTarget != nil && !errors.Is(err, tc.wantErrTarget) {
				t.Errorf("Open() err = %v, want errors.Is(%v)", err, tc.wantErrTarget)
			}
			if tc.wantErrSubstr != "" && !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Errorf("Open() err = %q, want substring %q", err.Error(), tc.wantErrSubstr)
			}

			var jsonLog, textLog bytes.Buffer
			slog.New(slog.NewJSONHandler(&jsonLog, nil)).Error("open failed", "err", err)
			slog.New(slog.NewTextHandler(&textLog, nil)).Error("open failed", "err", err)
			marshaled, marshalErr := json.Marshal(err.Error())
			if marshalErr != nil {
				t.Fatalf("json.Marshal(err.Error()) unexpected error: %v", marshalErr)
			}

			rendered := map[string]string{
				"Error()":      err.Error(),
				"%v":           fmt.Sprintf("%v", err),
				"%+v":          fmt.Sprintf("%+v", err),
				"%#v":          fmt.Sprintf("%#v", err),
				"slog.JSON":    jsonLog.String(),
				"slog.Text":    textLog.String(),
				"json.Marshal": string(marshaled),
			}
			for format, out := range rendered {
				if tc.dsn != "" && strings.Contains(out, tc.dsn.Value()) {
					t.Errorf("Open() %s leaked raw DSN: %q", format, out)
				}
				for _, secret := range tc.forbidden {
					if strings.Contains(out, secret) {
						t.Errorf("Open() %s leaked secret %q: %q", format, secret, out)
					}
				}
			}
		})
	}
}

func TestStoreUninitializedGuards(t *testing.T) {
	t.Parallel()

	if _, err := store.New(nil); !errors.Is(err, store.ErrInvalidInput) {
		t.Errorf("New(nil) err = %v, want errors.Is(ErrInvalidInput)", err)
	} else if !strings.Contains(err.Error(), "nil pgxpool") {
		t.Errorf("New(nil) err = %q, want substring %q", err.Error(), "nil pgxpool")
	}

	var nilStore *store.Store
	nilStore.Close()

	ctx := context.Background()
	validID := uuid.New()
	issueNum := int64(42)

	checks := []struct {
		name string
		fn   func() error
	}{
		{
			name: "Migrate on nil store",
			fn:   func() error { return nilStore.Migrate(ctx) },
		},
		{
			name: "Ping on nil store",
			fn:   func() error { return nilStore.Ping(ctx) },
		},
		{
			name: "UpsertRepository on nil store",
			fn: func() error {
				_, err := nilStore.UpsertRepository(ctx, store.UpsertRepositoryParams{
					GitHubRepoID:   1,
					FullName:       "org/repo",
					InstallationID: 2,
					TestCmd:        "go test ./...",
				})
				return err
			},
		},
		{
			name: "GetRepositoryByGitHubID on nil store",
			fn: func() error {
				_, err := nilStore.GetRepositoryByGitHubID(ctx, 1)
				return err
			},
		},
		{
			name: "GetRepositoryByID on nil store",
			fn: func() error {
				_, err := nilStore.GetRepositoryByID(ctx, validID)
				return err
			},
		},
		{
			name: "RegisterWebhookAndCreateJob on nil store",
			fn: func() error {
				_, err := nilStore.RegisterWebhookAndCreateJob(ctx, store.RegisterWebhookJobParams{
					DeliveryID:   "deliv-1",
					EventType:    "issues",
					RepositoryID: validID,
					TriggerType:  store.TriggerIssueLabel,
					IssueNumber:  &issueNum,
				})
				return err
			},
		},
		{
			name: "TransitionJobStatus on nil store",
			fn: func() error {
				_, err := nilStore.TransitionJobStatus(ctx, store.TransitionJobParams{
					JobID:    validID,
					ToStatus: store.JobStatusProvisioning,
				})
				return err
			},
		},
		{
			name: "TouchJobHeartbeat on nil store",
			fn: func() error {
				return nilStore.TouchJobHeartbeat(ctx, validID, time.Now().UTC())
			},
		},
		{
			name: "ReapStaleJobs on nil store",
			fn: func() error {
				now := time.Now().UTC()
				_, err := nilStore.ReapStaleJobs(ctx, now.Add(-time.Minute), now.Add(-time.Hour), now)
				return err
			},
		},
		{
			name: "GetJob on nil store",
			fn: func() error {
				_, err := nilStore.GetJob(ctx, validID)
				return err
			},
		},
		{
			name: "ListJobEvents on nil store",
			fn: func() error {
				_, err := nilStore.ListJobEvents(ctx, validID, 0)
				return err
			},
		},
	}

	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.fn()
			if !errors.Is(err, store.ErrInvalidInput) {
				t.Errorf("%s err = %v, want errors.Is(ErrInvalidInput)", tc.name, err)
			}
			if !strings.Contains(err.Error(), "store is not initialized") {
				t.Errorf("%s err = %q, want substring %q", tc.name, err.Error(), "store is not initialized")
			}
		})
	}
}
