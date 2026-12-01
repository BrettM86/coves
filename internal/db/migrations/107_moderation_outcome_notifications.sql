-- +goose Up
-- Moderation outcome notifications (docs/NOTIFICATIONS.md, "Moderation
-- outcomes"): contentLabeled tells an author the instance automatically
-- labelled their post or comment; appealResolved tells an appellant their
-- label appeal was granted or denied. Both name the subject, with the thread
-- post as root_post_uri for a comment, and have no record or actor.
-- subject_cid is the subject CID the label or appeal was at, served in place
-- of the subject's current CID; other reasons leave it NULL. event_id
-- identifies the moderation event (the label's moderation_actions.id, or the
-- appeal's admin_reports.id in decimal) and deduplicates replays.
ALTER TABLE notifications ADD COLUMN event_id TEXT NULL;
ALTER TABLE notifications ADD COLUMN appeal_outcome TEXT NULL;
ALTER TABLE notifications ADD COLUMN subject_cid TEXT NULL;
ALTER TABLE notifications DROP CONSTRAINT notifications_reason_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_reason_check CHECK (reason IN (
    'postReply', 'commentReply', 'mention', 'upvote', 'communityInvitation', 'communityReport',
    'contentLabeled', 'appealResolved'
));
ALTER TABLE notifications DROP CONSTRAINT notifications_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_check CHECK (
    (reason = 'upvote' AND record_uri IS NULL AND record_cid IS NULL AND actor_did IS NULL
        AND subject_uri IS NOT NULL)
 OR (reason IN ('postReply','commentReply') AND record_uri IS NOT NULL AND record_cid IS NOT NULL
        AND actor_did IS NOT NULL AND subject_uri IS NOT NULL)
 OR (reason = 'mention' AND record_uri IS NOT NULL AND record_cid IS NOT NULL
        AND actor_did IS NOT NULL AND subject_uri IS NULL)
 OR (reason = 'communityInvitation' AND record_uri IS NULL AND record_cid IS NULL
        AND actor_did IS NOT NULL AND subject_uri IS NOT NULL AND root_post_uri IS NULL)
 OR (reason = 'communityReport' AND record_uri IS NULL AND record_cid IS NULL
        AND actor_did IS NULL AND subject_uri IS NOT NULL AND root_post_uri IS NULL)
 OR (reason IN ('contentLabeled', 'appealResolved') AND record_uri IS NULL AND record_cid IS NULL
        AND actor_did IS NULL AND subject_uri IS NOT NULL)
);
ALTER TABLE notifications DROP CONSTRAINT notifications_root_post_present;
ALTER TABLE notifications ADD CONSTRAINT notifications_root_post_present CHECK (
    root_post_uri IS NOT NULL
    OR reason IN ('communityInvitation', 'communityReport', 'contentLabeled', 'appealResolved')
);
ALTER TABLE notifications ADD CONSTRAINT notifications_event_id_present CHECK (
    (event_id IS NOT NULL) = (reason IN ('contentLabeled', 'appealResolved'))
);
ALTER TABLE notifications ADD CONSTRAINT notifications_appeal_outcome_present CHECK (
    CASE WHEN reason = 'appealResolved' THEN appeal_outcome IS NOT NULL AND appeal_outcome IN ('granted', 'denied')
         ELSE appeal_outcome IS NULL END
);
ALTER TABLE notifications ADD CONSTRAINT notifications_subject_cid_present CHECK (
    (subject_cid IS NOT NULL) = (reason IN ('contentLabeled', 'appealResolved'))
);
CREATE UNIQUE INDEX uq_notifications_moderation_event
    ON notifications (reason, event_id) WHERE event_id IS NOT NULL;

-- +goose Down
-- The 093 schema has no moderation outcome reasons.
DELETE FROM notifications WHERE reason IN ('contentLabeled', 'appealResolved');
DROP INDEX IF EXISTS uq_notifications_moderation_event;
ALTER TABLE notifications DROP CONSTRAINT notifications_subject_cid_present;
ALTER TABLE notifications DROP CONSTRAINT notifications_appeal_outcome_present;
ALTER TABLE notifications DROP CONSTRAINT notifications_event_id_present;
ALTER TABLE notifications DROP CONSTRAINT notifications_root_post_present;
ALTER TABLE notifications ADD CONSTRAINT notifications_root_post_present CHECK (
    root_post_uri IS NOT NULL OR reason IN ('communityInvitation', 'communityReport')
);
ALTER TABLE notifications DROP CONSTRAINT notifications_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_check CHECK (
    (reason = 'upvote' AND record_uri IS NULL AND record_cid IS NULL AND actor_did IS NULL
        AND subject_uri IS NOT NULL)
 OR (reason IN ('postReply','commentReply') AND record_uri IS NOT NULL AND record_cid IS NOT NULL
        AND actor_did IS NOT NULL AND subject_uri IS NOT NULL)
 OR (reason = 'mention' AND record_uri IS NOT NULL AND record_cid IS NOT NULL
        AND actor_did IS NOT NULL AND subject_uri IS NULL)
 OR (reason = 'communityInvitation' AND record_uri IS NULL AND record_cid IS NULL
        AND actor_did IS NOT NULL AND subject_uri IS NOT NULL AND root_post_uri IS NULL)
 OR (reason = 'communityReport' AND record_uri IS NULL AND record_cid IS NULL
        AND actor_did IS NULL AND subject_uri IS NOT NULL AND root_post_uri IS NULL)
);
ALTER TABLE notifications DROP CONSTRAINT notifications_reason_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_reason_check CHECK (reason IN (
    'postReply', 'commentReply', 'mention', 'upvote', 'communityInvitation', 'communityReport'
));
ALTER TABLE notifications DROP COLUMN subject_cid;
ALTER TABLE notifications DROP COLUMN appeal_outcome;
ALTER TABLE notifications DROP COLUMN event_id;
