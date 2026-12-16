-- +goose Up
-- Counts a bridged community's home instance reports, from the
-- social.coves.community.bridgedStats record a trusted bridge writes to the
-- community's repo. bridged_stats_as_of is NULL when the community has no
-- such record; the other counts are NULL when the home instance does not
-- report them.
ALTER TABLE communities
    ADD COLUMN bridged_subscriber_count INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN bridged_post_count INTEGER,
    ADD COLUMN bridged_comment_count INTEGER,
    ADD COLUMN bridged_active_users_month INTEGER,
    ADD COLUMN bridged_stats_as_of TIMESTAMPTZ;

-- +goose Down
ALTER TABLE communities
    DROP COLUMN IF EXISTS bridged_subscriber_count,
    DROP COLUMN IF EXISTS bridged_post_count,
    DROP COLUMN IF EXISTS bridged_comment_count,
    DROP COLUMN IF EXISTS bridged_active_users_month,
    DROP COLUMN IF EXISTS bridged_stats_as_of;
