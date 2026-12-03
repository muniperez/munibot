-- +goose Up
-- Receipts belong to the workspace itself; unknown actors have no user ID.
CREATE TABLE event_receipts (
    id             uuid PRIMARY KEY,
    workspace_id   uuid NOT NULL REFERENCES workspaces (id),
    source         text NOT NULL CHECK (source <> ''),
    source_key     text NOT NULL CHECK (source_key <> ''),
    source_event   text NOT NULL,
    source_url     text NOT NULL,
    action         text NOT NULL CHECK (action <> ''),
    actor_user_id  uuid REFERENCES users (id),
    outcome        text NOT NULL CHECK (outcome IN ('applied', 'denied', 'ignored')),
    code           text NOT NULL CHECK (outcome <> 'denied' OR code <> ''),
    target_type    text NOT NULL,
    target_id      text NOT NULL,
    job_event_seq  bigint NOT NULL,
    created_at     timestamptz NOT NULL,
    UNIQUE (workspace_id, source, source_key)
);

CREATE TABLE discord_job_status (
    workspace_id      uuid NOT NULL,
    owner_id          uuid NOT NULL,
    job_id            uuid NOT NULL,
    channel_id        text NOT NULL CHECK (channel_id <> ''),
    anchor_message_id text NOT NULL,
    thread_id         text,
    status_message_id text NOT NULL,
    last_seq          bigint NOT NULL,
    pending_since     timestamptz,
    version           bigint NOT NULL CHECK (version > 0),
    PRIMARY KEY (workspace_id, job_id),
    UNIQUE (workspace_id, thread_id),
    FOREIGN KEY (workspace_id, job_id) REFERENCES jobs (workspace_id, id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE discord_job_status;
DROP TABLE event_receipts;
