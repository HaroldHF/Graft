package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/HaroldHF/Graft/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	testSeqBase = time.Now().UnixNano()
	testSeq     atomic.Int64
)

func uniqueSeq() int64 {
	return testSeqBase + testSeq.Add(1)
}

func openIntegrationStore(t *testing.T) (*store.Store, *pgxpool.Pool) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping PostgreSQL integration test in -short mode")
	}

	dsnStr := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dsnStr == "" {
		t.Skip("skipping PostgreSQL integration test: TEST_DATABASE_URL is not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	adminPool, err := pgxpool.New(ctx, dsnStr)
	if err != nil {
		t.Fatalf("pgxpool.New(admin) failed: %v", err)
	}
	t.Cleanup(adminPool.Close)

	schemaName := fmt.Sprintf("graft_test_%d", uniqueSeq())
	safeSchema := pgx.Identifier{schemaName}.Sanitize()
	if _, err := adminPool.Exec(ctx, "CREATE SCHEMA "+safeSchema); err != nil {
		t.Fatalf("CREATE SCHEMA %s failed: %v", schemaName, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		_, _ = adminPool.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+safeSchema+" CASCADE")
	})

	poolCfg, err := pgxpool.ParseConfig(dsnStr)
	if err != nil {
		t.Fatalf("pgxpool.ParseConfig() failed: %v", err)
	}
	if poolCfg.ConnConfig.RuntimeParams == nil {
		poolCfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	poolCfg.ConnConfig.RuntimeParams["search_path"] = schemaName

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		t.Fatalf("pgxpool.NewWithConfig(schema=%s) failed: %v", schemaName, err)
	}
	t.Cleanup(pool.Close)

	s, err := store.New(pool)
	if err != nil {
		t.Fatalf("store.New() failed: %v", err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("s.Migrate() failed: %v", err)
	}

	return s, pool
}

func createTestRepo(t *testing.T, s *store.Store, timeoutSec *int32) store.Repository {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	seq := uniqueSeq()
	repo, err := s.UpsertRepository(ctx, store.UpsertRepositoryParams{
		GitHubRepoID:     seq,
		FullName:         fmt.Sprintf("graft-test/repo-%d", seq),
		InstallationID:   9000 + (seq % 1000),
		DefaultBranch:    "main",
		SandboxImage:     "golang:1.26-alpine",
		TestCmd:          "go test ./...",
		MaxJobTimeoutSec: timeoutSec,
		Enabled:          true,
	})
	if err != nil {
		t.Fatalf("UpsertRepository() unexpected error: %v", err)
	}
	return repo
}

func TestIntegrationMigrationsIdempotent(t *testing.T) {
	s, pool := openIntegrationStore(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Sequential re-run must be a no-op.
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate() unexpected error: %v", err)
	}

	// Concurrent migrations must serialize cleanly via pg_advisory_lock.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.Migrate(ctx)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Migrate() unexpected error: %v", err)
		}
	}

	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM schema_migrations WHERE version = '0001_initial_schema.sql'").Scan(&count); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if count != 1 {
		t.Errorf("schema_migrations count = %d, want 1", count)
	}
}

