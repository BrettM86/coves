#!/usr/bin/env bash
set -euo pipefail

# Never contact a daemon, even if a child shell drops the Docker stub.
unset DOCKER_CONTEXT
export DOCKER_HOST=unix:///nonexistent/coves-build-test.sock
VERSION=stale docker compose --env-file .env.prod.example -f docker-compose.prod.yml config --format json |
    jq -e '.services.appview | .image == "coves/appview:stale" and .pull_policy == "never" and (has("build") | not)'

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
    esac
}
export -f docker
if FAIL_BUILD=1 bash scripts/deploy-appview.sh; then exit 1; fi
grep -qx VERSION=old .env
! grep -q ' up ' calls || exit 1
bash scripts/deploy-appview.sh
grep -qx "VERSION=$expected_tag" .env
bash scripts/deploy-appview.sh --rollback old
grep -qx VERSION=old .env
rm .env
bash scripts/setup-production.sh
test "$(grep -c '^build ' calls)" = 3
grep -q ' build caddy pds$' calls
grep -q ' pull postgres$' calls
