-- +goose Up
-- Display only. Aggregator registration and permissions stay in aggregators.
ALTER TABLE users ADD COLUMN origin_bot boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE users DROP COLUMN origin_bot;