func TestIntegrationRepositoryUpsertAndGet(t *testing.T) {
	s, _ := openIntegrationStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	repo := createTestRepo(t, s, nil)

	byGH, err := s.GetRepositoryByGitHubID(ctx, repo.GitHubRepoID)
	if err != nil {
		t.Fatalf("GetRepositoryByGitHubID() unexpected error: %v", err)
	}
	if byGH.ID != repo.ID || byGH.FullName != repo.FullName {
		t.Errorf("GetRepositoryByGitHubID() = %+v, want %+v", byGH, repo)
	}

	byID, err := s.GetRepositoryByID(ctx, repo.ID)
	if err != nil {
		t.Fatalf("GetRepositoryByID() unexpected error: %v", err)
	}
	if byID.GitHubRepoID != repo.GitHubRepoID {
		t.Errorf("GetRepositoryByID() GitHubRepoID = %d, want %d", byID.GitHubRepoID, repo.GitHubRepoID)
	}

	// Update existing repository via UpsertRepository.
	timeout := int32(600)
	updated, err := s.UpsertRepository(ctx, store.UpsertRepositoryParams{
		GitHubRepoID:     repo.GitHubRepoID,
		FullName:         repo.FullName,
		InstallationID:   repo.InstallationID + 1,
		DefaultBranch:    "develop",
		SandboxImage:     "alpine:3.21",
		TestCmd:          "pytest",
		MaxJobTimeoutSec: &timeout,
		Enabled:          false,
	})
	if err != nil {
		t.Fatalf("UpsertRepository(update) unexpected error: %v", err)
	}
	if updated.ID != repo.ID || updated.DefaultBranch != "develop" || updated.TestCmd != "pytest" || updated.Enabled {
		t.Errorf("UpsertRepository(update) = %+v", updated)
	}
	if updated.MaxJobTimeoutSec == nil || *updated.MaxJobTimeoutSec != 600 {
		t.Errorf("MaxJobTimeoutSec = %v, want 600", updated.MaxJobTimeoutSec)
	}

	// Missing repository returns ErrNotFound.
	if _, err := s.GetRepositoryByID(ctx, uuid.New()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetRepositoryByID(missing) err = %v, want errors.Is(ErrNotFound)", err)
	}

	// Conflicting full_name across different github_repo_id returns ErrConflict.
	_, err = s.UpsertRepository(ctx, store.UpsertRepositoryParams{
		GitHubRepoID:   uniqueSeq(),
		FullName:       repo.FullName,
		InstallationID: 123,
		TestCmd:        "go test ./...",
		Enabled:        true,
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Errorf("UpsertRepository(conflict) err = %v, want errors.Is(ErrConflict)", err)
	}
}

func TestIntegrationWebhookDeduplicationAndConcurrency(t *testing.T) {
	s, pool := openIntegrationStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	repo := createTestRepo(t, s, nil)
	deliveryID := uuid.NewString()
	issueNum := int64(101)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	job, err := s.RegisterWebhookAndCreateJob(ctx, store.RegisterWebhookJobParams{
		DeliveryID:   deliveryID,
		EventType:    "issues",
		RepositoryID: repo.ID,
		TriggerType:  store.TriggerIssueLabel,
		IssueNumber:  &issueNum,
		BaseSHA:      "abc123def",
		Payload:      json.RawMessage(`{"label":"graft-fix"}`),
		Now:          now,
	})
	if err != nil {
		t.Fatalf("RegisterWebhookAndCreateJob() unexpected error: %v", err)
	}
	if job.Status != store.JobStatusQueued || job.Attempt != 1 {
		t.Errorf("created job = %+v, want status=QUEUED attempt=1", job)
	}

	// Duplicate X-GitHub-Delivery must return ErrDuplicateDelivery and create zero additional jobs.
	_, err = s.RegisterWebhookAndCreateJob(ctx, store.RegisterWebhookJobParams{
		DeliveryID:   deliveryID,
		EventType:    "issues",
		RepositoryID: repo.ID,
		TriggerType:  store.TriggerIssueLabel,
		IssueNumber:  &issueNum,
		BaseSHA:      "abc123def",
		Now:          now.Add(time.Second),
	})
	if !errors.Is(err, store.ErrDuplicateDelivery) {
		t.Fatalf("duplicate RegisterWebhookAndCreateJob() err = %v, want errors.Is(ErrDuplicateDelivery)", err)
	}

	var jobCount int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM jobs WHERE delivery_id = $1", deliveryID).Scan(&jobCount); err != nil {
		t.Fatalf("count jobs for delivery_id: %v", err)
	}
	if jobCount != 1 {
		t.Errorf("job count for delivery_id = %d, want 1", jobCount)
	}

	events, err := s.ListJobEvents(ctx, job.ID, 0)
	if err != nil {
		t.Fatalf("ListJobEvents() unexpected error: %v", err)
	}
	if len(events) != 1 || events[0].FromStatus != nil || events[0].ToStatus != store.JobStatusQueued || events[0].EventType != "job.created" {
		t.Errorf("initial job events = %+v", events)
	}

	// Concurrent deliveries with the same delivery_id: exactly 1 succeeds, others get ErrDuplicateDelivery.
	raceDelivery := uuid.NewString()
	const racers = 8
	var wg sync.WaitGroup
	results := make(chan error, racers)
	for range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, raceErr := s.RegisterWebhookAndCreateJob(ctx, store.RegisterWebhookJobParams{
				DeliveryID:   raceDelivery,
				EventType:    "issues",
				RepositoryID: repo.ID,
				TriggerType:  store.TriggerIssueLabel,
				IssueNumber:  &issueNum,
				Now:          now,
			})
			results <- raceErr
		}()
	}
	wg.Wait()
	close(results)

	var successes, dupes int
	for res := range results {
		switch {
		case res == nil:
			successes++
		case errors.Is(res, store.ErrDuplicateDelivery):
			dupes++
		default:
			t.Fatalf("unexpected concurrent RegisterWebhookAndCreateJob error: %v", res)
		}
	}
	if successes != 1 || dupes != racers-1 {
		t.Errorf("concurrent delivery race: successes=%d dupes=%d, want 1 and %d", successes, dupes, racers-1)
	}

	// Also verify workflow_run trigger creation.
	runID := int64(555123)
	wfJob, err := s.RegisterWebhookAndCreateJob(ctx, store.RegisterWebhookJobParams{
		DeliveryID:    uuid.NewString(),
		EventType:     "workflow_run",
		RepositoryID:  repo.ID,
		TriggerType:   store.TriggerWorkflowRun,
		WorkflowRunID: &runID,
		BaseSHA:       "deadbeef",
		Now:           now,
	})
	if err != nil {
		t.Fatalf("RegisterWebhookAndCreateJob(workflow_run) unexpected error: %v", err)
	}
	if wfJob.WorkflowRunID == nil || *wfJob.WorkflowRunID != runID {
		t.Errorf("wfJob.WorkflowRunID = %v, want %d", wfJob.WorkflowRunID, runID)
	}
}

