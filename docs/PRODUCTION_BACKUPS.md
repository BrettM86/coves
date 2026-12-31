# Production backups

Tidepool's own database backup runs on the same host on the same pattern; it is documented in tidepool's `DEPLOY.md` ("Backup and restore").

## Schedule

| Unit | Time (UTC) | Installed script | Output |
|---|---|---|---|
| `tidepool-pg-backup.timer` | 02:17 | `/usr/local/sbin/tidepool-pg-backup` | `/opt/tidepool/backups/tidepool-*.dump` |
| `coves-pg-backup.timer` | 02:47 | `/usr/local/sbin/coves-pg-backup` from `scripts/pg-backup.sh` | `/opt/coves/backups/coves-<stamp>.dump` |
| `coves-pds-backup.timer` | 03:07 | `/usr/local/sbin/coves-pds-backup` from `scripts/pds-backup.sh` | `/opt/coves/backups/pds-<stamp>.tar.gz` |

The AppView Postgres backup is `pg_dump -Fc --exclude-table-data="public.saves_*"`. Before publication the script requires both a full read (`pg_restore -f /dev/null`) and a successful `pg_restore --list` showing public table data but no `TABLE DATA public saves_*`. Neither check alone is enough. Copy only completed, verified `.dump` files, never the entire directory.

The PDS backup copies every SQLite database through the online backup API, checks each copy with `PRAGMA integrity_check`, and adds the per-actor signing `key` files. The PDS is the source of truth for every hosted community and native account; nothing else can rebuild it. The run fails if any account in `account.sqlite` lacks its store or signing key in the snapshot. Blobs are in object storage (`PDS_BLOBSTORE_S3_BUCKET`), not in this archive.

The `moderation_*` tables in the AppView database are admin decisions, not index state. They have no foreign key to posts or comments and cannot be rebuilt from the firehose. Any truncate, reindex or partial-restore procedure must keep them.

## Retention and failures

Retention is 14 days (`RETENTION_DAYS`). Files are root-only (`umask 077`) and the directory is mode 700.

The AppView script removes its staging file on failure, including TERM and INT. A hard kill, power loss or failed unlink can leave bytes behind. After an interruption and before enabling Saves, inspect `coves-*.dump.partial.*` and legacy `coves-*.dump*.partial` (including `coves-last-failed.dump.partial`) with jobs stopped. Quarantine and securely retire leftover and pre-exclusion copies, including downstream versions. Never restore them. Later successful runs warn about remaining partials; the completed-dump retention job does not remove them.

The PDS script still keeps `pds-last-failed.tar.gz.partial`, overwritten on failed retries, and leaves nothing if it fails before writing the archive. A `.pds-stage.*` directory left by a killed PDS run holds plaintext database copies and signing keys. Later successful runs warn about either after a day.

A failed run retries every 5 minutes, up to 4 starts in 2 hours, then stays failed until the next night. A run missed while the host was down fires at boot (`Persistent=true`).

Output goes to the journal (`journalctl -u coves-pg-backup.service`). A failed run shows in `systemctl --failed`. Nothing alerts on failure.

## Not backed up

- Private AppView Saves data. Retain `public.saves_*` schemas only: no consent, pending flows, grants, fences, catalogue, queues, index, issues, checkpoints or admissions. Keep new private tables under this prefix. Exclude Jetstream Spaces storage, broker secrets and the dedicated credential key from ordinary copies. This does not alter the hosted PDS backup or delete originals.
- Secrets in `.env` files: `/opt/coves/.env` (`ENCRYPTION_KEY`, OAuth keys, the PDS PLC rotation key and admin password, S3 keys), `/opt/tidepool/.env` (`BRIDGE_KEK`), and the aggregators' `.env` files. A dump restored without `ENCRYPTION_KEY` has community and aggregator credentials as unreadable ciphertext. Keep these in a password manager, not on this host.
- Off-host copies. The dumps sit on the same disk array as the data. They cover a dropped database or a bad migration, not loss of the host.
- The S3 blob bucket. It has one copy, in object storage.

## Install or update

The scripts are installed outside `/opt/coves`, because deploys `git pull` that checkout and a changed or untracked file there blocks the pull. After changing either script, re-run the `install` lines.

