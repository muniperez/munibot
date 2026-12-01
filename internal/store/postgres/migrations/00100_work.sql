-- +goose Up
-- Work records: projects, requests, jobs (with event history), plans,
-- subtasks, runs, worker events, artifacts and deliveries. Every table has
-- non-null workspace_id and owner_id. Foreign keys are composite on
-- (workspace_id, id) so a reference can never cross workspaces. Identity
-- tables live in another migration range, so users/principals are plain
-- columns without foreign keys.

CREATE TABLE projects (
    id                    uuid PRIMARY KEY,
    workspace_id          uuid        NOT NULL,
    owner_id              uuid        NOT NULL,
    name                  text        NOT NULL,
    repository_id         bigint      NOT NULL,
    repository_owner      text        NOT NULL,
    repository_name       text        NOT NULL,
    installation_id       bigint      NOT NULL DEFAULT 0,
    base_ref              text        NOT NULL,
    checks                jsonb       NOT NULL DEFAULT '[]',
    approval_policy       text        NOT NULL DEFAULT 'none'
        CHECK (approval_policy IN ('none', 'plan', 'plan_and_publish')),
    gate_timeout_ns       bigint      NOT NULL DEFAULT 0,
    protected_path_opt_ins text[]     NOT NULL DEFAULT '{}',
    extra_protected_paths text[]      NOT NULL DEFAULT '{}',
    created_at            timestamptz NOT NULL,
    updated_at            timestamptz NOT NULL,
    UNIQUE (workspace_id, id),
    UNIQUE (workspace_id, repository_id)
);

CREATE TABLE requests (
    id                   uuid PRIMARY KEY,
    workspace_id         uuid        NOT NULL,
    owner_id             uuid        NOT NULL,
    principal_id         uuid,
    project_id           uuid        NOT NULL,
    source               text        NOT NULL,
    source_key           text        NOT NULL,
    source_event_id      text        NOT NULL DEFAULT '',
    source_url           text        NOT NULL DEFAULT '',
    text                 text        NOT NULL DEFAULT '',
    issue_repository_id  bigint,
    issue_id             bigint,
    issue_number         integer,
    issue_url            text        NOT NULL DEFAULT '',
    snapshot             jsonb,
    received_at          timestamptz NOT NULL,
    UNIQUE (workspace_id, id),
    -- Lets jobs prove they share their request's owner.
    UNIQUE (workspace_id, id, owner_id),
    UNIQUE (workspace_id, source, source_key),
    FOREIGN KEY (workspace_id, project_id) REFERENCES projects (workspace_id, id)
);

CREATE INDEX requests_issue_idx ON requests (workspace_id, issue_repository_id, issue_number)
    WHERE issue_number IS NOT NULL;

CREATE TABLE jobs (
    id                      uuid PRIMARY KEY,
    workspace_id            uuid        NOT NULL,
    owner_id                uuid        NOT NULL,
    request_id              uuid        NOT NULL,
    project_id              uuid        NOT NULL,
    initiator_user_id       uuid        NOT NULL,
    initiator_principal_id  uuid,
    state                   text        NOT NULL,
    version                 bigint      NOT NULL CHECK (version >= 1),
    event_seq               bigint      NOT NULL DEFAULT 0,
    resume_phase            text        NOT NULL DEFAULT '',
    eligible_at             timestamptz,
    hold_reason             text        NOT NULL DEFAULT '',
    failure_code            text        NOT NULL DEFAULT '',
    repository_id           bigint      NOT NULL,
    base_ref                text        NOT NULL,
    base_sha                text        NOT NULL DEFAULT '',
    head_sha                text        NOT NULL DEFAULT '',
    approval_policy         text        NOT NULL
        CHECK (approval_policy IN ('none', 'plan', 'plan_and_publish')),
    gate_timeout_ns         bigint      NOT NULL DEFAULT 0,
    plan_revision           integer     NOT NULL DEFAULT 0,
    gate                    jsonb,
    approved_plan_revision  integer     NOT NULL DEFAULT 0,
    approved_publish        jsonb,
    cancellation            jsonb,
    transient_retries       integer     NOT NULL DEFAULT 0,
    corrective_rounds       integer     NOT NULL DEFAULT 0,
    created_at              timestamptz NOT NULL,
    updated_at              timestamptz NOT NULL,
    UNIQUE (workspace_id, id),
    UNIQUE (workspace_id, request_id),
    FOREIGN KEY (workspace_id, request_id, owner_id) REFERENCES requests (workspace_id, id, owner_id),
    FOREIGN KEY (workspace_id, project_id) REFERENCES projects (workspace_id, id)
);

