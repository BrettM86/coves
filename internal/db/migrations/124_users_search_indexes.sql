-- +goose Up
-- +goose NO TRANSACTION
-- People search (social.coves.actor.searchActors, searchActorsTypeahead) over
-- users: trigram GIN indexes on the handle's first label
-- (split_part(handle, '.', 1)), display_name and origin_username serve the
-- substring tier, and lower(...) text_pattern_ops btrees on handle,
-- display_name and origin_username serve the prefix tier. The substring tier
-- matches only the handle's first label so a fragment of a bridge host's
-- domain does not match every bridged handle. Built CONCURRENTLY so users is
-- not locked for the build. An
-- interrupted concurrent build leaves an INVALID index of the same name, so
-- each is dropped first and a repeated run rebuilds it.
DROP INDEX CONCURRENTLY IF EXISTS idx_users_handle_first_label_trgm;
CREATE INDEX CONCURRENTLY idx_users_handle_first_label_trgm ON users USING gin (split_part(handle, '.', 1) gin_trgm_ops);

DROP INDEX CONCURRENTLY IF EXISTS idx_users_display_name_trgm;
CREATE INDEX CONCURRENTLY idx_users_display_name_trgm ON users USING gin (display_name gin_trgm_ops);

DROP INDEX CONCURRENTLY IF EXISTS idx_users_origin_username_trgm;
CREATE INDEX CONCURRENTLY idx_users_origin_username_trgm ON users USING gin (origin_username gin_trgm_ops);

DROP INDEX CONCURRENTLY IF EXISTS idx_users_handle_lower_pattern;
CREATE INDEX CONCURRENTLY idx_users_handle_lower_pattern ON users (lower(handle) text_pattern_ops);

DROP INDEX CONCURRENTLY IF EXISTS idx_users_display_name_lower_pattern;
CREATE INDEX CONCURRENTLY idx_users_display_name_lower_pattern ON users (lower(display_name) text_pattern_ops);

DROP INDEX CONCURRENTLY IF EXISTS idx_users_origin_username_lower_pattern;
CREATE INDEX CONCURRENTLY idx_users_origin_username_lower_pattern ON users (lower(origin_username) text_pattern_ops);

-- +goose Down
-- +goose NO TRANSACTION
DROP INDEX CONCURRENTLY IF EXISTS idx_users_handle_first_label_trgm;
DROP INDEX CONCURRENTLY IF EXISTS idx_users_display_name_trgm;
DROP INDEX CONCURRENTLY IF EXISTS idx_users_origin_username_trgm;
DROP INDEX CONCURRENTLY IF EXISTS idx_users_handle_lower_pattern;
DROP INDEX CONCURRENTLY IF EXISTS idx_users_display_name_lower_pattern;
DROP INDEX CONCURRENTLY IF EXISTS idx_users_origin_username_lower_pattern;
