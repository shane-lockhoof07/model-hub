-- The GPU queue: model requests apps hand to model-hub, which runs them on
-- the local model server one at a time. Each request is also a job in the
-- job log (job_id).
--
-- body and result hold the Ollama request and reply, sealed with
-- MODELHUB_BODY_KEYS. The body is cleared when the request finishes and the
-- result shortly after the app fetches it (24 h at most); only the metadata
-- stays, for a week.
CREATE TABLE requests (
    id          bigserial PRIMARY KEY,
    app_id      bigint NOT NULL REFERENCES apps (id),
    job_id      bigint REFERENCES jobs (id) ON DELETE SET NULL,
    model       text NOT NULL CHECK (length(model) BETWEEN 1 AND 100),
    endpoint    text NOT NULL CHECK (endpoint IN ('chat', 'generate', 'embed', 'openai_chat')),
    priority    text NOT NULL CHECK (priority IN ('interactive', 'deadline', 'bulk')),
    not_before  timestamptz,
    deadline    timestamptz,
    state       text NOT NULL DEFAULT 'queued'
                CHECK (state IN ('queued', 'running', 'done', 'failed', 'canceled')),
    attempts    integer NOT NULL DEFAULT 0,
    body        text,
    result      text,
    status_code integer,
    error       text NOT NULL DEFAULT '' CHECK (length(error) <= 200),
    created_at  timestamptz NOT NULL DEFAULT now(),
    started_at  timestamptz,
    finished_at timestamptz,
    fetched_at  timestamptz
);
CREATE INDEX requests_open ON requests (state, created_at) WHERE state IN ('queued', 'running');
CREATE INDEX requests_app ON requests (app_id, id);
