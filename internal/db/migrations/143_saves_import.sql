-- +goose Up
-- Fresh snapshots have no archive sequence to join against for key evidence.
ALTER TABLE saves_record_keys ADD COLUMN import_rejection TEXT CHECK (
    import_rejection IS NULL OR (retired AND import_rejection IN
        ('invalid_key','invalid_record','invalid_subject','invalid_time','future_time')));
-- The periodic dispatch deadline is not the expiry of a verified snapshot.
ALTER TABLE saves_stream_recovery ADD COLUMN fresh_until TIMESTAMPTZ;

-- +goose Down
ALTER TABLE saves_stream_recovery DROP COLUMN fresh_until;
ALTER TABLE saves_record_keys DROP COLUMN import_rejection;
