#!/usr/bin/env bash
set -euo pipefail
source scripts/lib/ci-stack.sh
stack_detect_arch
private() { docker compose -f docker-compose.ci.saves.yml -p "$PROJECT-private" "$@"; }

# Each suite owns its EXIT trap, including teardown before the next suite.
# The first required pass names the top-level test selected by the runner.
run_suite() (
    local start=$SECONDS
    local extra=()
    local runner_env=()
    if [[ $1 == "$instances" ]]; then
        extra=(postgres-b spaces-b)
        # The disposable server repo is did:plc, not A's did:web. Use the
        # public federation fixture's bridge admission for this local PDS
        # so B can index the community and post through the public feed.
        runner_env=(-e TRUSTED_BRIDGE_PDS_HOSTS=https://pds.coves.social)
    fi
    export DELIVERY_ADMIN DELIVERY_ROTATION DELIVERY_JWT DELIVERY_SEED DELIVERY_B_PASSWORD
    DELIVERY_B_PASSWORD=$(openssl rand -hex 24)
    DELIVERY_ADMIN=$(openssl rand -hex 24)
    DELIVERY_ROTATION=$(openssl rand -hex 32)
    DELIVERY_JWT=$(openssl rand -hex 32)
    if [[ -n $(private ps -aq) || -n $(docker volume ls -q --filter "label=com.docker.compose.project=$PROJECT-private") ]]; then
        echo 'Private delivery stack already exists; refusing to reuse it' >&2
        exit 1
    fi
    trap 'private down -v -t 3' EXIT
    private build
    private up --no-build -d --wait --wait-timeout 90 postgres plc-directory provider edge legacy spaces ${extra[@]+"${extra[@]}"}
    # Both Jetstreams consume the real PDS firehose. v2 needs a bootstrap roster:
    # listHosts exists on full relays, not on a PDS. Seed the only existing repo.
    DELIVERY_SEED=$(private exec -T provider node --input-type=module -e '
        const r = await fetch("https://pds.coves.social/xrpc/com.atproto.server.createAccount", {
            method: "POST", headers: {"Content-Type":"application/json"},
            body: JSON.stringify({handle:"seed.pds.coves.social",email:"seed@example.com",password:crypto.randomUUID()}),
            signal: AbortSignal.timeout(10000)
        });
        const account = await r.json();
        if (!r.ok || !account.did) throw Error("cannot bootstrap account feed");
        console.log(account.did)')
    private up --no-build -d --wait --wait-timeout 30 accounts
    time private run --rm --no-deps ${runner_env[@]+"${runner_env[@]}"} runner "$@"
    echo "$1 passed in $((SECONDS - start))s"
)

instances=Coves/tests/e2e/saves.TestPrivateBookmarkInstances
delivery=Coves/tests/e2e/saves.TestPrivateBookmarkDelivery
run_suite "$instances"
run_suite "$delivery" "$delivery/Writes" \
    "$delivery/Writes/Post" "$delivery/Writes/Comment" "$delivery/Recovery" "$delivery/Privacy"
