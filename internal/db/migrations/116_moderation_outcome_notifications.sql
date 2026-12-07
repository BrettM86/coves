-- +goose Up
-- Moderation outcome notifications for community bans and content removal
-- (docs/NOTIFICATIONS.md, "Moderation outcomes"). Six reasons now share the
-- moderation outcome shape: no record, no actor, event_id required. Two
-- subject shapes:
--   ban rows (communityBanned, communityUnbanned): subject at://<community
--   DID>, no subject_cid, no root_post_uri;
--   content rows (contentLabeled, appealResolved, contentRemoved,
--   contentRestored): subject_cid required; the new content reasons also need
--   root_post_uri for a comment subject (107 never required it of
--   contentLabeled or appealResolved, and existing rows are not rewritten).
-- moderation_detail is the moderator DID, ban reason and ban expiry a ban row
-- serves; NULL for contentLabeled and appealResolved.
ALTER TABLE notifications ADD COLUMN moderation_detail JSONB NULL;
ALTER TABLE notifications DROP CONSTRAINT notifications_reason_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_reason_check CHECK (reason IN (
    'postReply', 'commentReply', 'mention', 'upvote', 'communityInvitation', 'communityReport',
    'contentLabeled', 'appealResolved', 'communityBanned', 'communityUnbanned',
    'contentRemoved', 'contentRestored'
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
 OR (reason IN ('contentLabeled', 'appealResolved', 'contentRemoved', 'contentRestored')
        AND record_uri IS NULL AND record_cid IS NULL AND actor_did IS NULL AND subject_uri IS NOT NULL)
 OR (reason IN ('communityBanned', 'communityUnbanned') AND record_uri IS NULL AND record_cid IS NULL
        AND actor_did IS NULL AND subject_uri IS NOT NULL AND subject_uri ~ '^at://did:[^/]+$'
        AND root_post_uri IS NULL)
);
ALTER TABLE notifications DROP CONSTRAINT notifications_root_post_present;
ALTER TABLE notifications ADD CONSTRAINT notifications_root_post_present CHECK (
    root_post_uri IS NOT NULL
    OR reason IN ('communityInvitation', 'communityReport', 'contentLabeled', 'appealResolved',
                  'communityBanned', 'communityUnbanned')
    OR (reason IN ('contentRemoved', 'contentRestored')
        AND subject_uri NOT LIKE 'at://%/social.coves.community.comment/%')
);
ALTER TABLE notifications DROP CONSTRAINT notifications_event_id_present;
ALTER TABLE notifications ADD CONSTRAINT notifications_event_id_present CHECK (
    (event_id IS NOT NULL) = (reason IN ('contentLabeled', 'appealResolved', 'communityBanned',
                                         'communityUnbanned', 'contentRemoved', 'contentRestored'))
);
ALTER TABLE notifications DROP CONSTRAINT notifications_subject_cid_present;
ALTER TABLE notifications ADD CONSTRAINT notifications_subject_cid_present CHECK (
    (subject_cid IS NOT NULL) = (reason IN ('contentLabeled', 'appealResolved', 'contentRemoved', 'contentRestored'))
);
-- Account erasure strips the erased moderator's DID from other recipients'
-- moderation_detail.
CREATE INDEX idx_notifications_moderation_detail_moderator
    ON notifications ((moderation_detail->>'moderatorDid'))
    WHERE moderation_detail->>'moderatorDid' IS NOT NULL;

-- +goose Down
-- The 107 schema has neither the ban nor the removal reasons.
DELETE FROM notifications
WHERE reason IN ('communityBanned', 'communityUnbanned', 'contentRemoved', 'contentRestored');
DROP INDEX IF EXISTS idx_notifications_moderation_detail_moderator;
ALTER TABLE notifications DROP CONSTRAINT notifications_subject_cid_present;
ALTER TABLE notifications ADD CONSTRAINT notifications_subject_cid_present CHECK (
    (subject_cid IS NOT NULL) = (reason IN ('contentLabeled', 'appealResolved'))
);
ALTER TABLE notifications DROP CONSTRAINT notifications_event_id_present;
ALTER TABLE notifications ADD CONSTRAINT notifications_event_id_present CHECK (
    (event_id IS NOT NULL) = (reason IN ('contentLabeled', 'appealResolved'))
);
ALTER TABLE notifications DROP CONSTRAINT notifications_root_post_present;
ALTER TABLE notifications ADD CONSTRAINT notifications_root_post_present CHECK (
    root_post_uri IS NOT NULL
    OR reason IN ('communityInvitation', 'communityReport', 'contentLabeled', 'appealResolved')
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
 OR (reason IN ('contentLabeled', 'appealResolved') AND record_uri IS NULL AND record_cid IS NULL
        AND actor_did IS NULL AND subject_uri IS NOT NULL)
);
ALTER TABLE notifications DROP CONSTRAINT notifications_reason_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_reason_check CHECK (reason IN (
    'postReply', 'commentReply', 'mention', 'upvote', 'communityInvitation', 'communityReport',
    'contentLabeled', 'appealResolved'
));
ALTER TABLE notifications DROP COLUMN moderation_detail;
