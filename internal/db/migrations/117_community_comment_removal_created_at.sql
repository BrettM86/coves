-- +goose Up
-- The facts a community comment removal's contentRemoved notification is
-- judged by when the removal is applied, which for a removal held for its
-- comment or thread root is later than the record was indexed
-- (docs/NOTIFICATIONS.md, "Moderation outcomes"):
--   record_created_at: the record's createdAt, its freshness. NULL for rows
--   indexed before this migration and for a createdAt that does not parse:
--   such a removal is never fresh, so applying it notifies nobody.
--   outbox_echo: the record is the community copy of an instance removal
--   this instance's outbox wrote, whose own notification is the instance's.
ALTER TABLE community_comment_removals ADD COLUMN record_created_at TIMESTAMPTZ NULL;
ALTER TABLE community_comment_removals ADD COLUMN outbox_echo BOOLEAN NOT NULL DEFAULT FALSE;

-- A row indexed before this migration is the outbox's echo when the outbox
-- row of its subject owns its record CID, the first test RecordRemoval makes
-- at index time. Its pending-write fingerprint test needs the createdAt such
-- a row does not have.
UPDATE community_comment_removals AS removal SET outbox_echo = TRUE
FROM moderation_community_record_writes AS write
WHERE write.community_did = removal.repository_did
  AND write.subject_uri = removal.subject_uri
  AND write.owned_removal_cid = removal.record_cid;

-- +goose Down
ALTER TABLE community_comment_removals DROP COLUMN outbox_echo;
ALTER TABLE community_comment_removals DROP COLUMN record_created_at;