```bash
sudo apt-get install -y sqlite3
sudo install -d -m 700 /opt/coves/backups   # the scripts do not create it
cd /opt/coves
sudo install -m 755 scripts/pg-backup.sh  /usr/local/sbin/coves-pg-backup
sudo install -m 755 scripts/pds-backup.sh /usr/local/sbin/coves-pds-backup
sudo cp scripts/systemd/coves-{pg,pds}-backup.{service,timer} /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now coves-pg-backup.timer coves-pds-backup.timer
sudo systemctl start coves-pg-backup.service coves-pds-backup.service   # first backups now
systemctl list-timers 'coves-*' 'tidepool-*'
```

## Restore AppView Postgres

**Before restoring, including every retry:** turn off `SAVES_AUTHORIZATION_ENABLED` in the effective runtime configuration (recreate containers if needed; `start` alone retains old settings). Stop and fence all prior workers, block old callbacks and traffic, isolate prior archives and outstanding delegations, and retire old broker and private grant keys. Do not replay requests or queues. Verify isolation independently; a still-valid token, elapsed time, a missing catalogue entry or a database flag cannot establish it. Reject old snapshots with private rows even if they contain a verified admission. Do not restore physical database copies or attach an old daemon volume.

Set `SAVES_CONSENT_VERSION` to a never-used value for **each restore attempt**, including retries of the same dump. Keep the version on ordinary restarts. Verify every AppView uses the new version and Settings returns it when enrollment reopens. Base-only sessions may survive restore but cannot authorize Saves. Migration 141 stores combined requests and rotating credentials only in `saves_login_requests` and `saves_login_sessions`; restored ordinary references lack the sealed secrets. Verify old callbacks and mobile codes cannot enroll. Require fresh approval at ordinary sign-in. Keep Saves explicitly disabled (`SAVES_AUTHORIZATION_ENABLED=false`) if any check fails; removing the variable restores the enabled default.

Restore into a freshly created database, never over the live one. `pg_restore --clean` drops only objects in the archive, so tables or columns from a later migration survive and goose then fails on them. `--exit-on-error --single-transaction` aborts the whole restore on any error.

Set `DUMP` on the block's second line, then run it. It stops at the first failed step. The dump must pass a full read before the AppView is stopped or the database dropped, and the AppView starts only after the restore succeeds: it applies migrations on startup, so it must not boot against an empty database. The script goes through `-c`, not stdin, because `pg_restore` reads the dump from stdin. It is one single-quoted string, so it must not contain a single quote.

```bash
sudo bash -euo pipefail -c '
DUMP=/opt/coves/backups/coves-<stamp>.dump
POSTGRES=coves-prod-postgres
cd /opt/coves

DB_USER="$(docker exec "$POSTGRES" printenv POSTGRES_USER)"
DB_NAME="$(docker exec "$POSTGRES" printenv POSTGRES_DB)"

test -s "$DUMP"
docker exec -i "$POSTGRES" pg_restore -f /dev/null < "$DUMP"
toc=$(docker exec -i "$POSTGRES" pg_restore --list < "$DUMP")
[[ "$toc" == *" TABLE DATA public "* && "$toc" != *" TABLE DATA public saves_"* ]]

docker compose -f docker-compose.prod.yml stop appview
docker exec "$POSTGRES" dropdb -U "$DB_USER" "$DB_NAME"
docker exec "$POSTGRES" createdb -U "$DB_USER" "$DB_NAME"
docker exec -i "$POSTGRES" pg_restore --exit-on-error --single-transaction \
  --no-owner -U "$DB_USER" -d "$DB_NAME" < "$DUMP"
if [[ "$toc" == *" FUNCTION public saves_replace_verified_archive("* ]]; then
  docker exec "$POSTGRES" psql -X -v ON_ERROR_STOP=1 -U "$DB_USER" -d "$DB_NAME" \
    -c "REVOKE EXECUTE ON FUNCTION public.saves_replace_verified_archive(text,text,text) FROM PUBLIC"
fi
docker compose -f docker-compose.prod.yml start appview
'
```

Keep the database roles present when restoring permissions. The explicit revoke also covers older dumps that omitted privileges. Only public Jetstream resumes from the dump. Anything indexed after the dump is lost unless Jetstream can still replay it.

