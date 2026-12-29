-- +goose Up
-- New comments refused by server rule still need thread placeholders.
-- Preserve the exclusion through late parent arrival and count reconciliation.
ALTER TABLE comments ADD COLUMN count_exclusion TEXT CHECK (count_exclusion = 'server_ban');

-- One row per active local decision. The moderation log retains reversals.
CREATE TABLE instance_server_bans (
    authority_did TEXT NOT NULL CHECK (authority_did <> ''),
    kind TEXT NOT NULL CHECK (kind IN ('pds', 'activitypub')),
    hostname TEXT NOT NULL CHECK (hostname <> '' AND hostname = lower(hostname)),
    reason TEXT NOT NULL DEFAULT 'social.coves.moderation.defs#reasonModeratorDiscretion' CHECK (reason <> ''),
    PRIMARY KEY (authority_did, kind, hostname)
);

-- The post and its acceptance have independent revision gates. Remember
-- the exact version refused through either route, scoped to its community.
CREATE TABLE server_refused_post_versions (
    authority_did TEXT NOT NULL,
    community_did TEXT NOT NULL,
    post_uri TEXT NOT NULL,
    post_cid TEXT NOT NULL,
    PRIMARY KEY (authority_did, community_did, post_uri, post_cid)
);

-- Derived by the account owner and community writers using the public suffix list.
ALTER TABLE account_identities ADD COLUMN handle_domain TEXT;
ALTER TABLE communities ADD COLUMN handle_domain TEXT;

-- The instance's configured bridge endpoints and their registrable domains.
-- These are replaced together at startup, independently per authority.
CREATE TABLE server_ban_bridges (
    authority_did TEXT NOT NULL,
    endpoint TEXT NOT NULL,
    registrable_domain TEXT NOT NULL,
    PRIMARY KEY (authority_did, endpoint)
);

-- Match the current verified handle and PDS, not just a historical origin
-- asserted in a profile. Bridge trust includes scheme and non-default port.
-- +goose StatementBegin
CREATE FUNCTION server_ban_trusted_bridge(authority TEXT, actor_handle TEXT, actor_domain TEXT, pds TEXT)
RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM server_ban_bridges b
        WHERE b.authority_did = authority
          AND b.endpoint = regexp_replace(regexp_replace(
            rtrim(substring(lower(pds) from '^https?://[^/?#]+'), ':'),
            '^(https://[^:]+):443$', '\1'), '^(http://[^:]+):80$', '\1')
          AND CASE
              -- Local single-label hosts have no registrable domain.
              WHEN strpos(b.registrable_domain, '.') = 0 THEN
                  lower(actor_handle) LIKE '_%.' || b.registrable_domain
                  AND actor_handle NOT LIKE '.%' AND actor_handle NOT LIKE '%..%'
              WHEN actor_domain IS NOT NULL THEN actor_domain = b.registrable_domain
              -- For legacy rows, only the apex and its immediate children
              -- need no deeper public suffix lookup. Startup fills the rest.
              ELSE lower(actor_handle) = b.registrable_domain
                  OR lower(substring(actor_handle from '^[^.]+[.](.+)$')) = b.registrable_domain
          END
    )
$$;
-- +goose StatementEnd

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

-- +goose Down
ALTER TABLE comments DROP COLUMN count_exclusion;
DROP FUNCTION server_ban_reason(TEXT, TEXT);
DROP FUNCTION server_ban_trusted_bridge(TEXT, TEXT, TEXT, TEXT);
ALTER TABLE account_identities DROP COLUMN handle_domain;
ALTER TABLE communities DROP COLUMN handle_domain;
DROP TABLE server_refused_post_versions;
DROP TABLE server_ban_bridges;
DROP TABLE instance_server_bans;
