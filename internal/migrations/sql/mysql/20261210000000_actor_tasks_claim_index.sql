-- migrate:up
-- A claim takes the oldest open task of its channel that no other claim holds,
-- with SELECT ... FOR UPDATE SKIP LOCKED (SEMANTICS §4). MySQL locks every row
-- a locking read reads. Without the claim order in the index, a claim reads
-- and locks all open tasks of its channel to sort them, and a concurrent claim
-- skips them all and finds none. One statement replaces the index under the
-- same name, so running it again (two workers migrating at once) only
-- rebuilds it.
ALTER TABLE actor_tasks
    DROP INDEX idx_actor_tasks_channel_state,
    ADD INDEX idx_actor_tasks_channel_state (channel, state, created_at, id);

-- migrate:down
ALTER TABLE actor_tasks
    DROP INDEX idx_actor_tasks_channel_state,
    ADD INDEX idx_actor_tasks_channel_state (channel, state);
