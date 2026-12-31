#!/usr/bin/env bash
# Foreground disposable phone stack. Ctrl-C tears down only this project.
set -euo pipefail
source scripts/lib/ci-stack.sh
stack_detect_arch
umask 077
dir=.amp/in/phone-saves
mkdir -p .amp/in
mkdir "$dir" || { echo 'Phone fixture already exists' >&2; exit 1; }
project="$(ci_project_for_checkout "$REPO_ROOT")-phone"
compose_phone() { docker compose --project-directory "$REPO_ROOT" -p "$project" -f "$dir/compose.yml" "$@"; }
export DELIVERY_ADMIN DELIVERY_ROTATION DELIVERY_JWT DELIVERY_SEED DELIVERY_B_PASSWORD
DELIVERY_ADMIN=$(openssl rand -hex 24)
DELIVERY_ROTATION=$(openssl rand -hex 32)
DELIVERY_JWT=$(openssl rand -hex 32)
DELIVERY_B_PASSWORD=$(openssl rand -hex 24)

# Derive the fixture from CI without putting its production-shaped names
# on a phone. Delete the one-day CA signing key before opening ingress.
# The PDS refuses OAuth metadata fetches under .test and example.org.
host=${PHONE_HOST:-phone-saves.local.coves.dev}
[[ $host =~ ^[a-z0-9-]+(\.[a-z0-9-]+)+$ ]]
domains() { sed 's/coves\.social/saves.local.coves.dev/g;s/plc\.directory/plc.saves.local.coves.dev/g' "$1"; }
domains docker/ci-saves/init.sh | sed -e '/^chmod/i rm /tmp/root.key' \
    -e "s|DNS:plc.saves.local.coves.dev|DNS:$host,DNS:plc.saves.local.coves.dev|" \
    -e "s|=/saves.local.coves.dev/|=/$host/saves.local.coves.dev/|g" >"$dir/init.sh"
domains docker/ci-saves/Caddyfile >"$dir/Caddyfile"
cat >>"$dir/Caddyfile" <<EOF

# One browser origin. The provider owns /oauth/authorize and discovery.
(phone) {
    @app path /oauth/login /oauth/mobile/* /oauth/callback /oauth/logout /oauth/refresh /oauth-client-*.json /xrpc/social.coves.* /xrpc/_health /static/images/lil_dude.png
    reverse_proxy @app 127.0.0.1:8081
    reverse_proxy 127.0.0.1:3001
}
https://$host, https://$host:9443 {
    tls /fixture/tls.crt /fixture/tls.key
    import phone
}
http://$host:9444 {
    import phone
}
EOF
domains docker-compose.ci.saves.yml | sed \
    -e "s|./docker/ci-saves/Caddyfile|./$dir/Caddyfile|" \
    -e "s|volumes: \[fixture:/fixture\]|volumes: [fixture:/fixture, ./$dir/init.sh:/init.sh:ro]|" \
    -e "s|https://pds.saves.local.coves.dev|https://$host|g" \
    -e "s|PDS_HOSTNAME: pds.saves.local.coves.dev|PDS_HOSTNAME: $host|g" \
    -e "s|URL: https://saves.local.coves.dev|URL: https://$host|g" \
    -e '/^      SERVER_HANDLE:/a\      SERVER_DID: did:web:saves.local.coves.dev' >"$dir/compose.yml"
if [[ -n $(compose_phone ps -aq) || -n $(docker volume ls -q --filter "label=com.docker.compose.project=$project") ]]; then
    echo 'Refusing to reuse a previous stack' >&2
    exit 1
fi
cleanup() {
    compose_phone down -v -t 3 --remove-orphans
    rm -rf "$dir"
}
trap cleanup EXIT
compose_phone build
compose_phone up --no-build -d --wait --wait-timeout 90 postgres plc-directory provider edge legacy spaces
compose_phone exec -T netns cat /fixture/ca.crt >"$dir/ca.crt"
DELIVERY_SEED=$(compose_phone exec -T provider node --input-type=module -e '
    const r = await fetch("https://pds.saves.local.coves.dev/xrpc/com.atproto.server.createAccount", {
        method: "POST", headers: {"Content-Type":"application/json"},
        body: JSON.stringify({handle:"seed.pds.saves.local.coves.dev",email:"seed@example.com",password:crypto.randomUUID()}),
        signal: AbortSignal.timeout(10000)
    });
    const account = await r.json();
    if (!r.ok || !account.did) throw Error("cannot bootstrap account feed: " + account.error);
    console.log(account.did)')
compose_phone up --no-build -d --wait --wait-timeout 30 accounts
compose_phone run --rm -T --no-deps --name "$project-app" --entrypoint go runner \
    test -tags=e2e,nodynamic,phone -count=1 -timeout=24h -v -run '^TestPhoneSaves$' ./tests/e2e/saves &
app=$!
while ! docker exec "$project-app" test -s /tmp/phone-account 2>/dev/null; do
    if ! kill -0 "$app" 2>/dev/null; then wait "$app"; exit 1; fi
    sleep 2
done
for client in web phone; do
    docker exec "$project-app" cat "/tmp/$client-account" >"$dir/$client-account"
done
echo "Accounts in $dir/{web,phone}-account (handle, password). Stop with Ctrl-C."
python3 scripts/phone-saves-proxy.py "$(compose_phone ps -q netns)" "$project-app" "$host"
