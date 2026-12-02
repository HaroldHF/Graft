-- name: InsertWebhookDelivery :one
INSERT INTO webhook_deliveries (
    delivery_id,
    event_type
) VALUES (
    sqlc.arg(delivery_id),
    sqlc.arg(event_type)
)
ON CONFLICT (delivery_id) DO NOTHING
RETURNING delivery_id;

-- name: CreateJob :one
INSERT INTO jobs (
    repository_id,
    delivery_id,
    trigger_type,
    issue_number,
    workflow_run_id,
    base_sha,
    status,
    created_at,
    updated_at
) VALUES (
    sqlc.arg(repository_id),
    sqlc.arg(delivery_id),
    sqlc.arg(trigger_type),
    sqlc.narg(issue_number),
    sqlc.narg(workflow_run_id),
    sqlc.arg(base_sha),
    'QUEUED',
    sqlc.arg(created_at),
    sqlc.arg(updated_at)
)
RETURNING *;

-- name: GetJobByID :one
SELECT *
FROM jobs
WHERE id = sqlc.arg(id);

-- name: GetJobForUpdate :one
SELECT *
FROM jobs
WHERE id = sqlc.arg(id)
FOR UPDATE;

-- name: UpdateJobTransition :one
UPDATE jobs
SET
    status = sqlc.arg(status),
    attempt = sqlc.arg(attempt),
    base_sha = sqlc.arg(base_sha),
    pr_url = sqlc.arg(pr_url),
    error_code = sqlc.arg(error_code),
    error_message = sqlc.arg(error_message),
    heartbeat_at = sqlc.narg(heartbeat_at),
    started_at = sqlc.narg(started_at),
    finished_at = sqlc.narg(finished_at),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: TouchJobHeartbeat :execrows
UPDATE jobs
SET
    heartbeat_at = GREATEST(heartbeat_at, sqlc.arg(heartbeat_at)),
    updated_at = GREATEST(updated_at, sqlc.arg(heartbeat_at))
WHERE id = sqlc.arg(id)
  AND status IN ('PROVISIONING', 'ANALYZING', 'PATCHING', 'TESTING');

-- name: GetJobStatusByID :one
SELECT status
FROM jobs
WHERE id = sqlc.arg(id);

-- name: SelectStaleOrTimedOutJobsForUpdate :many
SELECT j.*
FROM jobs j
JOIN repositories r ON r.id = j.repository_id
WHERE (
    j.status IN ('PROVISIONING', 'ANALYZING', 'PATCHING', 'TESTING')
    AND (
        j.heartbeat_at < sqlc.arg(stale_before)
        OR (
            j.heartbeat_at IS NULL
            AND COALESCE(j.started_at, j.created_at) < sqlc.arg(stale_before)
        )
    )
)
OR (
    j.status IN ('QUEUED', 'PROVISIONING', 'ANALYZING', 'PATCHING', 'TESTING')
    AND j.created_at < CASE
        WHEN r.max_job_timeout_sec IS NOT NULL
            THEN sqlc.arg(now)::timestamptz - make_interval(secs => r.max_job_timeout_sec)
        ELSE sqlc.arg(max_timeout_before)::timestamptz
    END
)
ORDER BY j.created_at ASC
LIMIT sqlc.arg(batch_limit)
FOR UPDATE OF j SKIP LOCKED;

-- name: MarkJobReapedTimeout :one
UPDATE jobs
SET
    status = 'TIMEOUT',
    error_code = 'REAPED_TIMEOUT',
    error_message = sqlc.arg(error_message),
    finished_at = sqlc.arg(finished_at),
    updated_at = GREATEST(updated_at, sqlc.arg(finished_at))
WHERE id = sqlc.arg(id)
  AND status IN ('QUEUED', 'PROVISIONING', 'ANALYZING', 'PATCHING', 'TESTING')
RETURNING *;

-- name: MarkJobsReapedTimeoutBulk :many
UPDATE jobs AS j
SET
    status = 'TIMEOUT',
    error_code = 'REAPED_TIMEOUT',
    error_message = v.error_message,
    finished_at = sqlc.arg(finished_at),
    updated_at = GREATEST(j.updated_at, sqlc.arg(finished_at))
FROM (
    SELECT
        unnest(sqlc.arg(ids)::uuid[]) AS id,
        unnest(sqlc.arg(error_messages)::text[]) AS error_message
) AS v
WHERE j.id = v.id
  AND j.status IN ('QUEUED', 'PROVISIONING', 'ANALYZING', 'PATCHING', 'TESTING')
RETURNING j.*;
