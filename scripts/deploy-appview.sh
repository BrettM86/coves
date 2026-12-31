#!/bin/bash
# Deploy the AppView on the production box and record which image is deployed.
#
# Usage (from the checkout, normally /opt/coves):
#   ./scripts/deploy-appview.sh                 # build HEAD and run it
#   ./scripts/deploy-appview.sh --rollback TAG  # run an image already on the box
#
# docker-compose.prod.yml names the image coves/appview:${VERSION}, and Compose
# reads VERSION from .env. This script is the one place that changes that line,
# so every later Compose command (an `up` after an env edit, a Caddy recreate)
# resolves to the image that is actually deployed. Never source or print .env.
#
# It does not pull from git and touches no service but appview.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PROJECT_DIR="$(dirname "$SCRIPT_DIR")"
compose=(docker compose -f "$PROJECT_DIR/docker-compose.prod.yml")
ENV_FILE="$PROJECT_DIR/.env"
SERVICE="appview"
CONTAINER="coves-prod-appview"
IMAGE_REPOSITORY="coves/appview"

log()   { echo "[deploy-appview] $1"; }
error() { echo "[deploy-appview] ERROR: $1" >&2; exit 1; }

rollback_tag=""
case "${1:-}" in
    "") [ $# -eq 0 ] || error "usage: $0 [--rollback TAG]" ;;
    --rollback)
        rollback_tag="${2:-}"
        [ -n "$rollback_tag" ] || error "--rollback needs an image tag (see: docker image ls $IMAGE_REPOSITORY)"
        [ $# -eq 2 ] || error "usage: $0 [--rollback TAG]"
        ;;
    *) error "usage: $0 [--rollback TAG]" ;;
esac

cd "$PROJECT_DIR"
[ -f "$ENV_FILE" ] || error "$ENV_FILE not found"
# sed -i replaces the file, which would turn a symlink into a regular file.
[ ! -L "$ENV_FILE" ] || error "$ENV_FILE is a symlink; this script only edits a regular file"
version_lines="$(grep -c '^VERSION=' "$ENV_FILE" || true)"
[ "$version_lines" -le 1 ] || error "$ENV_FILE has $version_lines VERSION= lines; leave one and run again"
recorded_version="$(sed -n 's/^VERSION=//p' "$ENV_FILE")"

case "$(sed -n 's/^COMPOSE_FILE=//p' "$ENV_FILE")" in
    ''|docker-compose.prod.yml) ;;
    docker-compose.prod.yml:docker-compose.prod.spaces.yml)
        compose+=(-f "$PROJECT_DIR/docker-compose.prod.spaces.yml")
        # Never auto-start a stopped archive or recreate it under live workers.
        running="$("${compose[@]}" ps --status running --services spaces spaces-callback)"
        grep -qx spaces-callback <<< "$running" || error "spaces-callback owns the AppView network and must be running"
        if ! grep -qx spaces <<< "$running"; then
            # Let Compose resolve shell overrides and .env quoting. Never print the configuration.
            enabled="$("${compose[@]}" config --format json | jq -er '.services.appview.environment.SAVES_AUTHORIZATION_ENABLED')"
            [ "$enabled" = false ] || error "spaces is stopped; disable Saves before deploying AppView alone"
        fi ;;
    *) error "unrecognized production COMPOSE_FILE in .env" ;;
esac

previous_image="$(docker inspect --format '{{.Config.Image}}' "$CONTAINER" 2>/dev/null || echo none)"

if [ -n "$rollback_tag" ]; then
    case "$rollback_tag" in
        latest) error "refusing to deploy the floating tag 'latest'" ;;
        *[!A-Za-z0-9_.-]*) error "invalid image tag: $rollback_tag" ;;
    esac
    docker image inspect "$IMAGE_REPOSITORY:$rollback_tag" > /dev/null 2>&1 \
        || error "image $IMAGE_REPOSITORY:$rollback_tag is not on this host"
    VERSION="$rollback_tag"
