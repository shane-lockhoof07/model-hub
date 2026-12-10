-- Clients of model-hub. One row per token: an app that runs AI jobs
-- ("app"), a screen that reads the summary and asks for reruns ("viewer"),
-- or a viewer that gets synthetic data ("demo").
CREATE TABLE apps (
    id                bigserial PRIMARY KEY,
    name              text NOT NULL UNIQUE CHECK (name ~ '^[a-z][a-z0-9-]{0,31}$'),
    role              text NOT NULL CHECK (role IN ('app', 'viewer', 'demo')),
    token_hash        bytea NOT NULL UNIQUE,
    token_hint        text NOT NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),
    revoked_at        timestamptz,
    last_seen_at      timestamptz,
    -- What an app last said about itself (PUT /api/heartbeat).
    heartbeat_at      timestamptz,
    waiting           integer NOT NULL DEFAULT 0 CHECK (waiting >= 0),
    waiting_oldest_at timestamptz,
    reruns            boolean NOT NULL DEFAULT false,
    cloud_configured  boolean NOT NULL DEFAULT false,
    cloud_model       text NOT NULL DEFAULT ''
);

-- One AI job: a model call (or a short chain of them) an app ran. The
-- inputs and outputs stay in the app; this is the log.
CREATE TABLE jobs (
    id            bigserial PRIMARY KEY,
    app_id        bigint NOT NULL REFERENCES apps (id),
    ref           text NOT NULL DEFAULT '' CHECK (length(ref) <= 200),
    kind          text NOT NULL CHECK (kind ~ '^[a-z][a-z0-9_-]{0,39}$'),
    provider      text NOT NULL CHECK (provider IN ('ollama', 'claude')),
    model         text NOT NULL DEFAULT '' CHECK (length(model) <= 100),
    state         text NOT NULL CHECK (state IN ('queued', 'running', 'done', 'failed')),
    error         text NOT NULL DEFAULT '' CHECK (length(error) <= 200),
    -- A rerun points at the failed job it retries; that job points back at
    -- the rerun once the rerun has finished, which takes it off the
    -- unresolved list (a failed rerun is listed in its place).
    rerun_of      bigint REFERENCES jobs (id) ON DELETE SET NULL,
    superseded_by bigint REFERENCES jobs (id) ON DELETE SET NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    started_at    timestamptz,
    finished_at   timestamptz,
    updated_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX jobs_created ON jobs (created_at);
CREATE INDEX jobs_active ON jobs (state) WHERE state IN ('queued', 'running');
CREATE INDEX jobs_failed ON jobs (finished_at) WHERE state = 'failed' AND superseded_by IS NULL;
CREATE INDEX jobs_rerun_of ON jobs (rerun_of) WHERE rerun_of IS NOT NULL;

-- Requests from a viewer for an app to do something: rerun a failed job,
-- or run its backlog now. Apps poll for them (POST /api/actions/claim), so
-- model-hub never has to reach into an app.
CREATE TABLE actions (
    id            bigserial PRIMARY KEY,
    app_id        bigint NOT NULL REFERENCES apps (id),
    kind          text NOT NULL CHECK (kind IN ('rerun', 'run_now')),
    job_id        bigint REFERENCES jobs (id) ON DELETE CASCADE,
    target        text CHECK (target IN ('local', 'cloud')),
    state         text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'claimed', 'done', 'failed')),
    requested_by  bigint REFERENCES apps (id),
    requested_at  timestamptz NOT NULL DEFAULT now(),
    claimed_until timestamptz,
    finished_at   timestamptz,
    error         text NOT NULL DEFAULT '' CHECK (length(error) <= 200),
    result_job_id bigint REFERENCES jobs (id) ON DELETE SET NULL,
    CHECK ((kind = 'rerun') = (job_id IS NOT NULL AND target IS NOT NULL))
);
CREATE INDEX actions_open ON actions (app_id, state) WHERE state IN ('pending', 'claimed');
CREATE INDEX actions_by_job ON actions (job_id, requested_at);