CREATE INDEX jobs_state_idx ON jobs (workspace_id, state, created_at DESC);
CREATE INDEX jobs_project_idx ON jobs (workspace_id, project_id, created_at DESC);
-- Supports the cross-workspace recovery scan of nonterminal jobs.
CREATE INDEX jobs_nonterminal_idx ON jobs (id)
    WHERE state NOT IN ('completed', 'rejected', 'failed', 'cancelled');

CREATE TABLE job_events (
    job_id        uuid        NOT NULL,
    seq           bigint      NOT NULL CHECK (seq >= 1),
    workspace_id  uuid        NOT NULL,
    owner_id      uuid        NOT NULL,
    from_state    text        NOT NULL,
    to_state      text        NOT NULL,
    reason        text        NOT NULL DEFAULT '',
    actor_user_id uuid,
    gate_kind     text        NOT NULL DEFAULT '',
    decision      text        NOT NULL DEFAULT '',
    cancellation  jsonb,
    at            timestamptz NOT NULL,
    PRIMARY KEY (job_id, seq),
    FOREIGN KEY (workspace_id, job_id) REFERENCES jobs (workspace_id, id)
);

CREATE TABLE plans (
    job_id           uuid        NOT NULL,
    revision         integer     NOT NULL CHECK (revision >= 1),
    workspace_id     uuid        NOT NULL,
    owner_id         uuid        NOT NULL,
    document         jsonb       NOT NULL,
    base_sha         text        NOT NULL DEFAULT '',
    planner_attempt  integer     NOT NULL DEFAULT 0,
    created_at       timestamptz NOT NULL,
    PRIMARY KEY (job_id, revision),
    FOREIGN KEY (workspace_id, job_id) REFERENCES jobs (workspace_id, id)
);

CREATE TABLE subtasks (
    id                uuid PRIMARY KEY,
    workspace_id      uuid        NOT NULL,
    owner_id          uuid        NOT NULL,
    job_id            uuid        NOT NULL,
    key               text        NOT NULL,
    plan_revision     integer     NOT NULL DEFAULT 0,
    corrective_round  integer     NOT NULL DEFAULT 0,
    spec              jsonb       NOT NULL,
    state             text        NOT NULL,
    version           bigint      NOT NULL DEFAULT 0,
    parent_sha        text        NOT NULL DEFAULT '',
    result_sha        text        NOT NULL DEFAULT '',
    attempts          integer     NOT NULL DEFAULT 0,
    route_provider    text        NOT NULL DEFAULT '',
    route_transport   text        NOT NULL DEFAULT '',
    route_model       text        NOT NULL DEFAULT '',
    route_account_ref text        NOT NULL DEFAULT '',
    reason            text        NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL,
    updated_at        timestamptz NOT NULL,
    UNIQUE (workspace_id, id),
    UNIQUE (job_id, key),
    FOREIGN KEY (workspace_id, job_id) REFERENCES jobs (workspace_id, id)
);

