package store

import (
	"context"
	"fmt"

	"github.com/HaroldHF/Graft/internal/store/db"
	"github.com/google/uuid"
)

const (
	// MaxAllowedJobTimeoutSec caps per-repository job timeout overrides at 24 hours.
	MaxAllowedJobTimeoutSec = int32(86400)

	constraintRepoFullName = "repositories_full_name_key"
)

// UpsertRepository creates or updates a repository configuration keyed by github_repo_id.
func (s *Store) UpsertRepository(ctx context.Context, params UpsertRepositoryParams) (Repository, error) {
	if err := s.validateReady(ctx); err != nil {
		return Repository{}, err
	}
	fullName, defaultBranch, sandboxImage, testCmd, err := validateUpsertRepositoryParams(params)
	if err != nil {
		return Repository{}, err
	}

	row, err := s.queries.UpsertRepository(ctx, db.UpsertRepositoryParams{
		GithubRepoID:     params.GitHubRepoID,
		FullName:         fullName,
		InstallationID:   params.InstallationID,
		DefaultBranch:    defaultBranch,
		SandboxImage:     sandboxImage,
		TestCmd:          testCmd,
		MaxJobTimeoutSec: params.MaxJobTimeoutSec,
		Enabled:          params.Enabled,
	})
	if err != nil {
		err = s.sanitizeErr(err)
		if isPgConstraint(err, pgCodeUniqueViolation, constraintRepoFullName) {
			return Repository{}, fmt.Errorf("%w: repository full_name %q already exists for another github_repo_id", ErrConflict, fullName)
		}
		return Repository{}, fmt.Errorf("upsert repository: %w", err)
	}
	return fromDBRepository(row), nil
}

func validateUpsertRepositoryParams(params UpsertRepositoryParams) (fullName, defaultBranch, sandboxImage, testCmd string, err error) {
	if params.GitHubRepoID <= 0 {
		return "", "", "", "", fmt.Errorf("%w: github_repo_id must be > 0", ErrInvalidInput)
	}
	fullName, err = validateCleanString("full_name", params.FullName, true)
	if err != nil {
		return "", "", "", "", err
	}
	if params.InstallationID <= 0 {
		return "", "", "", "", fmt.Errorf("%w: installation_id must be > 0", ErrInvalidInput)
	}
	defaultBranch, err = validateCleanString("default_branch", params.DefaultBranch, false)
	if err != nil {
		return "", "", "", "", err
	}
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	sandboxImage, err = validateCleanString("sandbox_image", params.SandboxImage, false)
	if err != nil {
		return "", "", "", "", err
	}
	testCmd, err = validateCleanString("test_cmd", params.TestCmd, true)
	if err != nil {
		return "", "", "", "", err
	}
	if params.MaxJobTimeoutSec != nil {
		if *params.MaxJobTimeoutSec <= 0 || *params.MaxJobTimeoutSec > MaxAllowedJobTimeoutSec {
			return "", "", "", "", fmt.Errorf("%w: max_job_timeout_sec must be between 1 and %d", ErrInvalidInput, MaxAllowedJobTimeoutSec)
		}
	}
	return fullName, defaultBranch, sandboxImage, testCmd, nil
}

// GetRepositoryByGitHubID fetches a repository by its GitHub numeric repository ID.
func (s *Store) GetRepositoryByGitHubID(ctx context.Context, githubRepoID int64) (Repository, error) {
	if err := s.validateReady(ctx); err != nil {
		return Repository{}, err
	}
	if githubRepoID <= 0 {
		return Repository{}, fmt.Errorf("%w: github_repo_id must be > 0", ErrInvalidInput)
	}

	row, err := s.queries.GetRepositoryByGitHubID(ctx, githubRepoID)
	if err != nil {
		err = s.sanitizeErr(err)
		return Repository{}, fmt.Errorf("get repository by github_repo_id: %w", mapNoRows(err, fmt.Sprintf("repository github_repo_id=%d", githubRepoID)))
	}
	return fromDBRepository(row), nil
}

// GetRepositoryByID fetches a repository by its internal UUID.
func (s *Store) GetRepositoryByID(ctx context.Context, id uuid.UUID) (Repository, error) {
	if err := s.validateReady(ctx); err != nil {
		return Repository{}, err
	}
	if id == uuid.Nil {
		return Repository{}, fmt.Errorf("%w: repository id is required", ErrInvalidInput)
	}

	row, err := s.queries.GetRepositoryByID(ctx, id)
	if err != nil {
		err = s.sanitizeErr(err)
		return Repository{}, fmt.Errorf("get repository by id: %w", mapNoRows(err, fmt.Sprintf("repository id=%s", id)))
	}
	return fromDBRepository(row), nil
}