func TestIntegrationJobTransitionsOptimisticConcurrencyAndSanitization(t *testing.T) {
	s, _ := openIntegrationStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	repo := createTestRepo(t, s, nil)
	issueNum := int64(77)
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	job, err := s.RegisterWebhookAndCreateJob(ctx, store.RegisterWebhookJobParams{
		DeliveryID:   uuid.NewString(),
		EventType:    "issues",
		RepositoryID: repo.ID,
		TriggerType:  store.TriggerIssueLabel,
		IssueNumber:  &issueNum,
		Now:          t0,
	})
	if err != nil {
		t.Fatalf("RegisterWebhookAndCreateJob() unexpected error: %v", err)
	}

	// Invalid jump QUEUED -> TESTING must fail and preserve state + events.
	if _, err := s.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:    job.ID,
		ToStatus: store.JobStatusTesting,
		Now:      t0.Add(time.Second),
	}); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("invalid transition err = %v, want errors.Is(ErrInvalidTransition)", err)
	}

	// Optimistic ExpectedFromStatus and ExpectedAttempt mismatches must return ErrConflict.
	wrongFrom := store.JobStatusPatching
	if _, err := s.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:              job.ID,
		ExpectedFromStatus: &wrongFrom,
		ToStatus:           store.JobStatusProvisioning,
		Now:                t0.Add(time.Second),
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("wrong ExpectedFromStatus err = %v, want errors.Is(ErrConflict)", err)
	}
	wrongAttempt := int32(2)
	if _, err := s.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:           job.ID,
		ExpectedAttempt: &wrongAttempt,
		ToStatus:        store.JobStatusProvisioning,
		Now:             t0.Add(time.Second),
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("wrong ExpectedAttempt err = %v, want errors.Is(ErrConflict)", err)
	}

	// Concurrent claim race on QUEUED -> PROVISIONING: exactly 1 succeeds, others get ErrConflict.
	expectedQueued := store.JobStatusQueued
	expectedAttempt1 := int32(1)
	const claimers = 6
	var wg sync.WaitGroup
	claimErrs := make(chan error, claimers)
	for range claimers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, claimErr := s.TransitionJobStatus(ctx, store.TransitionJobParams{
				JobID:              job.ID,
				ExpectedFromStatus: &expectedQueued,
				ExpectedAttempt:    &expectedAttempt1,
				ToStatus:           store.JobStatusProvisioning,
				BaseSHA:            "cafebabe1234",
				Now:                t0.Add(2 * time.Second),
			})
			claimErrs <- claimErr
		}()
	}
	wg.Wait()
	close(claimErrs)

	var claimed, conflicts int
	for cErr := range claimErrs {
		switch {
		case cErr == nil:
			claimed++
		case errors.Is(cErr, store.ErrConflict):
			conflicts++
		default:
			t.Fatalf("unexpected concurrent claim error: %v", cErr)
		}
	}
	if claimed != 1 || conflicts != claimers-1 {
		t.Fatalf("concurrent claim race: claimed=%d conflicts=%d, want 1 and %d", claimed, conflicts, claimers-1)
	}

	steps := []store.TransitionJobParams{
		{JobID: job.ID, ToStatus: store.JobStatusAnalyzing, Now: t0.Add(3 * time.Second)},
		{JobID: job.ID, ToStatus: store.JobStatusPatching, Now: t0.Add(4 * time.Second)},
		{JobID: job.ID, ToStatus: store.JobStatusTesting, Now: t0.Add(5 * time.Second)},
		{JobID: job.ID, ToStatus: store.JobStatusPatching, EventType: "job.retry_patching", Now: t0.Add(6 * time.Second)},
		{JobID: job.ID, ToStatus: store.JobStatusTesting, Now: t0.Add(7 * time.Second)},
		{JobID: job.ID, ToStatus: store.JobStatusPROpened, PRURL: "https://github.com/graft-test/repo/pull/9", Now: t0.Add(8 * time.Second)},
	}

	var cur store.Job
	for _, step := range steps {
		cur, err = s.TransitionJobStatus(ctx, step)
		if err != nil {
			t.Fatalf("TransitionJobStatus(%s) unexpected error: %v", step.ToStatus, err)
		}
	}

	if cur.Status != store.JobStatusPROpened {
		t.Errorf("final Status = %s, want PR_OPENED", cur.Status)
	}
	if cur.BaseSHA != "cafebabe1234" {
		t.Errorf("final BaseSHA = %q, want %q", cur.BaseSHA, "cafebabe1234")
	}
	if cur.Attempt != 2 {
		t.Errorf("final Attempt = %d, want 2 (incremented on TESTING -> PATCHING)", cur.Attempt)
	}
	if cur.PRURL != "https://github.com/graft-test/repo/pull/9" {
		t.Errorf("final PRURL = %q", cur.PRURL)
	}
	if cur.StartedAt == nil || !cur.StartedAt.Equal(t0.Add(2*time.Second)) {
		t.Errorf("StartedAt = %v, want %v", cur.StartedAt, t0.Add(2*time.Second))
	}
	if cur.FinishedAt == nil || !cur.FinishedAt.Equal(t0.Add(8*time.Second)) {
		t.Errorf("FinishedAt = %v, want %v", cur.FinishedAt, t0.Add(8*time.Second))
	}

	// Terminal state transition must fail and leave job + events unchanged.
	if _, err := s.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:    job.ID,
		ToStatus: store.JobStatusFailed,
		Now:      t0.Add(9 * time.Second),
	}); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("terminal transition err = %v, want errors.Is(ErrInvalidTransition)", err)
	}

	events, err := s.ListJobEvents(ctx, job.ID, 2)
	if err != nil {
		t.Fatalf("ListJobEvents(limit=2) unexpected error: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("ListJobEvents(limit=2) len = %d, want 2", len(events))
	}

	allEvents, err := s.ListJobEvents(ctx, job.ID, 0)
	if err != nil {
		t.Fatalf("ListJobEvents(0) unexpected error: %v", err)
	}
	if len(allEvents) != 8 {
		t.Fatalf("len(allEvents) = %d, want 8", len(allEvents))
	}
	wantStatuses := []store.JobStatus{
		store.JobStatusQueued,
		store.JobStatusProvisioning,
		store.JobStatusAnalyzing,
		store.JobStatusPatching,
		store.JobStatusTesting,
		store.JobStatusPatching,
		store.JobStatusTesting,
		store.JobStatusPROpened,
	}
	for i, want := range wantStatuses {
		if allEvents[i].ToStatus != want {
			t.Errorf("allEvents[%d].ToStatus = %s, want %s", i, allEvents[i].ToStatus, want)
		}
	}

	// ErrorMessage containing NUL bytes, invalid UTF-8, and >8 KiB must sanitize & persist cleanly on FAILED.
	badJob, err := s.RegisterWebhookAndCreateJob(ctx, store.RegisterWebhookJobParams{
		DeliveryID:   uuid.NewString(),
		EventType:    "issues",
		RepositoryID: repo.ID,
		TriggerType:  store.TriggerIssueLabel,
		IssueNumber:  &issueNum,
		Now:          t0,
	})
	if err != nil {
		t.Fatalf("RegisterWebhookAndCreateJob(badJob) unexpected error: %v", err)
	}
	failedJob, err := s.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:        badJob.ID,
		ToStatus:     store.JobStatusFailed,
		ErrorCode:    "SANDBOX_FAIL",
		ErrorMessage: "boom\x00-" + string([]byte{0xff, 0xfe}) + "-" + strings.Repeat("x", 10000),
		Now:          t0.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("TransitionJobStatus(FAILED with NUL/invalid UTF-8) unexpected error: %v", err)
	}
	if strings.ContainsRune(failedJob.ErrorMessage, '\x00') || !utf8.ValidString(failedJob.ErrorMessage) || len(failedJob.ErrorMessage) > 8192 {
		t.Errorf("unexpected failedJob.ErrorMessage sanitation: len=%d validUTF8=%v", len(failedJob.ErrorMessage), utf8.ValidString(failedJob.ErrorMessage))
	}

	if _, err := s.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:    uuid.New(),
		ToStatus: store.JobStatusFailed,
	}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing job transition err = %v, want errors.Is(ErrNotFound)", err)
	}
}

