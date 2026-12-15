-- +goose Up
-- +goose NO TRANSACTION
-- GIN index over comments.search_vector (122) for social.coves.feed.searchComments,
-- built CONCURRENTLY so the heavily written comments table is not locked for
-- the build. An interrupted concurrent build leaves an INVALID index of this
-- name, so it is dropped first and a repeated run rebuilds it.
DROP INDEX CONCURRENTLY IF EXISTS idx_comments_search_vector;
CREATE INDEX CONCURRENTLY idx_comments_search_vector ON comments USING gin (search_vector)
    WHERE deleted_at IS NULL;

-- +goose Down
-- +goose NO TRANSACTION
DROP INDEX CONCURRENTLY IF EXISTS idx_comments_search_vector;
