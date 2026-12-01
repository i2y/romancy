-- migrate:up
-- A resumption claim takes the oldest running instances that no other claim
-- holds, with SELECT ... ORDER BY updated_at LIMIT n FOR UPDATE SKIP LOCKED
-- (SEMANTICS §1). MySQL locks every row a locking read reads. When it sorts
-- the candidates, a claim locks them all and a concurrent claim finds none.
-- Claims name this index in an optimizer hint, so they read the candidates of
-- one status in claim order and lock only the rows they claim.
CREATE INDEX idx_instances_claim ON workflow_instances(status, framework, updated_at);

-- migrate:down
DROP INDEX idx_instances_claim ON workflow_instances;
