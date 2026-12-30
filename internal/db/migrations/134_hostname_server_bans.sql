-- +goose Up
-- Keep the PDS reason when both rules exist, matching the previous lookup order.
-- The original decisions and reasons remain in the private action history.
DELETE FROM instance_server_bans origin_rule USING instance_server_bans pds_rule
WHERE origin_rule.authority_did = pds_rule.authority_did
  AND origin_rule.hostname = pds_rule.hostname
  AND origin_rule.kind = 'activitypub' AND pds_rule.kind = 'pds';
ALTER TABLE instance_server_bans DROP COLUMN kind;
ALTER TABLE instance_server_bans ADD PRIMARY KEY (authority_did, hostname);

ALTER TABLE moderation_actions DROP CONSTRAINT moderation_action_subject_shape;
ALTER TABLE moderation_actions ADD CONSTRAINT moderation_action_subject_shape CHECK (
    CASE WHEN action IN ('ban-server', 'unban-server') THEN
        subject_kind IS NOT DISTINCT FROM 'server' AND scope_kind = 'instance'
        AND origin = 'local' AND subject_uri ~ '^(server|pds|activitypub):[a-z0-9.-]+$'
        AND (action = 'ban-server') = (reason IS NOT NULL)
    ELSE
        subject_kind IS DISTINCT FROM 'server'
        AND (subject_collection IS NULL) = (subject_uri ~ '^at://did:[a-z]+:[a-zA-Z0-9._:%-]*[a-zA-Z0-9._-]$')
    END
);

-- A pending profile can retain an old origin. Keep existing matches in force,
-- but do not recommend that host or authorize a nonmatch until confirmation.
-- +goose StatementBegin
CREATE FUNCTION server_ban_origin_pending(actor TEXT)
RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM profile_applications a
        LEFT JOIN profile_progress p USING(did)
        WHERE a.did = actor AND (a.source = 'revisionless'
            OR (a.source = 'ordered' AND p.completed_rev = '' AND p.origin_rev IS NULL))
    )
$$;
-- +goose StatementEnd

-- A reason means banned, an empty string means clear, and NULL defers
-- participation without hiding unconfirmed accounts.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION server_ban_reason(authority TEXT, actor TEXT)
RETURNS TEXT LANGUAGE plpgsql STABLE AS $$
DECLARE
    pds TEXT;
    actor_handle TEXT;
    actor_domain TEXT;
    verified_pair BOOLEAN;
    actor_origin TEXT;
    host TEXT;
    matched_reason TEXT;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM instance_server_bans WHERE authority_did = authority) THEN
        RETURN '';
    END IF;
    IF EXISTS (SELECT 1 FROM deleted_accounts WHERE did = actor)
        OR EXISTS (SELECT 1 FROM communities c WHERE c.did = actor
                   AND server_ban_trusted_bridge(authority, c.handle, c.handle_domain, c.pds_url)) THEN
        RETURN '';
    END IF;

    SELECT lower(i.pds_url), i.paired, i.handle, i.handle_domain, lower(u.origin)
    INTO pds, verified_pair, actor_handle, actor_domain, actor_origin
    FROM account_identities i LEFT JOIN users u USING(did) WHERE i.did = actor;
    host := substring(pds from '^https?://([^:/?#@]+)(?::[0-9]*)?(?:[/?#]|$)');
    IF host IS NULL THEN
        RETURN NULL;
    END IF;
    SELECT reason INTO matched_reason FROM instance_server_bans
    WHERE authority_did = authority AND hostname = regexp_replace(host, '[.]$', '');
    IF FOUND THEN
        RETURN matched_reason;
    END IF;
    IF NOT verified_pair THEN
        IF EXISTS (SELECT 1 FROM server_ban_bridges WHERE authority_did = authority
            AND endpoint = regexp_replace(regexp_replace(
                rtrim(substring(pds from '^https?://[^/?#]+'), ':'),
                '^(https://[^:]+):443$', '\1'), '^(http://[^:]+):80$', '\1')) THEN
            RETURN NULL;
        END IF;
        RETURN '';
    END IF;
    IF server_ban_trusted_bridge(authority, actor_handle, actor_domain, pds) THEN
        IF coalesce(actor_origin, '') = '' THEN
            RETURN NULL;
        END IF;
        SELECT reason INTO matched_reason FROM instance_server_bans
        WHERE authority_did = authority AND hostname = regexp_replace(actor_origin, '[.]$', '');
        IF FOUND THEN
            RETURN matched_reason;
        END IF;
        IF server_ban_origin_pending(actor) THEN
            RETURN NULL;
        END IF;
    END IF;
    RETURN '';
END
$$;
-- +goose StatementEnd

-- +goose Down
-- Disposable databases only. Active bans fail the NOT NULL check and new
-- server history fails the old subject constraint rather than losing scope.
ALTER TABLE instance_server_bans DROP CONSTRAINT instance_server_bans_pkey,
    ADD COLUMN kind TEXT NOT NULL CHECK (kind IN ('pds', 'activitypub'));
