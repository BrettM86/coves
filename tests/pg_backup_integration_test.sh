#!/usr/bin/env bash
# Local T1 guard for the installed script's dump format. The CI Go runner
# has neither Docker nor pg_dump. Run from the repository root with bash.
set -euo pipefail

container=$(docker run --pull=never -d --network none -v "$PWD:/workspace:ro" -w /workspace -e POSTGRES_USER=postgres \
    -e POSTGRES_DB=fixture -e POSTGRES_HOST_AUTH_METHOD=trust postgres:15)
trap 'docker rm -fv "$container" >/dev/null; rm -rf "${dir:-}"' EXIT
dir=$(mktemp -d)
docker exec "$container" timeout 30 sh -c 'until pg_isready -q -h 127.0.0.1 -U postgres -d fixture; do sleep 0.2; done'

sql() { docker exec -i "$container" psql -XqAt -U postgres -v ON_ERROR_STOP=1 -d "$1" -1 -f -; }
# Parent keys retained in the ordinary backup, referenced by migration 141.
sql fixture <<'SQL'
CREATE TABLE oauth_requests (state text PRIMARY KEY);
CREATE TABLE oauth_sessions (did text, session_id text, expires_at timestamptz NOT NULL,
    PRIMARY KEY(did, session_id));
INSERT INTO oauth_requests VALUES ('login');
INSERT INTO oauth_sessions VALUES ('owner','web',now()+interval '1 day');
SQL
sed '/^-- +goose Down/,$d' internal/db/migrations/115_mobile_oauth_codes.sql | sql fixture
for migration in internal/db/migrations/{135,136,137,138,139,140,141,142,143,144}_saves_*.sql; do
    sed '/^-- +goose Down/,$d' "$migration" | sql fixture
done
# Exercise the operator's actual psql entry point, not a copy of its SQL.
admit() {
    docker exec "$container" psql -XqAt -U postgres -d "$1" -1 \
        -v ON_ERROR_STOP=1 -v archive_id="$2" -f scripts/admit-saves-archive.sql
}
# Compare all public table data without emitting any sealed fixture bytes.
data_fingerprint() {
    sql "$1" <<'SQL'
CREATE TEMP TABLE snapshot_data (name text, rows jsonb);
DO $$ DECLARE tab record; BEGIN
    FOR tab IN SELECT tablename FROM pg_tables WHERE schemaname='public' ORDER BY tablename LOOP
        EXECUTE format('INSERT INTO snapshot_data SELECT %L, coalesce(jsonb_agg(to_jsonb(t) ORDER BY to_jsonb(t)::text), ''[]''::jsonb) FROM public.%I t', tab.tablename, tab.tablename);
    END LOOP;
END $$;
SELECT md5(jsonb_agg(to_jsonb(snapshot_data) ORDER BY name)::text) FROM snapshot_data;
SQL
}
reject_admission() {
    local database=$1 archive=$2 before after
    before=$(data_fingerprint "$database")
    if admit "$database" "$archive" >"$dir/admission-output" 2>&1; then
        echo "$database: admission unexpectedly succeeded" >&2
        return 1
    fi
    after=$(data_fingerprint "$database")
    if [[ "$before" != "$after" ]]; then
        echo "$database: rejected admission changed database contents" >&2
        return 1
    fi
}
admit fixture prior
admission=$(sql fixture <<'SQL'
SELECT count(*)=1 AND bool_and(origin='https://coves.social' AND archive_id='prior' AND cursor=0)
    FROM saves_stream_checkpoints;
SELECT count(*)=1 AND bool_and(origin='https://coves.social' AND archive_id='prior'
    AND backfill_verified AND legacy_through=0) FROM saves_archive_admissions;
SQL
)
if [[ "$admission" != $'t\nt' ]]; then
    echo 'fresh admission must be verified at cursor zero for https://coves.social' >&2
    exit 1
