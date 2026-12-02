-- name: InsertJobEvent :one
INSERT INTO job_events (
    job_id,
    from_status,
    to_status,
    event_type,
    payload,
    created_at
) VALUES (
    sqlc.arg(job_id),
    sqlc.narg(from_status),
    sqlc.arg(to_status),
    sqlc.arg(event_type),
    sqlc.arg(payload),
    sqlc.arg(created_at)
)
RETURNING *;

-- name: InsertJobEventsBulk :exec
INSERT INTO job_events (
    job_id,
    from_status,
    to_status,
    event_type,
    payload,
    created_at
)
SELECT
    v.job_id,
    v.from_status,
    v.to_status,
    v.event_type,
    v.payload,
    sqlc.arg(created_at)
FROM (
    SELECT
        unnest(sqlc.arg(job_ids)::uuid[]) AS job_id,
        unnest(sqlc.arg(from_statuses)::text[]) AS from_status,
        unnest(sqlc.arg(to_statuses)::text[]) AS to_status,
        unnest(sqlc.arg(event_types)::text[]) AS event_type,
        unnest(sqlc.arg(payloads)::jsonb[]) AS payload
) AS v;

-- name: ListJobEventsByJobID :many
SELECT *
FROM job_events
WHERE job_id = sqlc.arg(job_id)
ORDER BY id ASC
LIMIT sqlc.arg(row_limit);
