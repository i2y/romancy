-- migrate:up
-- The insert lock of each channel (SEMANTICS §3). A transaction that inserts
-- into channel_messages first takes the exclusive lock on its channel's row
-- here, with INSERT ... ON DUPLICATE KEY UPDATE channel = channel, and keeps
-- it until it commits or rolls back. The ids of one channel then commit in id
-- order. MySQL has no transaction-scoped advisory lock, and GET_LOCK belongs
-- to the session. The column matches channel_messages.channel, so channel
-- names that the collation compares equal share one lock. A row may be
-- deleted at any time, and the next insert creates it again.
CREATE TABLE IF NOT EXISTS channel_publish_locks (
    channel VARCHAR(255) NOT NULL PRIMARY KEY
);

-- migrate:down
DROP TABLE IF EXISTS channel_publish_locks;
