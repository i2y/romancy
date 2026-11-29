-- migrate:up
-- MySQL only: PostgreSQL takes the insert lock of a channel with a
-- transaction-scoped advisory lock and needs no table (SEMANTICS §3). The
-- version exists in every dialect so the migration sets stay identical.
SELECT 1;

-- migrate:down
SELECT 1;
