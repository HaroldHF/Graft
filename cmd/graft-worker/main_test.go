package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/HaroldHF/Graft/internal/config"
)

func mapLookup(values map[string]string) config.LookupFunc {
	return func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	}
}

func validWorkerEnv() map[string]string {
	return map[string]string{
		"DATABASE_URL":            "postgres://graft:top-secret-db-pass@localhost:5432/graft?sslmode=disable",
		"REDIS_PASSWORD":          "top-secret-redis-pass",
		"GITHUB_APP_ID":           "123456",
		"GITHUB_PRIVATE_KEY_PATH": "./secrets/github-app.private-key.pem",
		"LLM_PROVIDER":            "openai",
		"LLM_API_KEY":             "sk-top-secret-llm-key",
		"LLM_MODEL":               "gpt-4.1-mini",
	}
}

func TestRun(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		canceled      bool
		nilStdout     bool
		args          []string
		env           map[string]string
		wantSubstr    string
		forbiddenSub  []string
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name:       "prints version summary without env vars",
			args:       []string{"-version"},
			env:        map[string]string{},
			wantSubstr: "graft-worker version=",
		},
		{
			name:      "handles nil stdout safely with -version",
			nilStdout: true,
			args:      []string{"-version"},
			env:       map[string]string{},
		},
		{
			name:       "prints help and exits cleanly without env vars",
			args:       []string{"--help"},
			env:        map[string]string{},
			wantSubstr: "-version",
		},
		{
			name:         "runs startup with valid config and redacts secrets",
			args:         nil,
			env:          validWorkerEnv(),
			wantSubstr:   "graft-worker bootstrap ready",
			forbiddenSub: []string{"top-secret-db-pass", "top-secret-redis-pass", "sk-top-secret-llm-key"},
		},
		{
			name:          "fails fast when required env vars are missing",
			args:          nil,
			env:           map[string]string{},
			wantErr:       true,
			wantErrSubstr: "load config:",
		},
		{
			name:          "rejects unknown flag",
			args:          []string{"-unknown-flag"},
			env:           validWorkerEnv(),
			wantErr:       true,
			wantErrSubstr: "parse flags:",
		},
		{
			name:          "rejects unexpected positional arguments",
			args:          []string{"typo", "-version"},
			env:           validWorkerEnv(),
			wantErr:       true,
			wantErrSubstr: "unexpected positional arguments:",
		},
		{
			name:          "honors canceled context",
			canceled:      true,
			env:           validWorkerEnv(),
			wantErr:       true,
			wantErrSubstr: "context canceled before startup:",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			if tc.canceled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}

			var out bytes.Buffer
			var err error
			if tc.nilStdout {
				err = run(ctx, tc.args, mapLookup(tc.env), nil)
			} else {
				err = run(ctx, tc.args, mapLookup(tc.env), &out)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("run(%v) expected error, got nil", tc.args)
				}
				if tc.wantErrSubstr != "" && !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("run(%v) error = %q, want substring %q", tc.args, err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("run(%v) unexpected error: %v", tc.args, err)
			}
			got := out.String()
			if tc.wantSubstr != "" && !strings.Contains(got, tc.wantSubstr) {
				t.Fatalf("run(%v) output = %q, want substring %q", tc.args, got, tc.wantSubstr)
			}
			for _, secret := range tc.forbiddenSub {
				if strings.Contains(got, secret) {
					t.Fatalf("run(%v) leaked secret %q in output %q", tc.args, secret, got)
				}
			}
		})
	}
}
