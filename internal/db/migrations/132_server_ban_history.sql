-- +goose Up
-- Admin-only actions use a local typed URI (pds:host or activitypub:host).
-- They have no AT subject and never participate in record moderation decisions.
ALTER TABLE moderation_actions
    DROP CONSTRAINT moderation_actions_action_check,
    DROP CONSTRAINT moderation_action_subject_kind,
    DROP CONSTRAINT moderation_action_subject_shape;
ALTER TABLE moderation_actions
    ADD CONSTRAINT moderation_actions_action_check CHECK (action IN (
        'remove', 'restore', 'apply-removal', 'retract-removal', 'label', 'retract-label',
        'grant-role', 'remove-role', 'transfer-ownership', 'ban-server', 'unban-server'
    )),
    ADD CONSTRAINT moderation_action_subject_kind CHECK (subject_kind IN ('account', 'community', 'server')),
    ADD CONSTRAINT moderation_action_subject_shape CHECK (
        CASE WHEN action IN ('ban-server', 'unban-server') THEN
            subject_kind IS NOT DISTINCT FROM 'server' AND scope_kind = 'instance'
            AND origin = 'local' AND subject_uri ~ '^(pds|activitypub):[a-z0-9.-]+$'
            AND (action = 'ban-server') = (reason IS NOT NULL)
        ELSE
            subject_kind IS DISTINCT FROM 'server'
            AND (subject_collection IS NULL) = (subject_uri ~ '^at://did:[a-z]+:[a-zA-Z0-9._:%-]*[a-zA-Z0-9._-]$')
        END
    );

-- +goose Down
-- Rollback fails if durable server history exists.
ALTER TABLE moderation_actions
    DROP CONSTRAINT moderation_actions_action_check,
    DROP CONSTRAINT moderation_action_subject_kind,
    DROP CONSTRAINT moderation_action_subject_shape;
ALTER TABLE moderation_actions
    ADD CONSTRAINT moderation_actions_action_check CHECK (action IN (
        'remove', 'restore', 'apply-removal', 'retract-removal', 'label', 'retract-label',
        'grant-role', 'remove-role', 'transfer-ownership'
    )),
    ADD CONSTRAINT moderation_action_subject_kind CHECK (subject_kind IN ('account', 'community')),
    ADD CONSTRAINT moderation_action_subject_shape CHECK (
        (subject_collection IS NULL) = (subject_uri ~ '^at://did:[a-z]+:[a-zA-Z0-9._:%-]*[a-zA-Z0-9._-]$')
    );
