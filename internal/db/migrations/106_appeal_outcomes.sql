-- +goose Up
-- An instance admin decides an appeal: granting it retracts the appealed
-- label, denying it keeps the label. Appeals resolved before this migration
-- carry no outcome.
ALTER TABLE admin_reports ADD COLUMN appeal_outcome TEXT;
ALTER TABLE admin_reports ADD CONSTRAINT admin_report_appeal_outcome CHECK (
    appeal_outcome IS NULL
 OR (appeal_outcome IN ('granted', 'denied') AND reason = 'appeal' AND status = 'resolved')
);

-- The idempotency key a denial was made with, so a replay of the same denial
-- returns the stored result and a different one is a conflict.
ALTER TABLE admin_reports ADD COLUMN resolution_idempotency_key TEXT;

-- The retract-label action that granted the appeal. Moderation actions are
-- append-only and never deleted, so the reference cannot block a removal.
ALTER TABLE admin_reports ADD COLUMN granted_by_action_id TEXT REFERENCES moderation_actions(id);

-- +goose Down
ALTER TABLE admin_reports DROP COLUMN granted_by_action_id;
ALTER TABLE admin_reports DROP COLUMN resolution_idempotency_key;
ALTER TABLE admin_reports DROP CONSTRAINT admin_report_appeal_outcome;
ALTER TABLE admin_reports DROP COLUMN appeal_outcome;
