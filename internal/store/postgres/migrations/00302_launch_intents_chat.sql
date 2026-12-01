-- +goose Up
-- Chat runs belong to no job, so their launch intents are keyed by run.
-- Existing rows all carry a job_id and stay valid.
ALTER TABLE orch_launch_intents ALTER COLUMN job_id DROP NOT NULL;
ALTER TABLE orch_launch_intents ADD CONSTRAINT orch_launch_intents_owner
    CHECK ((job_id IS NOT NULL) OR (run_id IS NOT NULL));
CREATE INDEX orch_launch_intents_run ON orch_launch_intents (workspace_id, run_id) WHERE job_id IS NULL;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM orch_launch_intents WHERE job_id IS NULL) THEN
        RAISE EXCEPTION 'unsettled chat launch intents exist; settle them before downgrading';
    END IF;
END $$;
-- +goose StatementEnd
DROP INDEX orch_launch_intents_run;
ALTER TABLE orch_launch_intents DROP CONSTRAINT orch_launch_intents_owner;
ALTER TABLE orch_launch_intents ALTER COLUMN job_id SET NOT NULL;
