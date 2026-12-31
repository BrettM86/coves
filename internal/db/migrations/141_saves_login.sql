-- +goose Up
-- Only the browser bindings and session lifetime live in the backed-up
-- ordinary tables. A restore must not recover even pending Space authority.
CREATE TABLE saves_login_requests (
    state TEXT PRIMARY KEY REFERENCES oauth_requests(state) ON DELETE CASCADE,
    sealed_request BYTEA NOT NULL
);

CREATE TABLE saves_login_sessions (
    did TEXT NOT NULL,
    session_id TEXT NOT NULL,
    sealed_session BYTEA NOT NULL,
    sealed_offer BYTEA,
    PRIMARY KEY (did, session_id),
    FOREIGN KEY (did, session_id) REFERENCES oauth_sessions(did, session_id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE saves_login_sessions;
DROP TABLE saves_login_requests;
