-- +goose Up
-- The terms version an account accepted when it was created through the
-- hosted create-account call, and when. Written only by that call; NULL for
-- every other row.
ALTER TABLE users ADD COLUMN terms_version TEXT;
ALTER TABLE users ADD COLUMN terms_accepted_at TIMESTAMPTZ;

-- Instance-wide count of AppView-triggered emails per UTC calendar day.
CREATE TABLE email_budget_days (
    day DATE PRIMARY KEY,
    sent INTEGER NOT NULL DEFAULT 0 CHECK (sent >= 0)
);

-- Per-account count of AppView-triggered emails in fixed UTC windows: the UTC
-- clock hour ('hour') and the UTC calendar day ('day') starting at
-- window_start.
CREATE TABLE email_budget_account_windows (
    did TEXT NOT NULL CHECK (did <> ''),
    window_kind TEXT NOT NULL CHECK (window_kind IN ('hour', 'day')),
    window_start TIMESTAMPTZ NOT NULL,
    sent INTEGER NOT NULL DEFAULT 0 CHECK (sent >= 0),
    PRIMARY KEY (did, window_kind, window_start)
);

-- +goose Down
DROP TABLE IF EXISTS email_budget_account_windows;
DROP TABLE IF EXISTS email_budget_days;
ALTER TABLE users DROP COLUMN IF EXISTS terms_accepted_at;
ALTER TABLE users DROP COLUMN IF EXISTS terms_version;
