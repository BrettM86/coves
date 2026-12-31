#!/usr/bin/env bash
# Read-only acceptance check for the running disposable phone fixture.
# Does not start services, create accounts, or read/print fixture credentials.
set -euo pipefail

ROOT=$(realpath "$(dirname "$0")/..")
CA="$ROOT/.amp/in/phone-saves/ca.crt"
host=${PHONE_HOST:-phone-saves.local.coves.dev}
PROXY=http://127.0.0.1:18443
fail() { echo "FAIL: $*" >&2; exit 1; }
for tool in curl node; do
    command -v "$tool" >/dev/null || fail "$tool is required"
done
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
# Ignore user curl configuration and ambient proxies; never emit response bodies.
CURL=(curl -q --silent --connect-timeout 3 --max-time 10)

"${CURL[@]}" --noproxy '*' --fail "$PROXY/proxy.pac" \
    -o "$WORK/proxy.pac" 2>/dev/null || fail 'PAC is not available on port 18443'
node - "$WORK/proxy.pac" "$host" <<'NODE'
const fs = require('node:fs');
const vm = require('node:vm');
const context = vm.createContext({
    dnsDomainIs: (host, domain) => host.endsWith(domain),
    isPlainHostName: host => !host.includes('.'),
    shExpMatch: (value, pattern) => new RegExp('^' + pattern.split('*')
        .map(part => part.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')).join('.*') + '$').test(value),
});
try {
    vm.runInContext(fs.readFileSync(process.argv[2], 'utf8'), context, {timeout: 1000});
    const allowed = [process.argv[3]];
    const direct = ['example.com', 'localhost', '127.0.0.1', 'other.' + allowed[0], allowed[0] + '.example.com'];
    for (const host of [...allowed, ...direct]) {
        for (const scheme of ['http', 'https']) {
            context.url = `${scheme}://${host}/`;
            context.host = host;
            const result = vm.runInContext('FindProxyForURL(url, host)', context, {timeout: 1000});
            const valid = allowed.includes(host)
                ? typeof result === 'string' && /^PROXY [^\s;:]+:18443$/.test(result.trim())
                : typeof result === 'string' && result.trim() === 'DIRECT';
            if (!valid) throw Error('routing mismatch');
        }
    }
} catch {
    console.error('FAIL: PAC must proxy only the fixture host on port 18443, DIRECT otherwise');
    process.exit(1);
}
NODE
echo 'ok: PAC allowlist and DIRECT fallback'

# Require an explicit HTTP denial of CONNECT, not a timeout or failed TLS handshake.
for authority in "unknown.$host:443" "$host:444"; do
    status=$("${CURL[@]}" --noproxy '' --proxy "$PROXY" --proxytunnel \
        -o /dev/null -w '%{http_connect}' "http://$authority/" 2>/dev/null) || true
    [[ "$status" =~ ^4[0-9][0-9]$ ]] || fail 'proxy did not explicitly reject a forbidden CONNECT target'
done
echo 'ok: proxy rejects unknown hosts and non-443 ports'

[[ -r "$CA" ]] || fail 'fixture CA certificate is missing'
"${CURL[@]}" --noproxy '*' --cacert "$CA" --fail \
    --connect-to "$host:443:127.0.0.1:18444" \
    "https://$host/oauth-client-metadata.json" -o "$WORK/client.json" || fail 'verified raw TLS failed'
"${CURL[@]}" --noproxy '*' --fail -H "Host: $host" \
    http://127.0.0.1:18445/oauth-client-metadata.json -o "$WORK/local.json" || fail 'Serve upstream failed'
cmp "$WORK/client.json" "$WORK/local.json" || fail 'client metadata differs on Serve upstream'

"${CURL[@]}" --noproxy '' --proxy "$PROXY" --cacert "$CA" --fail \
    "https://$host/.well-known/oauth-authorization-server" \
    -o "$WORK/provider.json" 2>/dev/null || fail 'provider OAuth metadata is unavailable'
node - "$WORK/provider.json" "$host" <<'NODE'
try {
    const metadata = JSON.parse(require('node:fs').readFileSync(process.argv[2], 'utf8'));
    if (metadata.issuer !== 'https://' + process.argv[3]) throw Error('issuer mismatch');
} catch {
    console.error('FAIL: unexpected provider issuer');
    process.exit(1);
}
NODE
echo 'ok: provider issuer matches the phone fixture origin'

status=$("${CURL[@]}" --noproxy '' --proxy "$PROXY" --cacert "$CA" \
    "https://$host/xrpc/social.coves.actor.getSaved" \
    -o /dev/null -w '%{http_code}' 2>/dev/null) || fail 'AppView getSaved request failed'
[[ "$status" == 401 || "$status" == 403 ]] || fail 'unauthenticated getSaved must return 401 or 403 (not 404)'
echo 'ok: AppView getSaved exists and rejects unauthenticated access'
