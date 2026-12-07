-- +goose Up
-- Index of social.coves.community.contentLabel records: a community's mark
-- (such as nsfw) on a post or comment, read from the community's repo. A delete
-- commit carries no record, so the row keyed by (repo DID, rkey) is how a
-- withdrawal finds its subject. The per-record rev gate is
-- jetstream_record_revs, as for community comment removals, so a delete
-- leaves no row here and a create older than it writes nothing.
--
-- Only value 'nsfw' becomes a decision; any other value is stored with state
-- 'held' and never applied. A mark is held while its subject is not indexed
-- in the community whose repo holds the record (for a comment: while its
-- parent chain does not reach a post indexed there), applied while it is, and
-- returned to held (moved_action_id set) when a comment is re-created under
-- another community's post. The decision itself lives in moderation_decisions;
-- this table is index state.
CREATE TABLE community_content_label_records (
    repository_did TEXT NOT NULL,
    record_key TEXT NOT NULL,
    record_cid TEXT NOT NULL,
    subject_uri TEXT NOT NULL,
    subject_cid TEXT NOT NULL,
    subject_collection TEXT NOT NULL,
    value TEXT NOT NULL,
    record_created_at TIMESTAMPTZ NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('held', 'applied')),
    apply_action_id TEXT REFERENCES moderation_actions(id),
    moved_action_id TEXT REFERENCES moderation_actions(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (repository_did, record_key),
    CONSTRAINT community_content_label_applied_action CHECK ((state = 'applied') = (apply_action_id IS NOT NULL)),
    CONSTRAINT community_content_label_moved_action CHECK (moved_action_id IS NULL OR state = 'held'),
    CONSTRAINT community_content_label_applied_value CHECK (state = 'held' OR value = 'nsfw')
);

-- Reconciliation scans the marks of a subject and of comments beneath it.
CREATE INDEX community_content_label_records_subject ON community_content_label_records (subject_uri);

-- A contentLabel record written or deleted outside this instance (no matching
-- intent) is logged as a community-scope label or retract-label with no
-- actor, inherited, besides the 089/090 actorless community actions.
ALTER TABLE moderation_actions DROP CONSTRAINT moderation_action_actor_present;
ALTER TABLE moderation_actions ADD CONSTRAINT moderation_action_actor_present CHECK (
    actor_did <> ''
    OR reason IS NOT DISTINCT FROM 'social.coves.moderation.defs#reasonSubjectMoved'
    OR action IN ('grant-role', 'remove-role', 'transfer-ownership')
    OR (scope_kind = 'community' AND origin = 'inherited'
        AND action IN ('remove', 'restore', 'apply-removal', 'retract-removal', 'label', 'retract-label')
        AND subject_collection IS NOT NULL)
    OR (scope_kind = 'community' AND origin = 'inherited'
        AND action IN ('remove', 'restore') AND subject_kind = 'account')
);

-- +goose Down
-- Refuse while any record or actorless community label action exists.
-- Dropping the records would leave applied community marks without the
-- mapping a delete finds them by, and the 090 constraint cannot hold an
-- actorless label action. Lock first so no consumer writes between the check
-- and the drop. moderation_actions is locked ACCESS EXCLUSIVE up front: a
-- weaker lock upgraded at the ALTER below deadlocks against a consumer that
-- read the table and then writes it.
LOCK TABLE community_content_label_records IN ACCESS EXCLUSIVE MODE;
LOCK TABLE moderation_actions IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM community_content_label_records) THEN
        RAISE EXCEPTION 'community_content_label_records holds content label records; rolling back 118 would leave those marks impossible to retract';
    END IF;
    IF EXISTS (SELECT 1 FROM moderation_actions
               WHERE actor_did = '' AND scope_kind = 'community' AND action IN ('label', 'retract-label')
                 AND reason IS DISTINCT FROM 'social.coves.moderation.defs#reasonSubjectMoved') THEN
        RAISE EXCEPTION 'moderation_actions holds actorless community label actions the 090 schema cannot hold';
    END IF;
END
$$;
-- +goose StatementEnd
ALTER TABLE moderation_actions DROP CONSTRAINT moderation_action_actor_present;
ALTER TABLE moderation_actions ADD CONSTRAINT moderation_action_actor_present CHECK (
    actor_did <> ''
    OR reason IS NOT DISTINCT FROM 'social.coves.moderation.defs#reasonSubjectMoved'
    OR action IN ('grant-role', 'remove-role', 'transfer-ownership')
    OR (scope_kind = 'community' AND origin = 'inherited'
        AND action IN ('remove', 'restore', 'apply-removal', 'retract-removal')
        AND subject_collection IS NOT NULL)
    OR (scope_kind = 'community' AND origin = 'inherited'
        AND action IN ('remove', 'restore') AND subject_kind = 'account')
);
DROP TABLE IF EXISTS community_content_label_records;
