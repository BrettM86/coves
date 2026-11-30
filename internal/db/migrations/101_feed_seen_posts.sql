-- +goose Up
-- Posts each viewer's client reported as seen in a feed (docs/PRD_DISCOVER_SEEN.md).
-- No foreign keys: a row outlives its post or author until it expires
-- SeenPostsRetentionWindow after first_seen_at. Account erasure deletes a
-- viewer's rows.
CREATE TABLE feed_seen_posts (
    viewer_did TEXT NOT NULL,
    post_uri TEXT NOT NULL,
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (viewer_did, post_uri)
);

CREATE INDEX idx_feed_seen_posts_first_seen_at ON feed_seen_posts (first_seen_at);

-- +goose Down
DROP TABLE IF EXISTS feed_seen_posts;
