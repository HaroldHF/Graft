package store

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestLoadMigrationsEmbedded(t *testing.T) {
	t.Parallel()

	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations() unexpected error: %v", err)
	}
	if len(migrations) == 0 {
		t.Fatal("LoadMigrations() returned 0 migrations, want >= 1")
	}

	first := migrations[0]
	if first.Version != "0001_initial_schema.sql" {
		t.Errorf("first.Version = %q, want %q", first.Version, "0001_initial_schema.sql")
	}
	if first.Prefix != 1 {
		t.Errorf("first.Prefix = %d, want 1", first.Prefix)
	}
	if first.Name != "initial_schema" {
		t.Errorf("first.Name = %q, want %q", first.Name, "initial_schema")
	}

	requiredSnippets := []string{
		"CREATE TABLE repositories",
		"CREATE TABLE webhook_deliveries",
		"CREATE TABLE jobs",
		"CREATE TABLE job_events",
		"chk_jobs_trigger_target",
		"workflow_run_id IS NULL",
		"issue_number IS NULL",
		"max_job_timeout_sec <= 86400",
		"btrim(full_name",
		"idx_jobs_repository_created_at",
		"idx_jobs_active_heartbeat",
		"idx_jobs_nonterminal_created_at",
		"idx_job_events_job_id_id",
	}
	for _, snippet := range requiredSnippets {
		if !strings.Contains(first.SQL, snippet) {
			t.Errorf("initial schema missing expected SQL snippet %q", snippet)
		}
	}
}

func TestLoadMigrationsFromFSOrderingAndValidation(t *testing.T) {
	t.Parallel()

	t.Run("sorts numerically and ignores non-sql files", func(t *testing.T) {
		t.Parallel()

		fsys := fstest.MapFS{
			"migrations/README.md":            {Data: []byte("docs")},
			"migrations/0010_tenth.sql":       {Data: []byte("SELECT 10;")},
			"migrations/0002_second.sql":      {Data: []byte("SELECT 2;")},
			"migrations/0001_first_init.sql":  {Data: []byte("SELECT 1;")},
			"migrations/subdir/ignored.sql":   {Mode: 0, Data: []byte("SELECT 99;")},
			"migrations/0003_third_index.sql": {Data: []byte("SELECT 3;")},
		}

		migrations, err := loadMigrationsFromFS(fsys, "migrations")
		if err != nil {
			t.Fatalf("loadMigrationsFromFS() unexpected error: %v", err)
		}
		if len(migrations) != 4 {
			t.Fatalf("len(migrations) = %d, want 4", len(migrations))
		}
		wantVersions := []string{
			"0001_first_init.sql",
			"0002_second.sql",
			"0003_third_index.sql",
			"0010_tenth.sql",
		}
		for i, want := range wantVersions {
			if migrations[i].Version != want {
				t.Errorf("migrations[%d].Version = %q, want %q", i, migrations[i].Version, want)
			}
		}
	})

	errCases := []struct {
		name          string
		fsys          fstest.MapFS
		wantErrSubstr string
	}{
		{
			name: "no migrations",
			fsys: fstest.MapFS{
				"migrations/README.md": {Data: []byte("nothing here")},
			},
			wantErrSubstr: "no embedded SQL migrations found",
		},
		{
			name: "duplicate sequence prefix",
			fsys: fstest.MapFS{
				"migrations/0001_first.sql":  {Data: []byte("SELECT 1;")},
				"migrations/0001_second.sql": {Data: []byte("SELECT 2;")},
			},
			wantErrSubstr: "duplicate migration sequence 0001",
		},
		{
			name: "missing separator",
			fsys: fstest.MapFS{
				"migrations/0001.sql": {Data: []byte("SELECT 1;")},
			},
			wantErrSubstr: "invalid migration filename",
		},
		{
			name: "empty description",
			fsys: fstest.MapFS{
				"migrations/0001_.sql": {Data: []byte("SELECT 1;")},
			},
			wantErrSubstr: "invalid migration filename",
		},
		{
			name: "non-positive sequence prefix",
			fsys: fstest.MapFS{
				"migrations/0000_zero.sql": {Data: []byte("SELECT 0;")},
			},
			wantErrSubstr: "invalid migration sequence prefix",
		},
		{
			name: "non-numeric sequence prefix",
			fsys: fstest.MapFS{
				"migrations/init_schema.sql": {Data: []byte("SELECT 1;")},
			},
			wantErrSubstr: "invalid migration sequence prefix",
		},
		{
			name: "signed plus sequence prefix rejected",
			fsys: fstest.MapFS{
				"migrations/+0001_init.sql": {Data: []byte("SELECT 1;")},
			},
			wantErrSubstr: "invalid migration sequence prefix",
		},
		{
			name: "empty migration SQL",
			fsys: fstest.MapFS{
				"migrations/0001_empty.sql": {Data: []byte("   \n\t  ")},
			},
			wantErrSubstr: "is empty",
		},
	}

	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := loadMigrationsFromFS(tc.fsys, "migrations")
			if err == nil {
				t.Fatalf("loadMigrationsFromFS() expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Errorf("err = %q, want substring %q", err.Error(), tc.wantErrSubstr)
			}
		})
	}
}