else
    log "Building $SERVICE from HEAD..."
    VERSION="$(bash "$SCRIPT_DIR/build-appview.sh")"
fi
export VERSION
log "Target image: $IMAGE_REPOSITORY:$VERSION (running now: $previous_image)"

# Record the tag only once the image exists, and before `up`, so .env never
# names an image that was not built.
if grep -q '^VERSION=' "$ENV_FILE"; then
    sed -i "s/^VERSION=.*/VERSION=$VERSION/" "$ENV_FILE"
else
    printf '\nVERSION=%s\n' "$VERSION" >> "$ENV_FILE"
fi
[ "$(grep -c "^VERSION=$VERSION\$" "$ENV_FILE")" = "1" ] || error "could not record VERSION=$VERSION in $ENV_FILE"
log "Recorded VERSION=$VERSION in .env"

# Prints what an operator needs after a failed deploy. A rollback is only
# offered for a tag this script would accept.
report_failure() {
    echo "[deploy-appview] ERROR: $1" >&2
    echo "[deploy-appview] .env now records VERSION=$VERSION (before this run: '${recorded_version:-not set}')." >&2
    echo "[deploy-appview] Logs: docker logs --tail 100 $CONTAINER" >&2
    local previous_tag="${previous_image#"$IMAGE_REPOSITORY":}"
    case "$previous_tag" in
        ""|"$previous_image"|"$VERSION"|none|latest|*[!A-Za-z0-9_.-]*) ;;
        *)
            echo "[deploy-appview] Previous image: $previous_image. To go back: $0 --rollback $previous_tag" >&2
            echo "[deploy-appview] If this deploy applied migrations, the previous image refuses to start until DATABASE_SCHEMA_ACCEPT_NEWER is set (docs/PRODUCTION_DEPLOY.md)." >&2
            ;;
    esac
    exit 1
}

log "Recreating $SERVICE..."
if ! "${compose[@]}" up -d --no-deps "$SERVICE"; then
    # If the old container was never replaced, put its tag back so .env keeps
    # naming the image that is running.
    still_running="$(docker inspect --format '{{.Config.Image}}' "$CONTAINER" 2>/dev/null || echo none)"
    previous_tag="${previous_image#"$IMAGE_REPOSITORY":}"
    case "$previous_tag" in
        ""|"$previous_image"|none|latest|*[!A-Za-z0-9_.-]*) ;;
        *)
            if [ "$still_running" = "$previous_image" ]; then
                sed -i "s/^VERSION=.*/VERSION=$previous_tag/" "$ENV_FILE"
                error "docker compose up failed; $CONTAINER is still on $previous_image and .env records VERSION=$previous_tag again"
            fi
            ;;
    esac
    report_failure "docker compose up failed; $CONTAINER is on '$still_running'"
fi

log "Waiting for $CONTAINER to report healthy..."
status="missing"
for _ in $(seq 1 90); do
    status="$(docker inspect --format '{{.State.Health.Status}}' "$CONTAINER" 2>/dev/null || echo missing)"
    [ "$status" = "healthy" ] && break
    sleep 2
done

running_image="$(docker inspect --format '{{.Config.Image}}' "$CONTAINER" 2>/dev/null || echo none)"
if [ "$running_image" != "$IMAGE_REPOSITORY:$VERSION" ]; then
    report_failure "$CONTAINER is on image '$running_image' (wanted $IMAGE_REPOSITORY:$VERSION)"
fi
if [ "$status" != "healthy" ]; then
    # Migrations run before the server listens, so a long one keeps the
    # container out of "healthy" without anything being wrong.
    if [ "$(docker inspect --format '{{.State.Running}} {{.RestartCount}}' "$CONTAINER" 2>/dev/null)" = "true 0" ]; then
        echo "[deploy-appview] $CONTAINER is still running and has not restarted; it may be applying migrations. Read its logs before rolling back: interrupting a migration is worse than waiting." >&2
    fi
    report_failure "$CONTAINER is '$status' after 180s on $running_image"
fi

log "$CONTAINER is healthy on $running_image"
