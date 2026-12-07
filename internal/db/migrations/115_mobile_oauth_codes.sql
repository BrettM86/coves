-- +goose Up
-- A mobile sign-in that sends a PKCE-style challenge and its own state gets a
-- one-time code instead of a token in the deep link. Both columns are NULL for
-- legacy mobile flows and web flows.
ALTER TABLE oauth_requests
    ADD COLUMN mobile_code_challenge TEXT,
    ADD COLUMN mobile_app_state TEXT;

-- One-time mobile authorization codes. code_hash is the lowercase hex SHA-256
-- of the code; the code itself is never stored. Redemption deletes the row.
CREATE TABLE oauth_mobile_codes (
    code_hash TEXT PRIMARY KEY,
    did TEXT NOT NULL,
    session_id TEXT NOT NULL,
    handle TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_oauth_mobile_codes_expires_at ON oauth_mobile_codes (expires_at);

-- +goose Down
DROP TABLE IF EXISTS oauth_mobile_codes;
ALTER TABLE oauth_requests
    DROP COLUMN IF EXISTS mobile_app_state,
    DROP COLUMN IF EXISTS mobile_code_challenge;