fi
reject_admission fixture replacement
sql fixture <<'SQL'
CREATE TABLE moderation_decisions (decision text);
INSERT INTO moderation_decisions VALUES ('keep-this-decision');
-- Opaque sealed-byte fixtures: compare bytes in SQL, never print credentials.
INSERT INTO saves_login_requests VALUES ('login',decode('01020304','hex'));
INSERT INTO saves_login_sessions VALUES ('owner','web',decode('05060708','hex'),decode('090a0b0c','hex'));
-- A rotated combined login must retain the latest sealed family after restore.
UPDATE saves_login_sessions SET sealed_session=decode('15161718','hex');
INSERT INTO oauth_mobile_codes(code_hash,did,session_id,handle,code_challenge,expires_at)
    VALUES (repeat('a',64),'owner','web','fixture.invalid',repeat('b',43),now()+interval '5 minutes');
INSERT INTO saves_auth_requests(state,sealed_request) VALUES ('callback',decode('0d0e0f10','hex'));
INSERT INTO saves_grant_sessions(did,session_id,sealed_session)
    VALUES ('owner','login:web',convert_to('sealed:saves-login','UTF8'));
INSERT INTO saves_enrollment_fences(owner_did,origin) VALUES ('owner','https://coves.social');
INSERT INTO saves_authorizations(state,phase,owner_did,session_id,origin,purpose,consent_version,generation,
    session_epoch,action,grant_session_id,consented_at,expires_at)
    VALUES ('prior','active','owner','web','https://coves.social','saves','v1',1,1,'saved','login:web',now(),now()+interval '1 day');
INSERT INTO saves_catalogue SELECT owner_did,origin,incarnation,generation FROM saves_enrollment_fences;
INSERT INTO saves_record_keys SELECT *, 'space','owner','bookmark','key','cid',false FROM saves_catalogue;
INSERT INTO saves_records SELECT *, 'space','owner','bookmark','key','cid','private-subject',now() FROM saves_catalogue;
UPDATE saves_stream_checkpoints SET cursor=7 WHERE origin='https://coves.social';
INSERT INTO saves_stream_recovery(owner_did,origin,incarnation,generation,archive_id,target)
    SELECT *, 'prior',7 FROM saves_catalogue;
SQL

