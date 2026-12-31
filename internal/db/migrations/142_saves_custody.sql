-- +goose Up
-- After activation the redemption deadline is spent. Reuse expires_at for
-- the authorized lifetime, which survives removal of the login. A retired
-- grant or missing session has no provable remaining coverage.
UPDATE saves_authorizations a SET expires_at = COALESCE((
    SELECT o.expires_at FROM oauth_sessions o
    WHERE a.phase='active' AND o.did=a.owner_did AND o.session_id=a.session_id
), statement_timestamp()) WHERE phase='active' OR (phase='retired' AND lost_at IS NOT NULL);

-- +goose Down
-- No schema change. Older code ignores expires_at after redemption. The
-- original spent deadlines cannot be reconstructed; leave custody intact.
