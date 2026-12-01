-- migrate:up
-- A resumption claim takes the oldest running instances of its framework that
-- no other claim holds (SEMANTICS §1). With the claim order in the index, it
-- reads them in that order and stops at the batch size instead of sorting them
-- all.
CREATE INDEX IF NOT EXISTS idx_instances_claim ON workflow_instances(status, framework, updated_at);

-- migrate:down
DROP INDEX IF EXISTS idx_instances_claim;
