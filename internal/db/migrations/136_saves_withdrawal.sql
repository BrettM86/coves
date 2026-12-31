-- +goose Up
-- Account deletion removes fences. A new fence after reinstatement must not
-- inherit outstanding cleanup work even if its generation starts at one.
ALTER TABLE saves_enrollment_fences ADD COLUMN incarnation UUID NOT NULL DEFAULT gen_random_uuid();
-- Order handler starts and verification across workers without comparing clocks.
CREATE SEQUENCE saves_verification_order;
ALTER TABLE saves_authorizations
    ADD COLUMN verification BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN checked_at TIMESTAMPTZ,
    ADD COLUMN failed_checks INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN lost_at TIMESTAMPTZ;

CREATE TABLE saves_erasures (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_did TEXT NOT NULL,
    origin TEXT NOT NULL,
    incarnation UUID NOT NULL,
    generation BIGINT NOT NULL,
    requested_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    attempts INTEGER NOT NULL DEFAULT 0,
    retry_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (incarnation, generation)
);

-- +goose Down
DROP TABLE saves_erasures;
DROP SEQUENCE saves_verification_order;
ALTER TABLE saves_authorizations DROP COLUMN verification;
ALTER TABLE saves_authorizations DROP COLUMN checked_at, DROP COLUMN failed_checks, DROP COLUMN lost_at;
ALTER TABLE saves_enrollment_fences DROP COLUMN incarnation;
