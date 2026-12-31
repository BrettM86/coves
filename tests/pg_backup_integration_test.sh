#!/usr/bin/env bash
# Local T1 guard for the installed script's dump format. The CI Go runner
# has neither Docker nor pg_dump. Run from the repository root with bash.
set -euo pipefail

container=$(docker run --pull=never -d --network none -e POSTGRES_USER=postgres \
    -e POSTGRES_DB=fixture -e POSTGRES_HOST_AUTH_METHOD=trust postgres:15)
trap 'docker rm -fv "$container" >/dev/null; rm -rf "${dir:-}"' EXIT
dir=$(mktemp -d)
docker exec "$container" timeout 30 sh -c 'until pg_isready -q -h 127.0.0.1 -U postgres -d fixture; do sleep 0.2; done'

sql() { docker exec -i "$container" psql -XqAt -U postgres -v ON_ERROR_STOP=1 -d "$1" -1 -f -; }
# Parent keys retained in the ordinary backup, referenced by migration 141.
sql fixture <<'SQL'
CREATE TABLE oauth_requests (state text PRIMARY KEY);
CREATE TABLE oauth_sessions (did text, session_id text, PRIMARY KEY(did, session_id));
INSERT INTO oauth_requests VALUES ('login');
INSERT INTO oauth_sessions VALUES ('owner','web');
SQL
for migration in internal/db/migrations/{135,136,137,138,139,140,141}_saves_*.sql; do
    sed '/^-- +goose Down/,$d' "$migration" | sql fixture
done
sql fixture <<'SQL'
CREATE TABLE moderation_decisions (decision text);
INSERT INTO moderation_decisions VALUES ('keep-this-decision');
INSERT INTO saves_login_requests VALUES ('login','pending-login');
INSERT INTO saves_login_sessions VALUES ('owner','web','combined-family','offer');
INSERT INTO saves_auth_requests(state,sealed_request) VALUES ('callback','pending');
INSERT INTO saves_grant_sessions(did,session_id,sealed_session) VALUES ('owner','grant','still-valid');
INSERT INTO saves_enrollment_fences(owner_did,origin) VALUES ('owner','site');
INSERT INTO saves_authorizations(state,phase,owner_did,session_id,origin,purpose,consent_version,generation,
    session_epoch,action,grant_session_id,consented_at,expires_at)
    VALUES ('prior','active','owner','web','site','saves','v1',1,1,'saved','grant',now(),now()+interval '1 day');
INSERT INTO saves_catalogue SELECT owner_did,origin,incarnation,generation FROM saves_enrollment_fences;
INSERT INTO saves_record_keys SELECT *, 'space','owner','bookmark','key','cid',false FROM saves_catalogue;
INSERT INTO saves_records SELECT *, 'space','owner','bookmark','key','cid','private-subject',now() FROM saves_catalogue;
INSERT INTO saves_stream_checkpoints VALUES ('site','prior',7);
UPDATE saves_archive_admissions SET backfill_verified=true;
INSERT INTO saves_stream_recovery(owner_did,origin,incarnation,generation,archive_id,target)
    SELECT *, 'prior',7 FROM saves_catalogue;
SQL

BACKUP_DIR="$dir" CONTAINER="$container" bash scripts/pg-backup.sh
sql fixture <<'SQL'
UPDATE saves_enrollment_fences SET generation=generation+1;
UPDATE saves_authorizations SET phase='retired';
SQL
for target in restore_one restore_two; do
    docker exec "$container" createdb -U postgres "$target"
    docker exec -i "$container" pg_restore --exit-on-error --single-transaction -U postgres -d "$target" < "$dir"/*.dump
    result=$(sql "$target" <<'SQL'
SELECT decision FROM moderation_decisions, oauth_requests, oauth_sessions
WHERE state='login' AND did='owner' AND session_id='web';
SELECT count(*) FROM (SELECT FROM saves_authorizations UNION ALL SELECT FROM saves_grant_sessions
    UNION ALL SELECT FROM saves_login_requests UNION ALL SELECT FROM saves_login_sessions
    UNION ALL SELECT FROM saves_auth_requests UNION ALL SELECT FROM saves_enrollment_fences
    UNION ALL SELECT FROM saves_catalogue UNION ALL SELECT FROM saves_record_keys UNION ALL SELECT FROM saves_records
    UNION ALL SELECT FROM saves_stream_recovery UNION ALL SELECT FROM saves_stream_checkpoints
    UNION ALL SELECT FROM saves_archive_admissions) private_rows;
SQL
    )
    [[ "$result" == $'keep-this-decision\n0' ]] || { echo "$target: ordinary decision lost or private state restored" >&2; exit 1; }
    public_execute=$(sql "$target" <<'SQL'
SELECT EXISTS (
    SELECT FROM pg_proc, LATERAL aclexplode(coalesce(proacl, acldefault('f', proowner))) privilege
    WHERE oid='public.saves_replace_verified_archive(text,text,text)'::regprocedure
        AND privilege.grantee=0 AND privilege.privilege_type='EXECUTE'
);
SQL
    )
    [[ "$public_execute" == f ]] || { echo "$target: PUBLIC has EXECUTE on public.saves_replace_verified_archive(text,text,text)" >&2; exit 1; }
    echo "$target: ordinary decision retained, private schema empty"
done
