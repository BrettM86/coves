-- +goose Up
-- Independent of the fence: deletion and reinstatement can replace it while
-- the daemon still has this owner's previous registration.
CREATE TABLE saves_broker_recovery (
    owner_did TEXT NOT NULL,
    origin TEXT NOT NULL,
    retry_after TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (owner_did, origin)
);

-- Run before the catalogue cascade on deletion, or generation advance on
-- any disconnect. Old-generation erasure never touches this deadline.
-- +goose StatementBegin
CREATE FUNCTION saves_broker_withdraw() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT FROM saves_catalogue WHERE owner_did=OLD.owner_did
               AND origin=OLD.origin AND incarnation=OLD.incarnation AND generation=OLD.generation) THEN
        INSERT INTO saves_broker_recovery(owner_did, origin, retry_after)
        VALUES (OLD.owner_did, OLD.origin, clock_timestamp() + interval '5 minutes')
        ON CONFLICT (owner_did, origin) DO UPDATE SET retry_after=EXCLUDED.retry_after;
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd

CREATE TRIGGER saves_broker_withdraw BEFORE DELETE OR UPDATE OF generation ON saves_enrollment_fences
    FOR EACH ROW EXECUTE FUNCTION saves_broker_withdraw();

-- +goose Down
DROP TRIGGER saves_broker_withdraw ON saves_enrollment_fences;
DROP FUNCTION saves_broker_withdraw();
DROP TABLE saves_broker_recovery;