ALTER TABLE instance_server_bans ADD PRIMARY KEY (authority_did, kind, hostname);
ALTER TABLE moderation_actions DROP CONSTRAINT moderation_action_subject_shape;
ALTER TABLE moderation_actions ADD CONSTRAINT moderation_action_subject_shape CHECK (
    CASE WHEN action IN ('ban-server', 'unban-server') THEN
        subject_kind IS NOT DISTINCT FROM 'server' AND scope_kind = 'instance'
        AND origin = 'local' AND subject_uri ~ '^(pds|activitypub):[a-z0-9.-]+$'
        AND (action = 'ban-server') = (reason IS NOT NULL)
    ELSE
        subject_kind IS DISTINCT FROM 'server'
        AND (subject_collection IS NULL) = (subject_uri ~ '^at://did:[a-z]+:[a-zA-Z0-9._:%-]*[a-zA-Z0-9._-]$')
    END
);

-- Restore migration 131's server_ban_reason verbatim.
DROP FUNCTION server_ban_reason(TEXT, TEXT);
DROP FUNCTION server_ban_origin_pending(TEXT);
-- A reason means banned, an empty string means clear, and NULL means
-- participation must wait for evidence. Readers hide only confirmed matches.
-- +goose StatementBegin
CREATE FUNCTION server_ban_reason(authority TEXT, actor TEXT)
RETURNS TEXT LANGUAGE plpgsql STABLE AS $$
DECLARE
    pds TEXT;
    actor_handle TEXT;
    actor_domain TEXT;
    verified_pair BOOLEAN;
    actor_origin TEXT;
    host TEXT;
    matched_reason TEXT;
    origin_rules BOOLEAN;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM instance_server_bans WHERE authority_did = authority) THEN
        RETURN '';
    END IF;
    origin_rules := EXISTS (SELECT 1 FROM instance_server_bans
        WHERE authority_did = authority AND kind = 'activitypub')
        AND EXISTS (SELECT 1 FROM server_ban_bridges WHERE authority_did = authority);
    IF NOT origin_rules AND NOT EXISTS (SELECT 1 FROM instance_server_bans
        WHERE authority_did = authority AND kind = 'pds') THEN
        RETURN '';
    END IF;
    IF EXISTS (SELECT 1 FROM deleted_accounts WHERE did = actor)
        OR EXISTS (SELECT 1 FROM communities c WHERE c.did = actor
                   AND server_ban_trusted_bridge(authority, c.handle, c.handle_domain, c.pds_url)) THEN
        RETURN '';
    END IF;

    SELECT lower(i.pds_url), i.paired, i.handle, i.handle_domain, lower(u.origin)
    INTO pds, verified_pair, actor_handle, actor_domain, actor_origin
    FROM account_identities i LEFT JOIN users u USING(did) WHERE i.did = actor;
    host := substring(pds from '^https?://([^:/?#@]+)(?::[0-9]*)?(?:[/?#]|$)');
    IF host IS NULL THEN
        RETURN NULL;
    END IF;
    SELECT reason INTO matched_reason FROM instance_server_bans
    WHERE authority_did = authority AND kind = 'pds' AND hostname = regexp_replace(host, '[.]$', '');
    IF FOUND THEN
        RETURN matched_reason;
    END IF;
    IF NOT origin_rules THEN
        RETURN '';
    END IF;
    IF NOT verified_pair THEN
        -- A configured PDS may host a bridge, but no unpaired handle
        -- can authenticate an origin. Native endpoints need no handle.
        IF EXISTS (SELECT 1 FROM server_ban_bridges WHERE authority_did = authority
            AND endpoint = regexp_replace(regexp_replace(
                rtrim(substring(pds from '^https?://[^/?#]+'), ':'),
                '^(https://[^:]+):443$', '\1'), '^(http://[^:]+):80$', '\1')) THEN
            RETURN NULL;
        END IF;
        RETURN '';
    END IF;
    IF server_ban_trusted_bridge(authority, actor_handle, actor_domain, pds) THEN
        IF coalesce(actor_origin, '') = '' THEN
            RETURN NULL;
        END IF;
        SELECT reason INTO matched_reason FROM instance_server_bans
        WHERE authority_did = authority AND kind = 'activitypub'
          AND hostname = regexp_replace(actor_origin, '[.]$', '');
        IF FOUND THEN
            RETURN matched_reason;
        END IF;
        -- Retain established matches, but never authorize from a stale
        -- nonmatch while an API save is awaiting origin admission.
        IF EXISTS (
            SELECT 1 FROM profile_applications a
            LEFT JOIN profile_progress p USING(did)
            WHERE a.did = actor AND (a.source = 'revisionless'
                OR (a.source = 'ordered' AND p.completed_rev = '' AND p.origin_rev IS NULL))
        ) THEN
            RETURN NULL;
        END IF;
    END IF;
    RETURN '';
END
$$;
-- +goose StatementEnd
