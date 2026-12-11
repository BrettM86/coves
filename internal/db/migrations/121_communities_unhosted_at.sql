-- +goose Up
-- Set when the community's host deleted its social.coves.community.hosting
-- record; an unhosted community is left out of name, handle and listing reads
-- until a hosting record for it arrives again.
ALTER TABLE communities ADD COLUMN unhosted_at TIMESTAMPTZ;

-- +goose Down
ALTER TABLE communities DROP COLUMN unhosted_at;
