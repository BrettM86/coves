#!/usr/bin/env bash
# pg-backup.sh — nightly logical backup of the production AppView Postgres.
#
# Run as root by coves-pg-backup.timer (scripts/systemd/) from the installed
# copy at /usr/local/sbin/coves-pg-backup, never from the /opt/coves checkout:
# deploys `git pull` that checkout, and an untracked or edited script there
# blocks the pull. docs/PRODUCTION_BACKUPS.md has the install steps.
#
# Custom format (-Fc) so a restore can be selective. The dump is streamed out
# of the container and written by the host under umask 077, so it is root-only
# from its first byte: it holds every hosted community's sealed PDS password
# and every aggregator's sealed OAuth session.
#
# NOT covered: ENCRYPTION_KEY and the rest of /opt/coves/.env. Without
# ENCRYPTION_KEY the credential columns in this dump are unreadable ciphertext.

set -euo pipefail
umask 077

BACKUP_DIR="${BACKUP_DIR:-/opt/coves/backups}"
CONTAINER="${CONTAINER:-coves-prod-postgres}"
RETENTION_DAYS="${RETENTION_DAYS:-14}"

STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
DUMP="${BACKUP_DIR}/coves-${STAMP}.dump"

log() { echo "[$(date -u +%FT%TZ)] $*"; }

verify() {
    # --list alone misses truncation; a full read alone misses legacy exclusions.
    docker exec -i "$CONTAINER" pg_restore -f /dev/null < "$1"
    docker exec -i "$CONTAINER" pg_restore --list < "$1" | awk '
        $4 == "TABLE" && $5 == "public" && $6 ~ /^saves_/ { expected[$6] = 1 }
        $4 == "TABLE" && $5 == "DATA" && $6 == "public" {
            if ($7 ~ /^saves_/) included[$7] = 1
            else ordinary = 1
        }
        END {
            if (!ordinary) exit 1
            for (table in expected) if (!(table in included)) exit 1
        }
    '
}

if [[ $# == 2 && $1 == --verify ]]; then
    verify "$2"
    exit 0
fi
[[ $# == 0 ]] || { echo 'usage: pg-backup.sh [--verify DUMP]' >&2; exit 2; }

# Never keep an unverified copy for diagnostics. Use a private staging file
# in the destination directory so publication is a single rename.
partial=$(mktemp "${DUMP}.partial.XXXXXX")
trap 'rm -f -- "$partial"' EXIT
# bash skips the EXIT trap on a signal it has no trap for; systemd stops and
# timeouts send SIGTERM, so turn it into an exit the EXIT trap sees.
trap 'exit 143' TERM
trap 'exit 130' INT

log "backup starting: ${DUMP}"

# The user and database names are not hardcoded in this script or its unit
# file: they come from the container's environment. Preserve the whole
# database, including the private index and sealed credential families.
docker exec "${CONTAINER}" sh -c \
    'pg_dump -Fc --no-owner -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
    > "$partial"

verify "$partial"
mv "$partial" "${DUMP}"
log "backup verified: ${DUMP} ($(du -h "${DUMP}" | cut -f1))"

# A hard kill or power loss can bypass cleanup. Include legacy partials.
find "${BACKUP_DIR}" -maxdepth 1 -name 'coves-*.dump' -mtime "+${RETENTION_DAYS}" -delete
find "${BACKUP_DIR}" -maxdepth 1 \( -name 'coves-*.dump*.partial' -o -name 'coves-*.dump.partial.*' \) -print | while read -r stale; do
    log "WARNING: stale partial from a failed run: ${stale}" >&2
done

log "backup done"
