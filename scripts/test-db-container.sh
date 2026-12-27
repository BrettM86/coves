#!/usr/bin/env bash
# One host port, one container. Older worktrees used their directory as the
# Compose project, so find the service by name and label before creating it.
set -euo pipefail

name=coves-test-postgres
container() {
    docker ps -aq --filter "name=^/${name}$" --filter label=com.docker.compose.service=postgres-test "$@"
}

id=$(container)
case ${1:-} in
    up)
        if [[ -n $id ]]; then
            # Starting a running container is a no-op, unlike Compose recreation.
            docker start "$id" >/dev/null
            exit 0
        fi
        ;;
    stop)
        if [[ -n $id ]]; then docker stop "$id"; fi
        exit 0
        ;;
    reset)
        if [[ -n $id ]]; then docker rm -f "$id"; fi
        ;;
    *) echo "usage: $0 up|stop|reset" >&2; exit 2 ;;
esac

if ! output=$(docker-compose -p coves-test -f docker-compose.dev.yml --env-file .env.dev --profile test up -d --no-recreate postgres-test 2>&1); then
    # A concurrent create can reserve the name before Docker lists the
    # container. Only accept a running service; testkit checks readiness.
    for _ in {1..10}; do
        if [[ -n $(container --filter status=running) ]]; then exit 0; fi
        sleep 0.5
    done
    echo "$output" >&2
    exit 1
fi