func TestIntegrationTouchJobHeartbeatMonotonicity(t *testing.T) {
	s, _ := openIntegrationStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	repo := createTestRepo(t, s, nil)
	issueNum := int64(15)
	t0 := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)

	job, err := s.RegisterWebhookAndCreateJob(ctx, store.RegisterWebhookJobParams{
		DeliveryID:   uuid.NewString(),
		EventType:    "issues",
		RepositoryID: repo.ID,
		TriggerType:  store.TriggerIssueLabel,
		IssueNumber:  &issueNum,
		Now:          t0,
	})
	if err != nil {
		t.Fatalf("RegisterWebhookAndCreateJob() unexpected error: %v", err)
	}

	// QUEUED job must reject heartbeat with ErrJobNotActive.
	if err := s.TouchJobHeartbeat(ctx, job.ID, t0.Add(10*time.Second)); !errors.Is(err, store.ErrJobNotActive) {
		t.Fatalf("TouchJobHeartbeat(QUEUED) err = %v, want errors.Is(ErrJobNotActive)", err)
	}

	// Move to ANALYZING and touch heartbeat.
	if _, err := s.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:    job.ID,
		ToStatus: store.JobStatusProvisioning,
		Now:      t0.Add(time.Second),
	}); err != nil {
		t.Fatalf("transition PROVISIONING: %v", err)
	}
	if _, err := s.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:    job.ID,
		ToStatus: store.JobStatusAnalyzing,
		Now:      t0.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("transition ANALYZING: %v", err)
	}

	hbTime := t0.Add(35 * time.Second)
	if err := s.TouchJobHeartbeat(ctx, job.ID, hbTime); err != nil {
		t.Fatalf("TouchJobHeartbeat(ANALYZING) unexpected error: %v", err)
	}

	// Out-of-order older heartbeat must NOT move heartbeat_at backward (GREATEST).
	if err := s.TouchJobHeartbeat(ctx, job.ID, t0.Add(10*time.Second)); err != nil {
		t.Fatalf("TouchJobHeartbeat(older) unexpected error: %v", err)
	}

	got, err := s.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetJob() unexpected error: %v", err)
	}
	if got.HeartbeatAt == nil || !got.HeartbeatAt.Equal(hbTime) {
		t.Errorf("HeartbeatAt = %v, want monotonic %v", got.HeartbeatAt, hbTime)
	}

	// Unknown job must return ErrNotFound.
	if err := s.TouchJobHeartbeat(ctx, uuid.New(), hbTime); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("TouchJobHeartbeat(missing) err = %v, want errors.Is(ErrNotFound)", err)
	}
}

