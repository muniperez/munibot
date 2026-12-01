-- +goose Up
-- Durable record of sandbox creations that may have been sent but whose
-- outcome is unknown. run_id is nullable because check sandboxes are
-- attributed to a job only.
CREATE TABLE orch_launch_intents (
    id uuid PRIMARY KEY,
    workspace_id uuid NOT NULL,
    job_id uuid NOT NULL,
    run_id uuid,
    created_at timestamptz NOT NULL
);
CREATE INDEX orch_launch_intents_job ON orch_launch_intents (workspace_id, job_id);

-- +goose Down
DROP TABLE orch_launch_intents;
