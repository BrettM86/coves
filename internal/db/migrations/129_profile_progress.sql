-- +goose Up
-- Stop old writers before cutover. Scan the existing gate once under a
-- read lock, without changing its rows or schema. A pre-cutover bound is
-- not proof of completion: replay must confirm the current record first.
-- No user FK: ordering survives erasure, but no content or CID is retained.
-- Storage grows with distinct DIDs, not deliveries. An outstanding delete
-- leaves ONLY the canonical URI gate. A subsequent live observation permits
-- fresh initialization after return but cannot date or replace that bound.
-- Deletes skipped before cutover cannot be reconstructed.
CREATE TABLE profile_progress (
    did text PRIMARY KEY,
    completed_rev text COLLATE "C",
    live_after_delete boolean NOT NULL DEFAULT false
);

INSERT INTO profile_progress(did)
SELECT split_part(record_uri, '/', 3)
FROM jetstream_record_revs
WHERE record_uri ~ '^at://did:[^/]+/social[.]coves[.]actor[.]profile/self$';

-- Guarded replacements have no comparable repo revision. Fence overlapping
-- confirmations even if both leave the same application source and gate.
ALTER TABLE profile_applications ADD COLUMN generation bigint NOT NULL DEFAULT 1;

-- +goose Down
-- Disposable predecessor fixtures only. Roll forward after cutover.
ALTER TABLE profile_applications DROP COLUMN generation;
DROP TABLE profile_progress;