func TestIntegrationReapStaleJobsAndMultiBatch(t *testing.T) {
	s, pool := openIntegrationStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	staleBefore := now.Add(-2 * time.Minute)
	maxTimeoutBefore := now.Add(-20 * time.Minute)

	repo := createTestRepo(t, s, nil)
	shortTimeout := int32(60)
	shortTimeoutRepo := createTestRepo(t, s, &shortTimeout)

	createJobAt := func(r store.Repository, createdAt time.Time) store.Job {
		issueNum := uniqueSeq()
		j, err := s.RegisterWebhookAndCreateJob(ctx, store.RegisterWebhookJobParams{
			DeliveryID:   uuid.NewString(),
			EventType:    "issues",
			RepositoryID: r.ID,
			TriggerType:  store.TriggerIssueLabel,
			IssueNumber:  &issueNum,
			Now:          createdAt,
		})
		if err != nil {
			t.Fatalf("RegisterWebhookAndCreateJob() unexpected error: %v", err)
		}
		return j
	}

	// 1. Stale active job (heartbeat older than 2m).
	staleActive := createJobAt(repo, now.Add(-5*time.Minute))
	if _, err := s.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:    staleActive.ID,
		ToStatus: store.JobStatusProvisioning,
		Now:      now.Add(-4 * time.Minute),
	}); err != nil {
		t.Fatalf("transition staleActive: %v", err)
	}

	// 2. Fresh active job (heartbeat within 2m and created within 20m) -> must survive.
	freshActive := createJobAt(repo, now.Add(-5*time.Minute))
	if _, err := s.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:    freshActive.ID,
		ToStatus: store.JobStatusProvisioning,
		Now:      now.Add(-3 * time.Minute),
	}); err != nil {
		t.Fatalf("transition freshActive: %v", err)
	}
	if err := s.TouchJobHeartbeat(ctx, freshActive.ID, now.Add(-30*time.Second)); err != nil {
		t.Fatalf("touch freshActive: %v", err)
	}

	// 3. Timed-out QUEUED job (> 20m old).
	timedOutQueued := createJobAt(repo, now.Add(-25*time.Minute))

	// 4. Fresh QUEUED job (5m old) -> must survive.
	freshQueued := createJobAt(repo, now.Add(-5*time.Minute))

	// 5. Repo-level max_job_timeout_sec (60s) exceeded despite fresh heartbeat.
	repoTimeoutActive := createJobAt(shortTimeoutRepo, now.Add(-90*time.Second))
	if _, err := s.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:    repoTimeoutActive.ID,
		ToStatus: store.JobStatusProvisioning,
		Now:      now.Add(-80 * time.Second),
	}); err != nil {
		t.Fatalf("transition repoTimeoutActive: %v", err)
	}
	if err := s.TouchJobHeartbeat(ctx, repoTimeoutActive.ID, now.Add(-10*time.Second)); err != nil {
		t.Fatalf("touch repoTimeoutActive: %v", err)
	}

	// 6. Terminal FAILED job with old timestamps -> must survive untouched.
	terminalOld := createJobAt(repo, now.Add(-30*time.Minute))
	if _, err := s.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:        terminalOld.ID,
		ToStatus:     store.JobStatusFailed,
		ErrorCode:    "TEST_FAILURE",
		ErrorMessage: "unit tests failed",
		Now:          now.Add(-29 * time.Minute),
	}); err != nil {
		t.Fatalf("transition terminalOld: %v", err)
	}

	// 7. Extra stale jobs to exercise multi-batch reaping with batchLimit=2.
	extraStale1 := createJobAt(repo, now.Add(-26*time.Minute))
	extraStale2 := createJobAt(repo, now.Add(-27*time.Minute))

	// 8. Locked stale job held by another transaction -> SKIP LOCKED must skip it without blocking.
	lockedStale := createJobAt(repo, now.Add(-10*time.Minute))
	if _, err := s.TransitionJobStatus(ctx, store.TransitionJobParams{
		JobID:    lockedStale.ID,
		ToStatus: store.JobStatusProvisioning,
		Now:      now.Add(-8 * time.Minute),
	}); err != nil {
		t.Fatalf("transition lockedStale: %v", err)
	}

	lockTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin lock tx: %v", err)
	}
	defer func() {
		_ = lockTx.Rollback(context.Background())
	}()
	var lockedID uuid.UUID
	if err := lockTx.QueryRow(ctx, "SELECT id FROM jobs WHERE id = $1 FOR UPDATE", lockedStale.ID).Scan(&lockedID); err != nil {
		t.Fatalf("lock job row: %v", err)
	}

	store.SetReapLimitsForTest(s, 2, 10)
	reaped, err := s.ReapStaleJobs(ctx, staleBefore, maxTimeoutBefore, now)
	if err != nil {
		t.Fatalf("ReapStaleJobs() unexpected error: %v", err)
	}

	reapedSet := make(map[uuid.UUID]store.Job, len(reaped))
	for _, j := range reaped {
		reapedSet[j.ID] = j
	}

	expectedReaped := []uuid.UUID{staleActive.ID, timedOutQueued.ID, repoTimeoutActive.ID, extraStale1.ID, extraStale2.ID}
	if len(reaped) != len(expectedReaped) {
		t.Errorf("len(reaped) = %d, want %d", len(reaped), len(expectedReaped))
	}
	for _, id := range expectedReaped {
		j, ok := reapedSet[id]
		if !ok {
			t.Errorf("expected job %s to be reaped", id)
			continue
		}
		if j.Status != store.JobStatusTimeout || j.ErrorCode != "REAPED_TIMEOUT" {
			t.Errorf("reaped job %s = status:%s error_code:%s, want TIMEOUT / REAPED_TIMEOUT", id, j.Status, j.ErrorCode)
		}
		events, evErr := s.ListJobEvents(ctx, id, 0)
		if evErr != nil {
			t.Fatalf("ListJobEvents(%s) unexpected error: %v", id, evErr)
		}
		last := events[len(events)-1]
		if last.ToStatus != store.JobStatusTimeout || last.EventType != "job.reaped_timeout" {
			t.Errorf("reaped job %s last event = %+v, want TIMEOUT / job.reaped_timeout", id, last)
		}
	}

	mustSurvive := []struct {
		id     uuid.UUID
		status store.JobStatus
	}{
		{freshActive.ID, store.JobStatusProvisioning},
		{freshQueued.ID, store.JobStatusQueued},
		{terminalOld.ID, store.JobStatusFailed},
	}
	for _, item := range mustSurvive {
		if _, wasReaped := reapedSet[item.id]; wasReaped {
			t.Errorf("job %s should NOT have been reaped", item.id)
		}
		got, err := s.GetJob(ctx, item.id)
		if err != nil {
			t.Fatalf("GetJob(%s) unexpected error: %v", item.id, err)
		}
		if got.Status != item.status {
			t.Errorf("job %s status = %s, want %s", item.id, got.Status, item.status)
		}
	}

	if _, wasReaped := reapedSet[lockedStale.ID]; wasReaped {
		t.Errorf("lockedStale %s should have been skipped via SKIP LOCKED", lockedStale.ID)
	}
	if err := lockTx.Rollback(ctx); err != nil {
		t.Fatalf("rollback lock tx: %v", err)
	}
	reapedAfterUnlock, err := s.ReapStaleJobs(ctx, staleBefore, maxTimeoutBefore, now)
	if err != nil {
		t.Fatalf("second ReapStaleJobs() unexpected error: %v", err)
	}
	if len(reapedAfterUnlock) != 1 || reapedAfterUnlock[0].ID != lockedStale.ID {
		t.Errorf("reapedAfterUnlock = %+v, want [%s]", reapedAfterUnlock, lockedStale.ID)
	}
}
