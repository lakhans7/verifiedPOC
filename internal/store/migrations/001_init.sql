CREATE TABLE applications (
    id             text PRIMARY KEY,
    status         text NOT NULL,
    gstin          text NOT NULL DEFAULT '',
    input          jsonb NOT NULL,
    result         jsonb,
    review         jsonb,
    source_retries int NOT NULL DEFAULT 0,
    created_at     timestamptz NOT NULL,
    updated_at     timestamptz NOT NULL,
    decided_at     timestamptz,
    purged_at      timestamptz
);
CREATE INDEX applications_status_created ON applications (status, created_at);
CREATE INDEX applications_gstin ON applications (gstin);
CREATE INDEX applications_purge ON applications (decided_at) WHERE purged_at IS NULL;

-- Append-only audit trail.
CREATE TABLE application_events (
    id             bigserial PRIMARY KEY,
    application_id text NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    at             timestamptz NOT NULL,
    type           text NOT NULL,
    message        text NOT NULL
);
CREATE INDEX application_events_app ON application_events (application_id, id);

CREATE TABLE documents (
    id             text PRIMARY KEY,
    application_id text NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    type           text NOT NULL,
    filename       text NOT NULL,
    content_type   text NOT NULL,
    size           bigint NOT NULL,
    sha256         text NOT NULL,
    blob_key       text NOT NULL,
    created_at     timestamptz NOT NULL
);
CREATE INDEX documents_app ON documents (application_id);
CREATE INDEX documents_sha ON documents (sha256);

-- Durable job queue (verification runs, webhook deliveries).
CREATE TABLE jobs (
    id             bigserial PRIMARY KEY,
    kind           text NOT NULL,
    application_id text NOT NULL,
    payload        jsonb,
    status         text NOT NULL DEFAULT 'queued', -- queued | running | done | dead
    attempts       int NOT NULL DEFAULT 0,
    max_attempts   int NOT NULL DEFAULT 5,
    run_at         timestamptz NOT NULL DEFAULT now(),
    locked_at      timestamptz,
    last_error     text,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX jobs_ready ON jobs (run_at) WHERE status = 'queued';
CREATE INDEX jobs_running ON jobs (locked_at) WHERE status = 'running';
