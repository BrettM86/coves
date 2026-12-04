-- +goose Up
-- Sign-up tickets issued by social.coves.actor.requestSignupEmailCode before
-- any account exists. Only hashes are stored: ticket_hash is the SHA-256 of
-- the returned ticket, email_hash and code_hash are keyed hashes of the
-- normalized address and the emailed code. code_hash is NULL when
-- verification was skipped. Expired rows are deleted by the next code request.
CREATE TABLE signup_email_tickets (
    ticket_hash TEXT PRIMARY KEY,
    email_hash TEXT NOT NULL,
    code_hash TEXT NULL,
    wrong_attempts INTEGER NOT NULL DEFAULT 0,
    expires_at TIMESTAMPTZ NOT NULL,
    used_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_signup_email_tickets_expires_at ON signup_email_tickets (expires_at);

-- +goose Down
DROP TABLE IF EXISTS signup_email_tickets;
