-- +goose Up
-- An origin-only delivery has an order, but cannot date protected text
-- or replace a retained delete bound. Keep no content across erasure.
ALTER TABLE profile_progress ADD COLUMN origin_rev text COLLATE "C";

-- +goose Down
-- Disposable predecessor fixtures only. Roll forward after cutover.
ALTER TABLE profile_progress DROP COLUMN origin_rev;
