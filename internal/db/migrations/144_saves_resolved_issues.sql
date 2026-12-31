-- +goose Up
-- Historical rejection totals cannot tell whether the current inventory is complete.
ALTER TABLE saves_stream_recovery ADD COLUMN verified_issues TEXT CHECK (verified_issues IN ('clear','malformed','conflict'));
-- An older replay prefix has no evidence of which malformed keys are still present.
UPDATE saves_stream_recovery SET shadow=NULL, staged=0, sealed_inventory=NULL,
    pending=true, retry_at=now(), hidden=true WHERE shadow IS NOT NULL;
-- Match a still-present rejection across fresh scans, even after clock drift resolves.
ALTER TABLE saves_record_keys ADD COLUMN import_rejected_cid TEXT CHECK (
    import_rejected_cid IS NULL OR import_rejection IS NOT NULL);

-- +goose Down
ALTER TABLE saves_record_keys DROP COLUMN import_rejected_cid;
ALTER TABLE saves_stream_recovery DROP COLUMN verified_issues;