Verify ordinary decisions survived and every `public.saves_*` table is empty. Keep Saves off on any uncertainty. For isolated validation, follow [archive admission and recovery](SAVES_AUTHORIZATION.md): verify a new empty archive with a never-used identity, backfill and private socket ownership, provision the local checkpoint at cursor zero and verify only its exact admission before restarting with fresh keys. Missing, unreadable or unverified admission leaves enrollment and private processing off while withdrawal and cleanup remain available. Admission does not enroll anyone. Require fresh consent and a new import; discard old callbacks, events and pending actions even if the PDS would accept the old grant. On an **ordinary restart** retain the database, repeat provenance checks and let the AppView revalidate retained grants before private use. Do not reset checkpoints or rebuild consent from tokens.

Before enabling Saves, reinstall the script and run `bash tests/pg_backup_integration_test.sh` locally with a cached `postgres:15` image. It restores one synthetic pre-withdrawal dump twice in isolation. This does not verify real delegation isolation or retention. Rehearse those separately and measure live erasure, credential removal, archive compaction and residual expiry across failed copies, snapshots, replicas and any offsite versions. Block launch if unknown or beyond the proposed 24-hour live / 30-day residual limits. Local dump rotation is not proof of erasure.

To check a dump without touching production, restore it into a throwaway container:

```bash
DUMP=/opt/coves/backups/coves-<stamp>.dump    # root-only: read it with sudo
sudo docker run -d --name coves-restore-drill --network none \
  -e POSTGRES_PASSWORD=drill postgres:15
# TCP, not the socket: during first-boot init the socket answers for a
# temporary server that is about to restart.
until sudo docker exec coves-restore-drill pg_isready -h 127.0.0.1 -U postgres; do sleep 1; done
sudo cat "$DUMP" | sudo docker exec -i coves-restore-drill pg_restore --exit-on-error --no-owner --no-acl -U postgres -d postgres
sudo docker exec coves-restore-drill psql -U postgres -At \
  -c 'SELECT count(*) FROM posts' -c 'SELECT count(*) FROM communities'
# -v: the image's anonymous data volume holds a full copy of production data.
sudo docker rm -f -v coves-restore-drill
```

## Restore the PDS

This procedure has never been rehearsed.

First record the live sequencer's high-water mark, unless the live database is the thing that is broken:

```bash
sudo sqlite3 -readonly /var/lib/docker/volumes/coves-prod-pds-data/_data/sequencer.sqlite \
  'SELECT max(seq) FROM repo_seq'
```

Set `ARCHIVE` on the block's second line, then run it. It stops at the first failed step. The PDS must be stopped and the archive must extract with an `account.sqlite` before the live data is touched, and the live data is moved aside, not deleted. As above, the script goes through `-c` so no command inside it can swallow the rest.

```bash
sudo bash -euo pipefail -c '
ARCHIVE=/opt/coves/backups/pds-<stamp>.tar.gz
VOLUME=/var/lib/docker/volumes/coves-prod-pds-data
STAMP="$(date -u +%Y%m%dT%H%M%SZ)"

cd /opt/coves
docker compose -f docker-compose.prod.yml stop pds
test "$(docker inspect -f "{{.State.Running}}" coves-prod-pds)" = false

NEW="$(mktemp -d "${VOLUME}/_data.restore-${STAMP}.XXXXXX")"
tar -C "$NEW" -xzf "$ARCHIVE"
test -f "${NEW}/account.sqlite"
# mktemp creates the directory mode 700; match the live directory.
chown --reference="${VOLUME}/_data" "$NEW"
chmod --reference="${VOLUME}/_data" "$NEW"

mv "${VOLUME}/_data" "${VOLUME}/_data.before-restore-${STAMP}"
mv "$NEW" "${VOLUME}/_data"
docker compose -f docker-compose.prod.yml start pds
'
```

Anything the PDS accepted after the archive was taken is lost. The restored PDS also rewinds in two ways that relays and Jetstream notice. Its sequencer restarts below the cursor they already hold, so new events can be skipped until `seq` passes the high-water mark recorded above. Every repo's `rev` goes back, so relays may treat those repos as out of sync. After the PDS is up, ask each relay that crawls it to recrawl (`com.atproto.sync.requestCrawl` with this PDS's hostname).
