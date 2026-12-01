-- +goose Up
CREATE TABLE orch_usage_observations (
    id           uuid PRIMARY KEY,
    workspace_id uuid NOT NULL,
    owner_id     uuid NOT NULL,
    run_id       uuid NOT NULL,
    seq          bigint NOT NULL,
    provider     text NOT NULL,
    account_ref  text NOT NULL DEFAULT '',
    model        text NOT NULL DEFAULT '',
    observed_at  timestamptz NOT NULL,
    window_start timestamptz,
    window_end   timestamptz,
    known        boolean NOT NULL,
    value        double precision NOT NULL DEFAULT 0,
    unit         text NOT NULL DEFAULT '',
    provenance   text NOT NULL DEFAULT '',
    complete     boolean NOT NULL DEFAULT false,
    UNIQUE (run_id, seq)
);
CREATE INDEX orch_usage_observations_ws_idx
    ON orch_usage_observations (workspace_id, provider, account_ref, observed_at);

CREATE TABLE orch_quota_records (
    id               uuid PRIMARY KEY,
    workspace_id     uuid NOT NULL,
    owner_id         uuid NOT NULL,
    provider         text NOT NULL,
    account_ref      text NOT NULL DEFAULT '',
    scope            text NOT NULL,
    version          bigint NOT NULL,
    reset_at         timestamptz,
    last_observed_at timestamptz,
    source           text NOT NULL DEFAULT '',
    affected_jobs    uuid[] NOT NULL DEFAULT '{}',
    cleared_at       timestamptz,
    UNIQUE (workspace_id, provider, account_ref, scope)
);

CREATE TABLE orch_chat_conversations (
    workspace_id uuid NOT NULL,
    owner_id     uuid NOT NULL,
    last_seq     bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (workspace_id, owner_id)
);

CREATE TABLE orch_chat_messages (
    id               uuid PRIMARY KEY,
    workspace_id     uuid NOT NULL,
    owner_id         uuid NOT NULL,
    seq              bigint NOT NULL,
    role             text NOT NULL,
    status           text NOT NULL,
    content          text NOT NULL DEFAULT '',
    source           text NOT NULL DEFAULT '',
    source_key       text NOT NULL DEFAULT '',
    source_event_id  text NOT NULL DEFAULT '',
    source_url       text NOT NULL DEFAULT '',
    route_source     text NOT NULL DEFAULT '',
    route_destination text NOT NULL DEFAULT '',
    route_provider   text NOT NULL DEFAULT '',
    route_subject    text NOT NULL DEFAULT '',
    route_display_name text NOT NULL DEFAULT '',
    route_login_name text NOT NULL DEFAULT '',
    route_private    boolean NOT NULL DEFAULT false,
    reply_to         uuid,
    run_id           uuid,
    job_id           uuid,
    created_at       timestamptz NOT NULL,
    completed_at     timestamptz,
    UNIQUE (workspace_id, owner_id, seq)
);
CREATE UNIQUE INDEX orch_chat_messages_user_source_idx
    ON orch_chat_messages (workspace_id, source, source_key) WHERE role = 'user';

-- Leases keep their row after release so fencing tokens only ever increase.
CREATE TABLE orch_leases (
    workspace_id uuid NOT NULL,
    kind         text NOT NULL,
    id           text NOT NULL,
    owner_id     uuid NOT NULL,
    holder       text NOT NULL,
    token        bigint NOT NULL,
    expires_at   timestamptz NOT NULL,
    heartbeat_at timestamptz NOT NULL,
    released_at  timestamptz,
    PRIMARY KEY (workspace_id, kind, id)
);
CREATE INDEX orch_leases_expiry_idx ON orch_leases (expires_at) WHERE released_at IS NULL;

-- +goose Down
DROP TABLE orch_leases;
DROP TABLE orch_chat_messages;
DROP TABLE orch_chat_conversations;
DROP TABLE orch_quota_records;
DROP TABLE orch_usage_observations;
