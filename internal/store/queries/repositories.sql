-- name: UpsertRepository :one
INSERT INTO repositories (
    github_repo_id,
    full_name,
    installation_id,
    default_branch,
    sandbox_image,
    test_cmd,
    max_job_timeout_sec,
    enabled
) VALUES (
    sqlc.arg(github_repo_id),
    sqlc.arg(full_name),
    sqlc.arg(installation_id),
    sqlc.arg(default_branch),
    sqlc.arg(sandbox_image),
    sqlc.arg(test_cmd),
    sqlc.narg(max_job_timeout_sec),
    sqlc.arg(enabled)
)
ON CONFLICT (github_repo_id) DO UPDATE SET
    full_name = EXCLUDED.full_name,
    installation_id = EXCLUDED.installation_id,
    default_branch = EXCLUDED.default_branch,
    sandbox_image = EXCLUDED.sandbox_image,
    test_cmd = EXCLUDED.test_cmd,
    max_job_timeout_sec = EXCLUDED.max_job_timeout_sec,
    enabled = EXCLUDED.enabled,
    updated_at = now()
RETURNING *;

-- name: GetRepositoryByGitHubID :one
SELECT *
FROM repositories
WHERE github_repo_id = sqlc.arg(github_repo_id);

-- name: GetRepositoryByID :one
SELECT *
FROM repositories
WHERE id = sqlc.arg(id);
