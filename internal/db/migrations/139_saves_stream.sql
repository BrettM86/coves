-- +goose Up
CREATE TABLE saves_stream_checkpoints (
    origin TEXT PRIMARY KEY,
    archive_id TEXT NOT NULL,
    cursor BIGINT NOT NULL CHECK (cursor >= 0)
);

-- Denial metadata is private and linkable. NULL archive means unknown history
-- (including before first admission); NULL withdrawal time means legacy seed.
-- Neither may be retired by age. Preserve the earliest denial per archive.
CREATE TABLE saves_stream_fences (
    fingerprint BYTEA NOT NULL, archive_id TEXT, withdrawn_at TIMESTAMPTZ,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    UNIQUE NULLS NOT DISTINCT (fingerprint,archive_id)
);
LOCK TABLE saves_broker_recovery IN SHARE ROW EXCLUSIVE MODE;
-- +goose StatementBegin
CREATE FUNCTION saves_stream_withdraw() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO saves_stream_fences(fingerprint,archive_id,withdrawn_at)
    VALUES (sha256(convert_to(NEW.origin || ' ' || NEW.owner_did,'UTF8')),
            (SELECT archive_id FROM saves_stream_checkpoints WHERE origin=NEW.origin),clock_timestamp())
    ON CONFLICT DO NOTHING;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER saves_stream_withdraw AFTER INSERT OR UPDATE ON saves_broker_recovery
    FOR EACH ROW EXECUTE FUNCTION saves_stream_withdraw();

INSERT INTO saves_stream_fences(fingerprint)
SELECT sha256(convert_to(origin || ' ' || owner_did,'UTF8')) FROM saves_broker_recovery
UNION
SELECT sha256(convert_to(origin || ' ' || owner_did,'UTF8')) FROM saves_enrollment_fences WHERE generation>1;

CREATE TABLE saves_stream_issues (
    owner_did TEXT NOT NULL, origin TEXT NOT NULL, incarnation UUID NOT NULL, generation BIGINT NOT NULL,
    code TEXT NOT NULL CHECK (code IN ('invalid_key','invalid_record','invalid_subject','invalid_time','future_time','conflict')),
    total BIGINT NOT NULL CHECK (total>0),
    PRIMARY KEY (owner_did,origin,incarnation,generation,code),
    FOREIGN KEY (owner_did,origin,incarnation,generation) REFERENCES saves_catalogue ON DELETE CASCADE
);

-- Sync resets live rows but not the immutable identity ledger. Catalogue
-- erasure (including account deletion) removes both, generation by generation.
CREATE TABLE saves_record_keys (
    owner_did TEXT NOT NULL, origin TEXT NOT NULL, incarnation UUID NOT NULL, generation BIGINT NOT NULL,
    space_uri TEXT NOT NULL, writer_did TEXT NOT NULL, collection TEXT NOT NULL, rkey TEXT NOT NULL,
    cid TEXT, retired BOOLEAN NOT NULL CHECK (retired = (cid IS NULL)),
    PRIMARY KEY (owner_did,origin,incarnation,generation,space_uri,writer_did,collection,rkey),
    FOREIGN KEY (owner_did,origin,incarnation,generation) REFERENCES saves_catalogue ON DELETE CASCADE
);
CREATE TABLE saves_records (
    owner_did TEXT NOT NULL, origin TEXT NOT NULL, incarnation UUID NOT NULL, generation BIGINT NOT NULL,
    space_uri TEXT NOT NULL, writer_did TEXT NOT NULL, collection TEXT NOT NULL, rkey TEXT NOT NULL,
    cid TEXT NOT NULL, subject_uri TEXT NOT NULL, saved_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (owner_did,origin,incarnation,generation,space_uri,writer_did,collection,rkey),
    FOREIGN KEY (owner_did,origin,incarnation,generation,space_uri,writer_did,collection,rkey)
        REFERENCES saves_record_keys ON DELETE CASCADE
);
-- Digest narrows candidates only. Group, compare and break ties on full URI.
CREATE INDEX saves_records_group ON saves_records(owner_did,origin,incarnation,generation,md5(subject_uri),saved_at);
CREATE INDEX saves_records_page ON saves_records(owner_did,origin,incarnation,generation,saved_at DESC);

-- +goose Down
DROP TABLE saves_records, saves_record_keys, saves_stream_issues;
DROP TRIGGER saves_stream_withdraw ON saves_broker_recovery;
DROP FUNCTION saves_stream_withdraw();
DROP TABLE saves_stream_fences, saves_stream_checkpoints;
