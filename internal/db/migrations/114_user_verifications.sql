-- +goose Up
-- Verifications Coves itself has confirmed for an account, one row per
-- method. Only 'email' exists today; the CHECK keeps unknown methods out
-- until a migration adds them.
CREATE TABLE user_verifications (
    did TEXT NOT NULL,
    method TEXT NOT NULL CHECK (method = 'email'),
    verified_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (did, method)
);

-- The one pending signed-in email verification code per account. code_hash is
-- a keyed hash of the emailed code; the code and the address are never stored.
-- A row whose wrong_attempts has reached the limit is void. A new code request
-- replaces the row; a successful confirmation deletes it.
CREATE TABLE email_verification_codes (
    did TEXT PRIMARY KEY,
    code_hash TEXT NOT NULL,
    wrong_attempts INTEGER NOT NULL DEFAULT 0,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- +goose Down
DROP TABLE IF EXISTS email_verification_codes;
DROP TABLE IF EXISTS user_verifications;
