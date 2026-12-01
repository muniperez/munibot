-- +goose Up
-- A holder can be missing after an interrupted legacy launch; recovery
-- reconciles it against runs rather than relying on a foreign key to runs.
CREATE TABLE orch_capacity_slots (
    holder uuid PRIMARY KEY,
    workspace_id uuid NOT NULL,
    pool text NOT NULL CHECK (pool IN ('work', 'chat')),
    provider text NOT NULL,
    account_ref text NOT NULL,
    reserved_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

-- +goose Down
DROP TABLE orch_capacity_slots;
