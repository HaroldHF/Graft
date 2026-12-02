CREATE TABLE repositories (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    github_repo_id BIGINT NOT NULL UNIQUE CHECK (github_repo_id > 0),
    full_name TEXT NOT NULL UNIQUE CHECK (btrim(full_name, E' \t\r\n') <> ''),
    installation_id BIGINT NOT NULL CHECK (installation_id > 0),
    default_branch TEXT NOT NULL DEFAULT 'main' CHECK (btrim(default_branch, E' \t\r\n') <> ''),
    sandbox_image TEXT NOT NULL DEFAULT '',
    test_cmd TEXT NOT NULL CHECK (btrim(test_cmd, E' \t\r\n') <> ''),
    max_job_timeout_sec INTEGER CHECK (
        max_job_timeout_sec IS NULL
        OR (max_job_timeout_sec > 0 AND max_job_timeout_sec <= 86400)
    ),
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE webhook_deliveries (
    delivery_id TEXT PRIMARY KEY CHECK (btrim(delivery_id, E' \t\r\n') <> ''),
    event_type TEXT NOT NULL CHECK (btrim(event_type, E' \t\r\n') <> ''),
    received_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE jobs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    repository_id UUID NOT NULL REFERENCES repositories(id) ON DELETE RESTRICT,
    delivery_id TEXT NOT NULL UNIQUE REFERENCES webhook_deliveries(delivery_id) ON DELETE RESTRICT,
    trigger_type TEXT NOT NULL CHECK (trigger_type IN ('issue_label', 'workflow_run')),
    issue_number BIGINT,
    workflow_run_id BIGINT,
    base_sha TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN (
        'QUEUED',
        'PROVISIONING',
        'ANALYZING',
        'PATCHING',
        'TESTING',
        'PR_OPENED',
        'FAILED',
        'TIMEOUT'
    )),
    attempt INTEGER NOT NULL DEFAULT 1 CHECK (attempt >= 1),
    pr_url TEXT NOT NULL DEFAULT '',
    error_code TEXT NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    heartbeat_at TIMESTAMPTZ,
    started_at TIMESTAMPTZ,
    finished_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT chk_jobs_trigger_target CHECK (
        (trigger_type = 'issue_label' AND issue_number IS NOT NULL AND issue_number > 0 AND workflow_run_id IS NULL)
        OR
        (trigger_type = 'workflow_run' AND workflow_run_id IS NOT NULL AND workflow_run_id > 0 AND issue_number IS NULL)
    )
);

CREATE TABLE job_events (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    job_id UUID NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    from_status TEXT CHECK (from_status IS NULL OR from_status IN (
        'QUEUED',
        'PROVISIONING',
        'ANALYZING',
        'PATCHING',
        'TESTING',
        'PR_OPENED',
        'FAILED',
        'TIMEOUT'
    )),
    to_status TEXT NOT NULL CHECK (to_status IN (
        'QUEUED',
        'PROVISIONING',
        'ANALYZING',
        'PATCHING',
        'TESTING',
        'PR_OPENED',
        'FAILED',
        'TIMEOUT'
    )),
    event_type TEXT NOT NULL CHECK (btrim(event_type, E' \t\r\n') <> ''),
    payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_jobs_repository_created_at
    ON jobs (repository_id, created_at DESC);

CREATE INDEX idx_jobs_active_heartbeat
    ON jobs (heartbeat_at)
    WHERE status IN ('PROVISIONING', 'ANALYZING', 'PATCHING', 'TESTING');

CREATE INDEX idx_jobs_nonterminal_created_at
    ON jobs (created_at)
    WHERE status IN ('QUEUED', 'PROVISIONING', 'ANALYZING', 'PATCHING', 'TESTING');

CREATE INDEX idx_job_events_job_id_id
    ON job_events (job_id, id ASC);
