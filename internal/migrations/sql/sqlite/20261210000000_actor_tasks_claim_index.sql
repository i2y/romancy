-- migrate:up
-- SQLite has one writer and claims without SKIP LOCKED (SEMANTICS §4). With
-- the claim order in the index, a claim reads its channel's open tasks in
-- that order instead of sorting them all.
DROP INDEX IF EXISTS idx_actor_tasks_channel_state;
CREATE INDEX IF NOT EXISTS idx_actor_tasks_channel_state ON actor_tasks(channel, state, created_at, id);

-- migrate:down
DROP INDEX IF EXISTS idx_actor_tasks_channel_state;
CREATE INDEX IF NOT EXISTS idx_actor_tasks_channel_state ON actor_tasks(channel, state);
