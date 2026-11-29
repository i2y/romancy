-- migrate:up
-- MySQL only: SQLite needs no insert lock for a channel, since one connection
-- writes at a time (SEMANTICS §3). The version exists in every dialect so the
-- migration sets stay identical.
SELECT 1;

-- migrate:down
SELECT 1;
