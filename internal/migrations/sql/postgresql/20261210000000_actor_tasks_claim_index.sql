-- migrate:up
-- A claim takes the oldest open task of its channel that no other claim holds,
-- with SELECT ... FOR UPDATE SKIP LOCKED (SEMANTICS §4). With the claim order
-- in the index, it reads the channel's open tasks in that order and stops at
-- the first free one instead of sorting them all. The index keeps its name, so
-- two workers that run this migration at once leave the same index.
DROP INDEX IF EXISTS idx_actor_tasks_channel_state;
CREATE INDEX IF NOT EXISTS idx_actor_tasks_channel_state ON actor_tasks(channel, state, created_at, id);

-- migrate:down
DROP INDEX IF EXISTS idx_actor_tasks_channel_state;
CREATE INDEX IF NOT EXISTS idx_actor_tasks_channel_state ON actor_tasks(channel, state);
