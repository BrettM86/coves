#!/usr/bin/env bash
# First production installation only. Never reuse this for recovery or restart.
set -euo pipefail
cd "$(dirname "$0")/.."
compose=(docker compose -f docker-compose.prod.yml -f docker-compose.prod.spaces.yml)
storage=/opt/coves-private/spaces
[[ -d $storage && ! -L $storage && $(stat -c '%u:%a' "$storage") == 0:700 ]] || {
    echo 'Expected a root-owned private directory with mode 0700' >&2
    exit 1
}
"${compose[@]}" config --format json | jq -e '
    .services.appview.environment.SAVES_AUTHORIZATION_ENABLED == "false" and
    .services.spaces.environment.JETSTREAM_SPACES_RELAY_ONLY == "false"' >/dev/null
"${compose[@]}" ps --status running --services spaces-callback | grep -qx spaces-callback
[[ -z $("${compose[@]}" ps -aq spaces) ]] || { echo 'Spaces already provisioned' >&2; exit 1; }

# mkdir without -p is the freshness check. A partial start requires inspection.
mkdir -m 0700 "$storage/archive"
chown 65532:65532 "$storage/archive"
"${compose[@]}" up -d --no-deps spaces
for attempt in {1..30}; do
    if archive=$("${compose[@]}" exec -T spaces-callback wget -q -T 2 -O - \
        'http://127.0.0.1:3002/xrpc/network.bsky.jetstream.spaces.getStatus?limit=1' |
        jq -er '.archiveId | strings | select(test("^[A-Z2-7]+$"))'); then
        # Status alone cannot attest to backfill or ownership of the debug socket.
        pid=$(docker inspect "$("${compose[@]}" ps -q spaces)" | jq -er --arg path "$storage/archive" '
            .[0] | select(.State.Running and any(.Mounts[]; .Source == $path and .Destination == "/data" and .RW)
                and (.Config.Env | index("JETSTREAM_SPACES_RELAY_ONLY=false"))) | .State.Pid')
        nsenter -t "$pid" -n ss -Hlnpt | awk -v pid="$pid" '
            index($0, "pid=" pid ",") { listening[$4]=1 }
            END { exit !(listening["127.0.0.1:3002"] && listening["127.0.0.1:3003"]) }'
        "${compose[@]}" exec -T postgres sh -c \
            'exec psql -Xq -1 -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -v archive_id="$1" -f -' \
            sh "$archive" < scripts/admit-saves-archive.sql
        echo 'Fresh archive admitted. Saves remains disabled.'
        exit 0
    fi
    sleep 1
done
echo 'Archive status unavailable. Keep Saves disabled and inspect the installation.' >&2
exit 1