CREATE TABLE runs (
    id                     uuid PRIMARY KEY,
    workspace_id           uuid        NOT NULL,
    owner_id               uuid        NOT NULL,
    job_id                 uuid,
    subtask_id             uuid,
    kind                   text        NOT NULL,
    attempt                integer     NOT NULL DEFAULT 0,
    version                bigint      NOT NULL DEFAULT 0,
    requested_provider     text        NOT NULL DEFAULT '',
    requested_transport    text        NOT NULL DEFAULT '',
    requested_model        text        NOT NULL DEFAULT '',
    requested_account_ref  text        NOT NULL DEFAULT '',
    selected_provider      text        NOT NULL DEFAULT '',
    selected_transport     text        NOT NULL DEFAULT '',
    selected_model         text        NOT NULL DEFAULT '',
    selected_account_ref   text        NOT NULL DEFAULT '',
    selection_reason       text        NOT NULL DEFAULT '',
    cli_version            text        NOT NULL DEFAULT '',
    session_ref            text        NOT NULL DEFAULT '',
    sandbox_id             text        NOT NULL DEFAULT '',
    worktree_path          text        NOT NULL DEFAULT '',
    branch                 text        NOT NULL DEFAULT '',
    checkpoint_sha         text        NOT NULL DEFAULT '',
    last_event_seq         bigint      NOT NULL DEFAULT 0,
    status                 text        NOT NULL,
    failure_category       text        NOT NULL DEFAULT '',
    started_at             timestamptz,
    finished_at            timestamptz,
    UNIQUE (workspace_id, id),
    -- MATCH SIMPLE: chat runs have no job or subtask and skip these checks.
    FOREIGN KEY (workspace_id, job_id) REFERENCES jobs (workspace_id, id),
    FOREIGN KEY (workspace_id, subtask_id) REFERENCES subtasks (workspace_id, id)
);

CREATE INDEX runs_job_idx ON runs (workspace_id, job_id, id);
-- Supports the cross-workspace recovery scan of active runs.
CREATE INDEX runs_active_idx ON runs (id)
    WHERE status IN ('starting', 'running');

CREATE TABLE worker_events (
    run_id            uuid        NOT NULL,
    seq               bigint      NOT NULL,
    workspace_id      uuid        NOT NULL,
    owner_id          uuid        NOT NULL,
    kind              text        NOT NULL,
    provider_event_id text        NOT NULL DEFAULT '',
    summary           text        NOT NULL DEFAULT '' CHECK (octet_length(summary) <= 4096),
    attributes        jsonb       NOT NULL DEFAULT '{}' CHECK (octet_length(attributes::text) <= 16384),
    at                timestamptz NOT NULL,
    PRIMARY KEY (run_id, seq),
    FOREIGN KEY (workspace_id, run_id) REFERENCES runs (workspace_id, id)
);

CREATE TABLE artifacts (
    id            uuid PRIMARY KEY,
    workspace_id  uuid        NOT NULL,
    owner_id      uuid        NOT NULL,
    job_id        uuid        NOT NULL,
    run_id        uuid,
    kind          text        NOT NULL,
    ref           text        NOT NULL DEFAULT '',
    summary       text        NOT NULL DEFAULT '',
    uri           text        NOT NULL DEFAULT '',
    attributes    jsonb       NOT NULL DEFAULT '{}',
    created_at    timestamptz NOT NULL,
    FOREIGN KEY (workspace_id, job_id) REFERENCES jobs (workspace_id, id),
    FOREIGN KEY (workspace_id, run_id) REFERENCES runs (workspace_id, id)
);

CREATE INDEX artifacts_job_idx ON artifacts (workspace_id, job_id, created_at, id);

CREATE TABLE deliveries (
    id                uuid PRIMARY KEY,
    workspace_id      uuid        NOT NULL,
    owner_id          uuid        NOT NULL,
    job_id            uuid        NOT NULL,
    effect            text        NOT NULL,
    version           bigint      NOT NULL DEFAULT 0,
    target            text        NOT NULL DEFAULT '',
    expected_revision text        NOT NULL DEFAULT '',
    status            text        NOT NULL
        CHECK (status IN ('pending', 'uncertain', 'confirmed')),
    applied_seq       bigint      NOT NULL DEFAULT 0,
    remote_id         text        NOT NULL DEFAULT '',
    number            integer     NOT NULL DEFAULT 0,
    url               text        NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL,
    updated_at        timestamptz NOT NULL,
    UNIQUE (workspace_id, job_id, effect),
    FOREIGN KEY (workspace_id, job_id) REFERENCES jobs (workspace_id, id)
);

-- Supports the cross-workspace recovery scan of unconfirmed deliveries.
CREATE INDEX deliveries_unconfirmed_idx ON deliveries (id)
    WHERE status IN ('pending', 'uncertain');

-- +goose Down
DROP TABLE deliveries;
DROP TABLE artifacts;
DROP TABLE worker_events;
DROP TABLE runs;
DROP TABLE subtasks;
DROP TABLE plans;
DROP TABLE job_events;
DROP TABLE jobs;
DROP TABLE requests;
DROP TABLE projects;
