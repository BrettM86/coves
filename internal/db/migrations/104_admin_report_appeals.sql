-- +goose Up
-- An appeal is an author contesting an instance nsfw label on their post or
-- comment (com.atproto.moderation.createReport with reasonAppeal). It is an
-- admin report naming the appealed record version and label action.
ALTER TABLE admin_reports DROP CONSTRAINT valid_reason;
ALTER TABLE admin_reports ADD CONSTRAINT valid_reason CHECK (reason IN (
    'csam', 'doxing', 'harassment', 'spam', 'illegal', 'other', 'appeal'
));

ALTER TABLE admin_reports ADD COLUMN subject_cid TEXT;
-- Moderation actions are append-only and never deleted, so the reference
-- cannot block an action's removal; erasure deletes the reporter's rows.
ALTER TABLE admin_reports ADD COLUMN appealed_action_id TEXT REFERENCES moderation_actions(id);

ALTER TABLE admin_reports ADD CONSTRAINT admin_report_appeal_subject CHECK (
    (reason = 'appeal' AND subject_cid IS NOT NULL AND appealed_action_id IS NOT NULL)
 OR (reason <> 'appeal' AND subject_cid IS NULL AND appealed_action_id IS NULL)
);

-- One appeal per subject awaits an admin at a time.
CREATE UNIQUE INDEX admin_reports_open_appeal_per_subject ON admin_reports (target_uri)
    WHERE reason = 'appeal' AND status IN ('open', 'reviewing');

-- A record version is appealed at most once, whatever the outcome.
CREATE UNIQUE INDEX admin_reports_appeal_per_version ON admin_reports (target_uri, subject_cid)
    WHERE reason = 'appeal';

-- +goose Down
-- Appeals have no place in the 028 schema.
DELETE FROM admin_reports WHERE reason = 'appeal';
DROP INDEX IF EXISTS admin_reports_appeal_per_version;
DROP INDEX IF EXISTS admin_reports_open_appeal_per_subject;
ALTER TABLE admin_reports DROP CONSTRAINT admin_report_appeal_subject;
ALTER TABLE admin_reports DROP COLUMN appealed_action_id;
ALTER TABLE admin_reports DROP COLUMN subject_cid;
ALTER TABLE admin_reports DROP CONSTRAINT valid_reason;
ALTER TABLE admin_reports ADD CONSTRAINT valid_reason CHECK (reason IN (
    'csam', 'doxing', 'harassment', 'spam', 'illegal', 'other'
));