BACKUP_DIR="$dir" CONTAINER="$container" bash scripts/pg-backup.sh
snapshot=$(data_fingerprint fixture)
# Change the source after the snapshot. Restores must recover the snapshot,
# not its later retirement. A recovered active row is NOT proof of current
# provider permission; live authorization verification remains necessary.
sql fixture <<'SQL'
UPDATE saves_enrollment_fences SET generation=generation+1;
UPDATE saves_authorizations SET phase='retired';
SQL
failed=0
for target in restore_one restore_two; do
    docker exec "$container" createdb -U postgres "$target"
    docker exec -i "$container" pg_restore --exit-on-error --single-transaction -U postgres -d "$target" < "$dir"/*.dump
    if [[ "$(data_fingerprint "$target")" != "$snapshot" ]]; then
        echo "$target: full dump table data differs from snapshot" >&2
        failed=1
    fi
    result=$(sql "$target" <<'SQL'
SELECT EXISTS (SELECT FROM moderation_decisions, oauth_requests, oauth_sessions
    WHERE decision='keep-this-decision' AND state='login' AND did='owner' AND session_id='web');
SELECT EXISTS (SELECT FROM saves_records r
    JOIN saves_record_keys k USING (owner_did,origin,incarnation,generation,space_uri,writer_did,collection,rkey)
    JOIN saves_catalogue c USING (owner_did,origin,incarnation,generation)
    JOIN saves_enrollment_fences f USING (owner_did,origin,incarnation,generation)
    WHERE r.owner_did='owner' AND r.origin='https://coves.social' AND r.generation=1
        AND r.space_uri='space' AND r.writer_did='owner' AND r.collection='bookmark'
        AND r.rkey='key' AND r.cid='cid' AND k.cid=r.cid AND NOT k.retired
        AND r.subject_uri='private-subject');
SELECT EXISTS (SELECT FROM saves_authorizations a
    JOIN saves_grant_sessions g ON g.did=a.owner_did AND g.session_id=a.grant_session_id
    JOIN saves_enrollment_fences f ON f.owner_did=a.owner_did AND f.origin=a.origin AND f.generation=a.generation
    WHERE a.state='prior' AND a.phase='active' AND a.owner_did='owner' AND a.session_id='web'
        AND a.origin='https://coves.social' AND a.generation=1 AND a.session_epoch=1
        AND a.expires_at>now() AND a.lost_at IS NULL);
SELECT EXISTS (SELECT FROM saves_login_requests WHERE state='login' AND sealed_request=decode('01020304','hex'))
    AND EXISTS (SELECT FROM saves_login_sessions WHERE did='owner' AND session_id='web'
        AND sealed_session=decode('15161718','hex') AND sealed_offer=decode('090a0b0c','hex'))
    AND EXISTS (SELECT FROM saves_auth_requests WHERE state='callback' AND sealed_request=decode('0d0e0f10','hex'))
    AND EXISTS (SELECT FROM saves_grant_sessions WHERE did='owner' AND session_id='login:web'
        AND sealed_session=convert_to('sealed:saves-login','UTF8'))
    AND EXISTS (SELECT FROM oauth_mobile_codes WHERE code_hash=repeat('a',64)
        AND did='owner' AND session_id='web' AND code_challenge=repeat('b',43));
SELECT EXISTS (SELECT FROM saves_stream_checkpoints WHERE origin='https://coves.social' AND archive_id='prior' AND cursor=7);
SELECT EXISTS (SELECT FROM saves_archive_admissions
    WHERE origin='https://coves.social' AND archive_id='prior' AND backfill_verified AND legacy_through=0);
SELECT EXISTS (SELECT FROM saves_stream_recovery r
    JOIN saves_catalogue c USING (owner_did,origin,incarnation,generation)
    WHERE r.owner_did='owner' AND r.origin='https://coves.social' AND r.generation=1
        AND r.archive_id='prior' AND r.target=7 AND r.pending AND r.hidden);
SQL
    )
    if [[ "$result" != $'t\nt\nt\nt\nt\nt\nt' ]]; then
        echo "$target: snapshot recovery failed (ordinary data, bookmark, active snapshot grant, sealed credentials, checkpoint, admission, recovery)" >&2
        failed=1
    fi
    public_execute=$(sql "$target" <<'SQL'
SELECT EXISTS (
    SELECT FROM pg_proc, LATERAL aclexplode(coalesce(proacl, acldefault('f', proowner))) privilege
    WHERE oid='public.saves_replace_verified_archive(text,text,text)'::regprocedure
        AND privilege.grantee=0 AND privilege.privilege_type='EXECUTE'
);
SQL
    )
    if [[ "$public_execute" != f ]]; then
        echo "$target: PUBLIC has EXECUTE on public.saves_replace_verified_archive(text,text,text)" >&2
        failed=1
    fi
    if [[ "$result" == $'t\nt\nt\nt\nt\nt\nt' && "$public_execute" == f ]]; then
        echo "$target: full snapshot recovered; PUBLIC execution denied; current permission not established"
    fi
    reject_admission "$target" prior
    reject_admission "$target" replacement
    # Reconciliation can restore newer ordering evidence without advancing
    # the snapshot's sequence. Preparation must fence both consumers.
    sql "$target" <<'SQL'
UPDATE saves_authorizations SET verification=(SELECT last_value+1000 FROM saves_verification_order)
    WHERE state='prior';
UPDATE saves_stream_recovery SET verified=(SELECT last_value+2000 FROM saves_verification_order);
-- An interrupted combined login still needs its retired row so the normal
-- abandoned-enrollment sweep can find its initial fence after preparation.
INSERT INTO saves_enrollment_fences(owner_did,origin) VALUES ('abandoned','https://coves.social');
INSERT INTO saves_grant_sessions(did,session_id,sealed_session)
    VALUES ('abandoned','login:unfinished',decode('19202122','hex'));
INSERT INTO saves_authorizations(state,phase,owner_did,session_id,origin,purpose,consent_version,generation,
    session_epoch,action,grant_session_id,consented_at,expires_at)
    VALUES ('abandoned','candidate','abandoned','unfinished','https://coves.social','saves','v1',1,1,
        'saved','login:unfinished',now(),now()+interval '1 day');
SQL
    docker exec "$container" psql -XqAt -U postgres -d "$target" -1 \
        -v ON_ERROR_STOP=1 -f scripts/prepare-saves-restore.sql
    prepared=$(sql "$target" <<'SQL'
SELECT NOT EXISTS (SELECT FROM oauth_requests)
    AND NOT EXISTS (SELECT FROM saves_login_requests)
    AND NOT EXISTS (SELECT FROM oauth_mobile_codes)
    AND NOT EXISTS (SELECT FROM saves_auth_requests)
    AND NOT EXISTS (SELECT FROM saves_login_sessions WHERE sealed_offer IS NOT NULL);
SELECT EXISTS (SELECT FROM oauth_sessions o
    JOIN saves_login_sessions l USING(did,session_id)
    JOIN saves_authorizations a ON a.owner_did=o.did AND a.session_id=o.session_id
    JOIN saves_grant_sessions g ON g.did=a.owner_did AND g.session_id=a.grant_session_id
    WHERE o.did='owner' AND o.session_id='web' AND o.expires_at>now()
        AND l.sealed_session=decode('15161718','hex') AND l.sealed_offer IS NULL
        AND a.state='prior' AND a.phase='active' AND a.grant_session_id='login:web'
        AND a.origin='https://coves.social' AND a.generation=1 AND a.session_epoch=1
        AND a.expires_at>now() AND a.lost_at IS NULL
        AND g.sealed_session=convert_to('sealed:saves-login','UTF8'));
SELECT EXISTS (SELECT FROM saves_stream_checkpoints
    WHERE origin='https://coves.social' AND archive_id='prior' AND cursor=7);
SELECT count(*)=1 AND bool_and(origin='https://coves.social' AND archive_id='prior'
    AND NOT backfill_verified AND legacy_through=0) FROM saves_archive_admissions;
SELECT EXISTS (SELECT FROM saves_records r
    JOIN saves_record_keys k USING(owner_did,origin,incarnation,generation,space_uri,writer_did,collection,rkey)
    JOIN saves_catalogue c USING(owner_did,origin,incarnation,generation)
    JOIN saves_enrollment_fences f USING(owner_did,origin,incarnation,generation)
    WHERE r.owner_did='owner' AND r.origin='https://coves.social' AND r.generation=1
        AND r.space_uri='space' AND r.writer_did='owner' AND r.collection='bookmark'
        AND r.rkey='key' AND r.cid='cid' AND k.cid=r.cid AND NOT k.retired
        AND r.subject_uri='private-subject');
SELECT EXISTS (SELECT FROM moderation_decisions WHERE decision='keep-this-decision');
SELECT nextval('saves_verification_order') > greatest(
    (SELECT max(verification) FROM saves_authorizations),
    (SELECT max(verified) FROM saves_stream_recovery));
SELECT EXISTS (SELECT FROM saves_authorizations a
    JOIN saves_enrollment_fences f USING(owner_did,origin,generation)
    WHERE a.state='abandoned' AND a.phase='retired' AND a.expires_at<=now()
        AND a.lost_at IS NULL AND a.grant_session_id='login:'||a.session_id
        AND f.generation=1)
    AND NOT EXISTS (SELECT FROM saves_grant_sessions
        WHERE did='abandoned' AND session_id='login:unfinished');
SQL
    )
    if [[ "$prepared" != $'t\nt\nt\nt\nt\nt\nt\nt' ]]; then
        echo "$target: restore preparation failed (pending authority, latest combined login and grant, checkpoint, unverified archive, bookmark, ordinary data, verification ordering, abandoned combined cleanup): $prepared" >&2
        failed=1
    fi
    # Preparation is not permission to admit again, even with the same ID.
    reject_admission "$target" prior
    reject_admission "$target" replacement
    if [[ "$prepared" == $'t\nt\nt\nt\nt\nt\nt\nt' ]]; then
        echo "$target: restore prepared; pending authority cleared; latest active family retained; archive unverified; re-admission denied"
    fi
done
exit "$failed"
