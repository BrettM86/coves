-- +goose Up
-- Private storage for the optional saves OAuth authorization (task 04).
-- Nothing here is shared with oauth_requests or oauth_sessions. Credentials
-- (pending PKCE verifier and DPoP key, grant tokens and DPoP key) and the
-- saved subject are sealed with the dedicated saves credential key, which is
-- held by the process, so a dump of these tables yields no usable secret.

CREATE TABLE saves_auth_requests (
    state TEXT PRIMARY KEY,
    -- The account the request was started for, so account erasure finds a
    -- request whose authorization record was never written.
    did TEXT,
    sealed_request BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_saves_auth_requests_did ON saves_auth_requests(did);

CREATE TABLE saves_grant_sessions (
    did TEXT NOT NULL,
    session_id TEXT NOT NULL,
    sealed_session BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (did, session_id)
);

-- Enrollment fences. A start reads both before its provider round trip and
-- every later write of that start re-checks them in its transaction: owner
-- disconnect advances the generation of the owner on one origin, and cancel
-- or logout advances the epoch of one ordinary session, so a start already
-- at the provider can never be stored or activated afterwards.
CREATE TABLE saves_enrollment_fences (
    owner_did TEXT NOT NULL,
    origin TEXT NOT NULL,
    generation BIGINT NOT NULL DEFAULT 1,
    PRIMARY KEY (owner_did, origin)
);

CREATE TABLE saves_session_fences (
    owner_did TEXT NOT NULL,
    origin TEXT NOT NULL,
    session_id TEXT NOT NULL,
    epoch BIGINT NOT NULL DEFAULT 1,
    PRIMARY KEY (owner_did, origin, session_id)
);

CREATE TABLE saves_authorizations (
    state TEXT PRIMARY KEY,
    phase TEXT NOT NULL CHECK (phase IN ('pending', 'exchanging', 'candidate', 'active', 'retired')),
    owner_did TEXT NOT NULL,
    session_id TEXT NOT NULL,
    origin TEXT NOT NULL,
    purpose TEXT NOT NULL,
    consent_version TEXT NOT NULL,
    generation BIGINT NOT NULL,
    session_epoch BIGINT NOT NULL,
    action TEXT NOT NULL,
    sealed_subject BYTEA,
    -- The web return path and nonce hash or the mobile redirect and code
    -- challenge; cleared once the authorization is active or retired.
    client_binding TEXT NOT NULL DEFAULT '',
    redemption_hash TEXT NOT NULL DEFAULT '',
    grant_session_id TEXT NOT NULL DEFAULT '',
    consented_at TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_saves_authorizations_owner ON saves_authorizations(owner_did);

-- One active grant per ordinary session on one origin.
CREATE UNIQUE INDEX idx_saves_authorizations_one_active ON saves_authorizations(owner_did, origin, session_id)
    WHERE phase = 'active';

-- +goose Down
DROP TABLE IF EXISTS saves_authorizations;
DROP TABLE IF EXISTS saves_session_fences;
DROP TABLE IF EXISTS saves_enrollment_fences;
DROP TABLE IF EXISTS saves_grant_sessions;
DROP TABLE IF EXISTS saves_auth_requests;
