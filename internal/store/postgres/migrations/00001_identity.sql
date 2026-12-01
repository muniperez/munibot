-- +goose Up
CREATE TABLE users (
    id          uuid PRIMARY KEY,
    created_at  timestamptz NOT NULL DEFAULT now(),
    disabled_at timestamptz
);

CREATE TABLE principals (
    id                 uuid PRIMARY KEY,
    user_id            uuid NOT NULL REFERENCES users (id),
    provider           text NOT NULL CHECK (provider <> ''),
    external_subject   text NOT NULL CHECK (external_subject <> ''),
    display_name       text NOT NULL DEFAULT '',
    login_name         text NOT NULL DEFAULT '',
    profile_updated_at timestamptz,
    created_at         timestamptz NOT NULL DEFAULT now(),
    disabled_at        timestamptz,
    -- Unique even when disabled: reassigning a subject needs an audited operation.
    CONSTRAINT principals_provider_subject_key UNIQUE (provider, external_subject)
);
CREATE INDEX principals_user_id_idx ON principals (user_id);

-- A workspace is its own scope, so its id is the workspace_id of everything it owns.
CREATE TABLE workspaces (
    id                 uuid PRIMARY KEY,
    name               text NOT NULL,
    created_at         timestamptz NOT NULL DEFAULT now(),
    created_by_user_id uuid NOT NULL REFERENCES users (id),
    -- Guard counter bumped by membership changes to serialize them.
    version            bigint NOT NULL DEFAULT 0
);

CREATE TABLE memberships (
    workspace_id       uuid NOT NULL REFERENCES workspaces (id),
    user_id            uuid NOT NULL REFERENCES users (id),
    role               text NOT NULL CHECK (role IN ('owner', 'operator', 'viewer')),
    created_at         timestamptz NOT NULL DEFAULT now(),
    created_by_user_id uuid REFERENCES users (id),
    revoked_at         timestamptz,
    PRIMARY KEY (workspace_id, user_id)
);
CREATE INDEX memberships_user_workspace_idx ON memberships (user_id, workspace_id);

CREATE TABLE audit_events (
    id            uuid PRIMARY KEY,
    workspace_id  uuid REFERENCES workspaces (id),
    actor_user_id uuid REFERENCES users (id),
    action        text NOT NULL,
    target_type   text NOT NULL DEFAULT '',
    target_id     text NOT NULL DEFAULT '',
    decision      text NOT NULL CHECK (decision IN ('allow', 'deny')),
    reason_code   text NOT NULL DEFAULT '',
    source        text NOT NULL DEFAULT '',
    source_key    text NOT NULL DEFAULT '',
    source_event  text NOT NULL DEFAULT '',
    source_url    text NOT NULL DEFAULT '',
    occurred_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_events_workspace_time_idx ON audit_events (workspace_id, occurred_at DESC);

-- +goose StatementBegin
CREATE FUNCTION audit_events_append_only() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'audit_events is append-only' USING ERRCODE = 'restrict_violation';
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER audit_events_no_change
    BEFORE UPDATE OR DELETE ON audit_events
    FOR EACH ROW EXECUTE FUNCTION audit_events_append_only();
CREATE TRIGGER audit_events_no_truncate
    BEFORE TRUNCATE ON audit_events
    FOR EACH STATEMENT EXECUTE FUNCTION audit_events_append_only();

-- Single-use codes, stored only by SHA-256 hash. Owner-enrollment codes are
-- issued before any workspace or user exists, so both references are nullable.
CREATE TABLE one_time_codes (
    id           uuid PRIMARY KEY,
    purpose      text NOT NULL CHECK (purpose IN ('owner_enrollment', 'discord_link')),
    hash         bytea NOT NULL UNIQUE CHECK (octet_length(hash) = 32),
    workspace_id uuid REFERENCES workspaces (id),
    owner_id     uuid REFERENCES users (id),
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    consumed_at  timestamptz,
    CHECK (purpose = 'owner_enrollment' OR (workspace_id IS NOT NULL AND owner_id IS NOT NULL))
);
CREATE INDEX one_time_codes_owner_idx ON one_time_codes (purpose, owner_id) WHERE consumed_at IS NULL;

-- +goose Down
DROP TABLE one_time_codes;
DROP TABLE audit_events;
DROP FUNCTION audit_events_append_only();
DROP TABLE memberships;
DROP TABLE workspaces;
DROP TABLE principals;
DROP TABLE users;
