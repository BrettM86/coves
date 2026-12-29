-- +goose Up
-- All rows seeded by 126 have users projections. A pre-user handle
-- reserves its name only while paired; otherwise it is history alone.
ALTER TABLE account_identities ADD COLUMN handle_reserved boolean NOT NULL DEFAULT true;
CREATE UNIQUE INDEX account_identity_handle ON account_identities(handle)
    WHERE handle <> '' AND (paired OR handle_reserved);

-- One lease per caller: cancellation cannot release a concurrent lookup.
CREATE TABLE account_discoveries (
    claim bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    did text NOT NULL,
    expires_at timestamptz NOT NULL DEFAULT clock_timestamp() + interval '2 minutes'
);
CREATE INDEX account_discoveries_subject ON account_discoveries (did, expires_at);
CREATE INDEX account_discoveries_expiry ON account_discoveries (expires_at);

-- +goose Down
-- Disposable predecessor fixtures only.
DROP TABLE account_discoveries;
DROP INDEX account_identity_handle;
ALTER TABLE account_identities DROP COLUMN handle_reserved;
