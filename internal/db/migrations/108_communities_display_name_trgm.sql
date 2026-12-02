-- +goose Up
-- community.search matches display_name with ILIKE '%q%' alongside name and
-- description, which already have trigram indexes (005). Without this one the
-- OR forces a sequential scan of communities on every search keystroke.
CREATE INDEX IF NOT EXISTS idx_communities_display_name_trgm
    ON communities USING gin (display_name gin_trgm_ops);

-- +goose Down
DROP INDEX IF EXISTS idx_communities_display_name_trgm;
