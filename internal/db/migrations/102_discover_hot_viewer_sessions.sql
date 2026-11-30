-- +goose Up
-- Each signed-in viewer's Discover Hot session (docs/PRD_DISCOVER_SEEN.md).
-- The away window [previous_session_end, session_start] gives older posts
-- away credit at snapshot build. No foreign key: account erasure deletes a
-- viewer's row.
CREATE TABLE discover_hot_viewer_sessions (
    viewer_did TEXT PRIMARY KEY,
    session_start TIMESTAMPTZ NOT NULL,
    last_request_at TIMESTAMPTZ NOT NULL,
    previous_session_end TIMESTAMPTZ NOT NULL
);

-- +goose Down
DROP TABLE IF EXISTS discover_hot_viewer_sessions;
