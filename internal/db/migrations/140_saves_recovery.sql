-- +goose Up
-- NULL: first seen in this archive. Empty: already retired at admission.
ALTER TABLE saves_record_keys ADD COLUMN inherited_cid TEXT;
-- Legacy active identities and inherited keys precede all new events.
ALTER TABLE saves_record_keys ADD COLUMN accepted_seq BIGINT CHECK (accepted_seq >= 0);
UPDATE saves_record_keys SET accepted_seq=0 WHERE NOT retired;
-- A retirement in this archive only invalidates creates from that point on.
-- Legacy retirements predate all uncovered sequences.
ALTER TABLE saves_record_keys ADD COLUMN retired_seq BIGINT CHECK (retired_seq >= 0);
UPDATE saves_record_keys SET retired_seq=0 WHERE retired;
-- Rejection identity is the archive sequence, never record content. Counters
-- and their coverage are erased together on replacement or catalogue removal.
CREATE TABLE saves_stream_rejections (
    owner_did TEXT NOT NULL, origin TEXT NOT NULL, incarnation UUID NOT NULL, generation BIGINT NOT NULL,
    seq BIGINT NOT NULL CHECK (seq > 0), code TEXT NOT NULL,
    PRIMARY KEY (owner_did,origin,incarnation,generation,seq),
    FOREIGN KEY (owner_did,origin,incarnation,generation,code) REFERENCES saves_stream_issues ON DELETE CASCADE
);
CREATE TABLE saves_stream_recovery (
    owner_did TEXT NOT NULL, origin TEXT NOT NULL, incarnation UUID NOT NULL, generation BIGINT NOT NULL,
    archive_id TEXT NOT NULL, target BIGINT NOT NULL CHECK (target >= 0),
    inactive BOOLEAN NOT NULL DEFAULT false, hidden BOOLEAN NOT NULL DEFAULT true,
    gap BOOLEAN NOT NULL DEFAULT false, shadow BYTEA, staged BIGINT NOT NULL DEFAULT 0 CHECK(staged BETWEEN 0 AND target),
    sealed_inventory BYTEA,
    verified BIGINT NOT NULL DEFAULT 0, pending BOOLEAN NOT NULL DEFAULT true,
    attempts INTEGER NOT NULL DEFAULT 0, retry_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (owner_did,origin,incarnation,generation),
    FOREIGN KEY (owner_did,origin,incarnation,generation) REFERENCES saves_catalogue ON DELETE CASCADE
);

-- Archive IDs cannot be recycled, even at another origin. A legacy fence
-- without attributable provenance must survive replacement.
CREATE TABLE saves_archive_admissions (archive_id TEXT PRIMARY KEY CHECK (btrim(archive_id)<>''), origin TEXT NOT NULL,
    backfill_verified BOOLEAN NOT NULL DEFAULT false,
    legacy_through BIGINT NOT NULL DEFAULT 0 CHECK (legacy_through >= 0));
-- Migration 139 committed aggregate counts with the cursor, without individual sequences.
INSERT INTO saves_archive_admissions(archive_id,origin,legacy_through) SELECT archive_id,origin,cursor FROM saves_stream_checkpoints;
-- +goose StatementBegin
CREATE FUNCTION saves_admit_archive() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO saves_archive_admissions VALUES (NEW.archive_id,NEW.origin);
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER saves_admit_archive AFTER INSERT OR UPDATE OF origin,archive_id ON saves_stream_checkpoints
    FOR EACH ROW EXECUTE FUNCTION saves_admit_archive();
ALTER TABLE saves_stream_fences ADD COLUMN origin TEXT;
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION saves_stream_withdraw() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO saves_stream_fences(fingerprint,archive_id,withdrawn_at,origin)
    VALUES (sha256(convert_to(NEW.origin || ' ' || NEW.owner_did,'UTF8')),
            (SELECT archive_id FROM saves_stream_checkpoints WHERE origin=NEW.origin),clock_timestamp(),NEW.origin)
    ON CONFLICT DO NOTHING;
    RETURN NEW;
END $$;
-- +goose StatementEnd

-- Offline only. The operator must independently verify destruction and clean admission.
-- +goose StatementBegin
CREATE FUNCTION saves_replace_verified_archive(site TEXT, prior TEXT, replacement TEXT) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    UPDATE saves_stream_checkpoints SET archive_id=replacement,cursor=0 WHERE origin=site AND archive_id=prior;
    IF NOT FOUND THEN RAISE EXCEPTION 'archive not admitted'; END IF;
    DELETE FROM saves_stream_recovery WHERE origin=site;
    UPDATE saves_record_keys SET inherited_cid=coalesce(cid,''),accepted_seq=CASE WHEN NOT retired THEN 0 END,
        retired_seq=CASE WHEN retired THEN 0 END WHERE origin=site;
    DELETE FROM saves_records WHERE origin=site;
    DELETE FROM saves_stream_issues WHERE origin=site;
    DELETE FROM saves_stream_fences WHERE origin=site AND archive_id=prior AND withdrawn_at IS NOT NULL;
END $$;
-- +goose StatementEnd
REVOKE EXECUTE ON FUNCTION saves_replace_verified_archive(TEXT,TEXT,TEXT) FROM PUBLIC;

-- +goose Down
-- Only empty installations can safely discard recovery and provenance.
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT FROM saves_archive_admissions) OR EXISTS (SELECT FROM saves_stream_recovery)
       OR EXISTS (SELECT FROM saves_stream_fences WHERE origin IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot discard private archive provenance';
    END IF;
END $$;
-- +goose StatementEnd
DROP FUNCTION saves_replace_verified_archive(TEXT,TEXT,TEXT);
DROP TRIGGER saves_admit_archive ON saves_stream_checkpoints;
DROP FUNCTION saves_admit_archive();
DROP TABLE saves_archive_admissions, saves_stream_recovery, saves_stream_rejections;
ALTER TABLE saves_record_keys DROP COLUMN inherited_cid, DROP COLUMN accepted_seq, DROP COLUMN retired_seq;
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION saves_stream_withdraw() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO saves_stream_fences(fingerprint,archive_id,withdrawn_at)
    VALUES (sha256(convert_to(NEW.origin || ' ' || NEW.owner_did,'UTF8')),
            (SELECT archive_id FROM saves_stream_checkpoints WHERE origin=NEW.origin),clock_timestamp())
    ON CONFLICT DO NOTHING;
    RETURN NEW;
END $$;
-- +goose StatementEnd
ALTER TABLE saves_stream_fences DROP COLUMN origin;
