-- +goose Up
-- When the AppView first knew the user's social.coves.actor.profile/self
-- record to exist: written by the AppView, found already there, or indexed
-- from the firehose. NULL means not yet seen; the first value is kept.
ALTER TABLE users ADD COLUMN coves_profile_record_seen_at TIMESTAMPTZ;

-- +goose Down
ALTER TABLE users DROP COLUMN IF EXISTS coves_profile_record_seen_at;
