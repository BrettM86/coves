#!/usr/bin/env bash
set -euo pipefail

# Never contact a daemon, even if a child shell drops the Docker stub.
unset DOCKER_CONTEXT
export DOCKER_HOST=unix:///nonexistent/coves-build-test.sock
VERSION=stale docker compose --env-file .env.prod.example -f docker-compose.prod.yml config --format json |
    jq -e '.services.appview | .image == "coves/appview:stale" and .pull_policy == "never" and (has("build") | not)'

# Render only: no private files, credentials, images or running containers needed.
(
    export VERSION=stale
    unset SAVES_ACCOUNT_FEED_URL SAVES_CREDENTIAL_KEY SAVES_BROKER_TOKEN SAVES_AUTHORIZATION_ENABLED
    docker compose --env-file .env.prod.example -f docker-compose.prod.yml config --format json |
        jq -e '.services | (has("spaces") | not) and
            (.appview.environment | (.SAVES_BROKER_URL // "") == "" and
                (.SAVES_SPACES_DEBUG_ADDR // "") == "" and (.SAVES_BROKER_TOKEN_FILE // "") == "")'

    export SAVES_CREDENTIAL_KEY=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=
    export SAVES_BROKER_TOKEN=render-test-token-must-not-enter-environment
    export SAVES_AUTHORIZATION_ENABLED=true
    # Base-only rollback can read sealed rows without enabling authorization.
    for key in "" "$SAVES_CREDENTIAL_KEY"; do
        SAVES_CREDENTIAL_KEY="$key" docker compose --env-file .env.prod.example -f docker-compose.prod.yml config --format json |
            jq -e --arg key "$key" --arg token "$SAVES_BROKER_TOKEN" '
                .services.appview.environment as $env |
                $env.SAVES_AUTHORIZATION_ENABLED == "false" and
                ($env.SAVES_CREDENTIAL_KEY // "") == $key and
                all(.services[].environment // {} | .[]; tostring | contains($token) | not)'
    done
    unset SAVES_AUTHORIZATION_ENABLED
    compose=(docker compose --env-file .env.prod.example -f docker-compose.prod.yml -f docker-compose.prod.spaces.yml)
    "${compose[@]}" config --format json |
        jq -e '.services.spaces.environment.JETSTREAM_SPACES_PUBLIC_JETSTREAM_URL == "https://jetstream.us-east.bsky.network"'
    export SAVES_ACCOUNT_FEED_URL=https://accounts.example.invalid
    "${compose[@]}" config --format json |
        jq -e --arg project "$PWD/" --arg feed "$SAVES_ACCOUNT_FEED_URL" --arg key "$SAVES_CREDENTIAL_KEY" --arg broker_token "$SAVES_BROKER_TOKEN" '
            def private_bind($service; $target):
                [$service.volumes[]? | select(.target == $target)] |
                length == 1 and (.[0] | .type == "bind" and
                    (.source | startswith("/") and (startswith($project) | not)));
            .services.appview as $app | .services.spaces as $spaces |
            ([$spaces.volumes[] | select(.target == $spaces.environment.JETSTREAM_SPACES_BROKER_TOKEN_FILE)][0]) as $token |
            ($spaces.image | test("@sha256:[0-9a-f]{64}$")) and
            ($spaces | has("build") | not) and
            $spaces.logging.driver == "none" and
            ($spaces.environment | .JETSTREAM_SPACES_ADDR == "127.0.0.1:3002" and
                .JETSTREAM_SPACES_DEBUG_ADDR == "127.0.0.1:3003" and
                .JETSTREAM_SPACES_NOTIFICATION_LISTEN == "127.0.0.1:3004" and
                .JETSTREAM_SPACES_PUBLIC_JETSTREAM_URL == $feed and
                .JETSTREAM_SPACES_DATA_DIR == "/data" and .JETSTREAM_SPACES_RELAY_ONLY == "false" and
                (has("JETSTREAM_SPACES_BROKER_TOKEN") | not)) and
            $app.network_mode == "service:spaces-callback" and
            $spaces.network_mode == $app.network_mode and ($spaces.ports | length == 0) and
            (($app.networks // {}) | length == 0) and (($app.ports // []) | length == 0) and
            ($app.environment | .SAVES_BROKER_URL == "http://127.0.0.1:3002" and
                .SAVES_SPACES_DEBUG_ADDR == "127.0.0.1:3003" and .SAVES_CREDENTIAL_KEY == $key and
                .SAVES_AUTHORIZATION_ENABLED == "false" and .SAVES_PILOT_FILE == "/run/saves-control/mode" and
                (has("SAVES_BROKER_TOKEN") | not)) and
            all(.services[].environment // {} | .[]; tostring | contains($broker_token) | not) and
            (.services["spaces-callback"].networks["coves-internal"].aliases | index("appview") != null) and
            (.services["spaces-callback"].ports | length == 1 and (.[0] | .host_ip == "127.0.0.1" and
                .published == "8080" and .target == 8080 and .protocol == "tcp")) and
            private_bind($spaces; "/data") and
            private_bind($spaces; $spaces.environment.JETSTREAM_SPACES_BROKER_TOKEN_FILE) and
            private_bind($app; $app.environment.SAVES_BROKER_TOKEN_FILE) and
            private_bind($app; "/run/saves-control") and
            any($app.volumes[]; .target == "/run/saves-control" and .read_only == true) and
            all($app.volumes[]; .target != "/run/saves-control/mode") and
            $token.read_only == true and
            any($app.volumes[]; .target == $app.environment.SAVES_BROKER_TOKEN_FILE and
                .source == $token.source and .read_only == true) and
            all($app.volumes[]; .source != ([$spaces.volumes[] | select(.target == "/data")][0].source))'

    # Private host locations must be fixed, not configurable through .env.
    "${compose[@]}" config --no-interpolate --format json |
        jq -e 'all(.services.spaces.volumes[]; .source | contains("$") | not)'

    for required in SAVES_CREDENTIAL_KEY; do
        if output=$(env "$required=" "${compose[@]}" config --format json 2>&1); then
            echo "Spaces overlay accepted missing $required" >&2
            exit 1
        fi
        grep -q "$required" <<< "$output"
    done
)

repo=$(mktemp -d)
trap 'rm -rf "$repo"' EXIT
local_vars=$(git rev-parse --local-env-vars)
while read -r name; do unset "$name"; done <<< "$local_vars"
git clone -q --shared --no-tags . "$repo"
cp scripts/{build-appview,deploy-appview,setup-production}.sh "$repo/scripts/"
cd "$repo"
expected_revision=$(git rev-parse HEAD)
expected_tag=$(git rev-parse --short HEAD)
export expected_revision expected_tag
export VERSION=stale
echo VERSION=old > .env
printf 'POSTGRES_DB=test\nPOSTGRES_USER=test\n' > .env.prod
echo dirty > Dockerfile
git add Dockerfile
touch stray

docker() {
    echo "$*" >> calls
    case "$1" in
        build)
            test "$*" = "build --load --label org.opencontainers.image.revision=$expected_revision -t coves/appview:$expected_tag ${!#}"
            git show HEAD:Dockerfile | cmp - "${!#}/Dockerfile"
            test ! -e "${!#}/stray" && test ! -e "${!#}/.env.prod" || exit 1
            test "${FAIL_BUILD:-0}" = 0 ;;
        inspect)
            if [[ $* == *Health* ]]; then echo healthy; else echo "coves/appview:$VERSION"; fi ;;
        compose)
            if [[ $* == *' config '* ]]; then
                jq -n --arg enabled "$(sed -n 's/^SAVES_AUTHORIZATION_ENABLED=//p' .env)" \
                    '{services: {appview: {environment: {SAVES_AUTHORIZATION_ENABLED: $enabled}}}}'
            elif [[ $* == *' ps '* ]]; then
                case "${spaces_running:-0}" in
                    1) printf '%s\n' spaces spaces-callback ;;
                    callback) echo spaces-callback ;;
                esac
            fi ;;
    esac
}
export -f docker
if FAIL_BUILD=1 bash scripts/deploy-appview.sh; then exit 1; fi
grep -qx VERSION=old .env
! grep -q ' up ' calls || exit 1
bash scripts/deploy-appview.sh
grep -qx "VERSION=$expected_tag" .env
echo 'COMPOSE_FILE=docker-compose.prod.yml:docker-compose.prod.spaces.yml' >> .env
if bash scripts/deploy-appview.sh --rollback old; then exit 1; fi
grep -qx "VERSION=$expected_tag" .env
export spaces_running=1
bash scripts/deploy-appview.sh --rollback old
grep -q 'docker-compose.prod.spaces.yml up -d --no-deps appview$' calls
grep -qx VERSION=old .env
# The callback keeps AppView reachable during an archive fence. Only enabled
# authorization requires the daemon; both deploy paths must honor .env.
export spaces_running=callback
for action in deploy rollback; do
    printf 'VERSION=old\nCOMPOSE_FILE=docker-compose.prod.yml:docker-compose.prod.spaces.yml\nSAVES_AUTHORIZATION_ENABLED=true\n' > .env
    arguments=()
    if [[ $action == rollback ]]; then arguments=(--rollback old); fi
    previous_up_count=$(grep -c ' up ' calls || true)
    if bash scripts/deploy-appview.sh "${arguments[@]}"; then
        echo "$action accepted enabled authorization without spaces" >&2
        exit 1
    fi
    grep -qx VERSION=old .env
    test "$(grep -c ' up ' calls || true)" = "$previous_up_count"
    sed -i 's/SAVES_AUTHORIZATION_ENABLED=true/SAVES_AUTHORIZATION_ENABLED=false/' .env
    bash scripts/deploy-appview.sh "${arguments[@]}"
    grep -q 'docker-compose.prod.spaces.yml up -d --no-deps appview$' calls
    if [[ $action == deploy ]]; then
        grep -qx "VERSION=$expected_tag" .env
    else
        grep -qx VERSION=old .env
    fi
done
rm .env
bash scripts/setup-production.sh
test "$(grep -c '^build ' calls)" = 4
grep -q ' build caddy pds$' calls
grep -q ' pull postgres$' calls
