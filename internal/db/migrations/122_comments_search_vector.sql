-- +goose Up
-- Store the comment search vector so the planner always uses the GIN index
-- (migration 123) and ranking never re-tokenises comment bodies. The english
-- config and the 100,000-character bound match posts.search_vector (044): the
-- firehose can index federated content that never passed the local API's
-- caps, and the bound keeps the vector below tsvector's 1 MiB limit.
-- ADD COLUMN ... GENERATED ... STORED rewrites comments under an ACCESS
-- EXCLUSIVE lock; the index is built separately and concurrently in 123.
ALTER TABLE comments ADD COLUMN search_vector tsvector
    GENERATED ALWAYS AS (to_tsvector('english', left(content, 100000))) STORED;

-- +goose Down
ALTER TABLE comments DROP COLUMN IF EXISTS search_vector;
