# Production backups

Tidepool's own database backup runs on the same host on the same pattern; it is documented in tidepool's `DEPLOY.md` ("Backup and restore").

## Schedule

| Unit | Time (UTC) | Installed script | Output |
|---|---|---|---|
| `tidepool-pg-backup.timer` | 02:17 | `/usr/local/sbin/tidepool-pg-backup` | `/opt/tidepool/backups/tidepool-*.dump` |
| `coves-pg-backup.timer` | 02:47 | `/usr/local/sbin/coves-pg-backup` from `scripts/pg-backup.sh` | `/opt/coves/backups/coves-<stamp>.dump` |
| `coves-pds-backup.timer` | 03:07 | `/usr/local/sbin/coves-pds-backup` from `scripts/pds-backup.sh` | `/opt/coves/backups/pds-<stamp>.tar.gz` |

The full AppView Postgres backup (`pg_dump -Fc`) includes private bookmarks, authorization state, sealed credentials and checkpoints. Protect every copy as private data. Before publication the script requires a full read (`pg_restore -f /dev/null`) and a successful `pg_restore --list` showing ordinary table data and data for each Saves table present. Copy only verified `.dump` files, never the entire directory.

The PDS backup copies every SQLite database through the online backup API, checks each copy with `PRAGMA integrity_check`, and adds the per-actor signing `key` files. The PDS is the source of truth for every hosted community and native account; nothing else can rebuild it. The run fails if any account in `account.sqlite` lacks its store or signing key in the snapshot. Blobs are in object storage (`PDS_BLOBSTORE_S3_BUCKET`), not in this archive.

The `moderation_*` tables in the AppView database are admin decisions, not index state. They have no foreign key to posts or comments and cannot be rebuilt from the firehose. Any truncate, reindex or partial-restore procedure must keep them.

## Retention and failures

Retention is 14 days (`RETENTION_DAYS`). Files are root-only (`umask 077`) and the directory is mode 700.

The AppView script removes its staging file on failure, including TERM and INT. A hard kill, power loss or failed unlink can leave private bytes behind. With jobs stopped, quarantine and retire `coves-*.dump.partial.*` and legacy `coves-*.dump*.partial`, including downstream copies. Never restore partials. Successful runs warn about them; dump rotation does not remove them.

The PDS script still keeps `pds-last-failed.tar.gz.partial`, overwritten on failed retries, and leaves nothing if it fails before writing the archive. A `.pds-stage.*` directory left by a killed PDS run holds plaintext database copies and signing keys. Later successful runs warn about either after a day.

A failed run retries every 5 minutes, up to 4 starts in 2 hours, then stays failed until the next night. A run missed while the host was down fires at boot (`Persistent=true`).

Output goes to the journal (`journalctl -u coves-pg-backup.service`). A failed run shows in `systemctl --failed`. Nothing alerts on failure.

## Not backed up

- The Jetstream Spaces archive and broker token. Keep the dedicated `SAVES_CREDENTIAL_KEY` separately in secure key custody: recovering sealed OAuth sessions requires the matching key. This does not change the hosted PDS backup.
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

**Before every restore:** block traffic and callbacks, stop and fence all workers, isolate the archive and outstanding delegations, and set `SAVES_AUTHORIZATION_ENABLED=false`. Preserve the credential key and disclosure version. Recovery alone does not revoke valid grants. A snapshot can predate a logout, deletion or withdrawal, even if a PDS token still works. Preserve any newer authoritative state before replacing the database. Do not replay queued actions, login callbacks or mobile codes.

Restore into a freshly created database, never over the live one. `pg_restore --clean` drops only objects in the archive, so tables or columns from a later migration survive and goose then fails on them. `--exit-on-error --single-transaction` aborts the whole restore on any error.

Set `DUMP` on the block's second line. This replaces the database and leaves AppView stopped. The dump must pass a full read before the database is dropped. The script goes through `-c`, not stdin, because `pg_restore` reads the dump from stdin. It is one single-quoted string, so it must not contain a single quote.

```bash
sudo bash -euo pipefail -c '
DUMP="/opt/coves/backups/coves-<stamp>.dump"
POSTGRES=coves-prod-postgres
cd /opt/coves

DB_USER="$(docker exec "$POSTGRES" printenv POSTGRES_USER)"
DB_NAME="$(docker exec "$POSTGRES" printenv POSTGRES_DB)"

test -s "$DUMP"
CONTAINER="$POSTGRES" bash scripts/pg-backup.sh --verify "$DUMP"
toc=$(docker exec -i "$POSTGRES" pg_restore --list < "$DUMP")

docker stop coves-prod-appview
docker exec "$POSTGRES" dropdb -U "$DB_USER" "$DB_NAME"
docker exec "$POSTGRES" createdb -U "$DB_USER" "$DB_NAME"
docker exec -i "$POSTGRES" pg_restore --exit-on-error --single-transaction \
  --no-owner -U "$DB_USER" -d "$DB_NAME" < "$DUMP"
if [[ "$toc" == *" FUNCTION public saves_replace_verified_archive("* ]]; then
  docker exec "$POSTGRES" psql -X -v ON_ERROR_STOP=1 -U "$DB_USER" -d "$DB_NAME" \
    -c "REVOKE EXECUTE ON FUNCTION public.saves_replace_verified_archive(text,text,text) FROM PUBLIC"
fi
if [[ "$toc" == *" TABLE public saves_login_sessions "* ]]; then
  docker exec -i "$POSTGRES" psql -X -1 -v ON_ERROR_STOP=1 -U "$DB_USER" -d "$DB_NAME" \
    -f - < scripts/prepare-saves-restore.sql
else
  docker exec "$POSTGRES" psql -X -1 -v ON_ERROR_STOP=1 -U "$DB_USER" -d "$DB_NAME" \
    -c "DELETE FROM oauth_requests; DELETE FROM oauth_mobile_codes;"
fi
'
```

Keep the database roles present when restoring permissions. The explicit revoke also covers older dumps that omitted privileges. Legacy dumps that excluded private table data cannot restore Saves. Use a complete snapshot. For pre-Saves backups this procedure assumes migration 115 or later. Do not use intermediate schemas 135–140 for recovery.

Preserve the latest consistent OAuth session, sealed login, grant, custody and retirement state together before dropping the database. Prefer recovery to the latest consistent point over a nightly dump. A refresh after the snapshot may have replaced its token. Never overwrite a newer family with the snapshot or retry an obsolete refresh token. If the latest state is unavailable, keep affected access blocked and require sign-in for unusable credentials. Recovery itself does not require blanket reauthorization.

**After reconciling any newer rows**, rerun the `prepare-saves-restore.sql` command above while offline, before any AppView starts. It clears unfinished logins and advances the verification sequence past all retained checks so every grant needs fresh verification.

The block leaves AppView stopped. Verify ordinary decisions and private rows survived. Reconcile post-snapshot withdrawals, account deletions, session retirement and consent changes against independently preserved newer state **before allowing access**. Do not accept a restored grant or admission as proof. Keep the instance isolated if that history cannot be established; the database alone cannot recover missing decisions. Recreate AppView with Saves off rather than starting an old container with stale settings. Follow [archive admission and recovery](SAVES_AUTHORIZATION.md) and verify continuity and backfill before readmitting the archive. Require live grant revalidation before private use. Never reset a checkpoint or extend custody because of a restore.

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
