#!/usr/bin/env bash
# Runs the production Caddyfile in the production Caddy image against a stub
# upstream and checks that the public tdpl.io hosts never forward Tidepool's
# /admin API (operators reach it on the box at 127.0.0.1:8091), while the
# bridge's public routes still reach Tidepool. It also checks the coves.social
# request-body limits: the frontend catch-all accepts large POST bodies only on
# the four image-carrying proxy routes (image upload, profile update, community
# create and community update), rejects oversized bodies
# everywhere else with 413 before a complete body reaches the frontend, and the
# AppView's own /xrpc route is not capped by the frontend limit. Finally it
# checks that img.coves.social forwards the client IP Caddy derives: a peer in
# a Cloudflare range has its CF-Connecting-IP trusted, any other peer keeps its
# own address whatever headers it forges. It also checks that the Caddy log
# never records the query string of the five search XRPC paths on any site
# with a log block (directly, through the frontend's /api/proxy/, and over
# plain HTTP), while every other request keeps its full URI, and that plain
# HTTP still answers a 308 to HTTPS on every host and serves a pending ACME
# HTTP-01 challenge. The Saved, bookmark, Space callback and OAuth callback
# paths log the same way as the searches, and the OAuth callback redirect
# keeps its query in the real Location while the log drops it, and the log
# drops the entire AppView saves callback redirect Location.
#
# The real Caddyfile is first validated as written (dummy token and email). The
# real TLS issuers (ACME over Cloudflare DNS) are then swapped for Caddy's
# internal CA after adapting, so the test needs no real tokens and no network
# beyond the image builds and pulls.
#
# Usage: scripts/caddy-edge-test.sh   (always rebuilds docker/caddy)
#        CADDY_EDGE_IMAGE=local/tag scripts/caddy-edge-test.sh   (build under another tag)
#        CADDYFILE=/path/to/copy scripts/caddy-edge-test.sh   (test another file)
set -euo pipefail

cd "$(dirname "$0")/.."

IMAGE="${CADDY_EDGE_IMAGE:-coves/caddy:edge-test}" # override for an isolated tag
# Client for the client-IP cases: curl and iproute2, run in Caddy's netns.
CLIENT_IMAGE=nicolaka/netshoot:v0.13
CADDYFILE="$(realpath "${CADDYFILE:-Caddyfile}")" # override to test a mutated copy
NAME="coves-caddy-edge-test-$$"
NETWORK="$NAME"
WORKDIR="$(mktemp -d)"

cleanup() {
	docker rm -f "$NAME-caddy" "$NAME-upstream" >/dev/null 2>&1 || true
	docker network rm "$NETWORK" >/dev/null 2>&1 || true
	rm -rf "$WORKDIR"
}
trap cleanup EXIT

command -v jq >/dev/null || { echo "jq is required" >&2; exit 1; }

# Always rebuild, so a stale tag can never stand in for the pinned Caddy.
docker build -q -t "$IMAGE" docker/caddy >/dev/null

# caddy-dns/cloudflare v0.2.4 rejects a token outside 35-50 characters at
# provision time, so validate gets a well-formed dummy.
CADDY_ENV=(-e ACME_EMAIL=edge-test@example.invalid
	-e CLOUDFLARE_API_TOKEN=edgeTestDummyToken_0123456789abcdefghij-)

# Validate the real Caddyfile as written, before any issuer swap.
if ! validate_out="$(docker run --rm "${CADDY_ENV[@]}" \
	-v "$CADDYFILE:/etc/caddy/Caddyfile:ro" "$IMAGE" \
	caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1)"; then
	echo "FAIL validate:  caddy validate rejected $CADDYFILE" >&2
	echo "$validate_out" | tail -20 >&2
	exit 1
fi
echo "ok   validate:  caddy validate"

# Adapt the real Caddyfile, then point every TLS policy at the internal CA.
# Each policy also keeps an ACME issuer after it, on a CA that cannot resolve:
# the internal CA always issues first, so that issuer never contacts anything,
# but its presence is what makes Caddy answer ACME HTTP-01 challenges on :80.
# A challenge planted in its storage (below) is then served the way a real
# Let's Encrypt validation would be.
ACME_TEST_CA=https://acme.invalid/directory
ACME_TEST_ISSUER_KEY=acme.invalid-directory # certmagic: CA host + "-" + path
docker run --rm "${CADDY_ENV[@]}" \
	-v "$CADDYFILE:/etc/caddy/Caddyfile:ro" "$IMAGE" \
	caddy adapt --config /etc/caddy/Caddyfile --adapter caddyfile |
	jq --arg ca "$ACME_TEST_CA" '.apps.tls.automation.policies |= map(.issuers = [{"module": "internal"}, {"module": "acme", "ca": $ca}])' \
		>"$WORKDIR/caddy.json"

# Pending HTTP-01 challenges, one per host whose certificate comes over
# HTTP-01 (every TLS host except the Cloudflare DNS-01 ones), in certmagic's
# distributed-challenge storage format.
ACME_TOKEN="edgeAcmeToken$$"
ACME_HOSTS=(coves.social tdpl.io pds.coves.me coves.me)
mkdir -p "$WORKDIR/challenge_tokens"
for host in "${ACME_HOSTS[@]}"; do
	jq -n --arg token "$ACME_TOKEN" --arg host "$host" \
		'{type: "http-01", status: "pending", token: $token,
		  keyAuthorization: ($token + ".keyauth-" + $host),
		  identifier: {type: "dns", value: $host}}' \
		>"$WORKDIR/challenge_tokens/$host.json"
done

# Stub upstream for every proxied service, one process on four ports:
# tidepool (80), coves-prod-frontend and pds (3000), spaces (3005) and
# appview (8080, health_uri /xrpc/_health). It reads the whole request body,
# counts the bytes it actually read (a peer that disconnects mid-body yields a
# short count; Content-Length is never echoed), replies
# "upstream <path> port=<port> bytes=<n>", and logs one line per request to
# stdout keyed by the X-Edge-Test-Id request header, ending with the
# X-Real-IP and X-Forwarded-For it received ([-] when absent). A request
# whose query has edge_location gets a 302 to that value instead, standing in
# for the AppView's callback redirect.
cat >"$WORKDIR/stub.py" <<'EOF'
import sys
import threading
from urllib.parse import parse_qs, urlsplit
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


def read_body(handler):
    """Return (bytes_read, complete)."""
    rfile = handler.rfile
    count = 0
    try:
        if "chunked" in handler.headers.get("Transfer-Encoding", "").lower():
            while True:
                line = rfile.readline(65537)
                if not line.endswith(b"\n"):
                    return count, False
                size = int(line.split(b";")[0].strip() or b"0", 16)
                if size == 0:
                    while True:
                        trailer = rfile.readline(65537)
                        if not trailer.endswith(b"\n"):
                            return count, False
                        if trailer in (b"\r\n", b"\n"):
                            return count, True
                remaining = size
                while remaining > 0:
                    chunk = rfile.read(min(remaining, 65536))
                    if not chunk:
                        return count, False
                    count += len(chunk)
                    remaining -= len(chunk)
                if rfile.readline(65537) not in (b"\r\n", b"\n"):
                    return count, False
        declared = int(handler.headers.get("Content-Length") or 0)
        remaining = declared
        while remaining > 0:
            chunk = rfile.read1(min(remaining, 65536))
            if not chunk:
                return count, False
            count += len(chunk)
            remaining -= len(chunk)
        return count, True
    except (OSError, ValueError):
        return count, False


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def handle_any(self):
        port = self.server.server_address[1]
        count, complete = read_body(self)
        request_id = self.headers.get("X-Edge-Test-Id", "-")
        print(
            f"request id={request_id} port={port} method={self.command} "
            f"path={self.path} bytes={count} complete={'yes' if complete else 'no'} "
            f"csrf_match={self.headers.get('X-CSRF-Token') == 'secret-' + request_id} "
            f"x_real_ip=[{self.headers.get('X-Real-IP', '-')}] "
            f"x_forwarded_for=[{self.headers.get('X-Forwarded-For', '-')}]",
            flush=True,
        )
        if not complete:
            self.close_connection = True
            return
        body = f"upstream {self.path} port={port} bytes={count}".encode()
        location = parse_qs(urlsplit(self.path).query).get("edge_location")
        try:
            self.send_response(302 if location else 200)
            if location:
                self.send_header("Location", location[0])
            self.send_header("Content-Type", "text/plain")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        except OSError:
            self.close_connection = True

    do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = do_OPTIONS = handle_any

    def log_message(self, *args):
        pass


servers = [ThreadingHTTPServer(("0.0.0.0", port), Handler) for port in (80, 3000, 3005, 8080)]
for server in servers[1:]:
    threading.Thread(target=server.serve_forever, daemon=True).start()
print("stub ready", flush=True)
servers[0].serve_forever()
EOF

docker network create "$NETWORK" >/dev/null
docker run -d --name "$NAME-upstream" --network "$NETWORK" \
	--network-alias tidepool --network-alias coves-prod-frontend --network-alias appview \
	--network-alias pds --network-alias spaces-callback \
	-v "$WORKDIR/stub.py:/stub.py:ro" python:3.11-slim python -u /stub.py >/dev/null
# Caddy health-checks appview at provisioning and marks it unhealthy for the
# whole 30s interval if port 8080 is not bound yet, so wait for the stub first.
stub_ready=no
for _ in $(seq 1 50); do
	if docker logs "$NAME-upstream" 2>/dev/null | grep -q '^stub ready$'; then
		stub_ready=yes
		break
	fi
	sleep 0.2
done
if [[ "$stub_ready" != yes ]]; then
	echo "stub upstream did not become ready" >&2
	docker logs "$NAME-upstream" 2>&1 | tail -20 >&2
	exit 1
fi
docker run -d --name "$NAME-caddy" --network "$NETWORK" -p 127.0.0.1::443 -p 127.0.0.1::80 \
	-v "$WORKDIR/caddy.json:/etc/caddy/caddy.json:ro" \
	-v "$WORKDIR/challenge_tokens:/data/caddy/acme/$ACME_TEST_ISSUER_KEY/challenge_tokens:ro" \
	"$IMAGE" caddy run --config /etc/caddy/caddy.json >/dev/null

PORT="$(docker port "$NAME-caddy" 443/tcp | head -1 | sed 's/.*://')"
HTTP_PORT="$(docker port "$NAME-caddy" 80/tcp | head -1 | sed 's/.*://')"

# The tdpl.io apex is the only tdpl.io site block. Bridged handles resolve
# over Tidepool's own DNS and need no certificate.
HOSTS=(tdpl.io)

request() { # host method path -> "status body"
	local host="$1" method="$2" path="$3" body status
	body="$(curl -sk --max-time 10 --path-as-is -X "$method" \
		--resolve "$host:$PORT:127.0.0.1" -o - -w '\n%{http_code}' \
		"https://$host:$PORT$path")"
	status="${body##*$'\n'}"
	body="${body%$'\n'*}"
	echo "$status $body"
}

wait_ready() {
	for _ in $(seq 1 50); do
		if [[ "$(request tdpl.io GET /.well-known/nodeinfo)" == "200 upstream"* ]]; then
			return 0
		fi
		sleep 0.2
	done
	echo "Caddy did not become ready" >&2
	docker logs "$NAME-caddy" 2>&1 | tail -20 >&2
	exit 1
}
wait_ready

failures=0

for method in confirmRegistration notifySpaceUpdate; do
	path="/xrpc/com.atproto.space.$method"
	[[ $(request coves.social POST "$path") == "200 upstream $path port=3005 bytes=0" ]] || { echo "FAIL Spaces POST $path"; exit 1; }
	[[ $(request coves.social GET "$path") == "200 upstream $path port=8080 bytes=0" ]] || { echo "FAIL Spaces GET $path"; exit 1; }
done
[[ $(request coves.social POST /xrpc/com.atproto.space.getSpace) == *'port=8080 bytes=0' ]] || { echo 'FAIL Spaces non-callback'; exit 1; }

expect_blocked() { # host method path
	local result
	result="$(request "$1" "$2" "$3")"
	if [[ "$result" != "404"* || "$result" == *upstream* ]]; then
		echo "FAIL blocked:   $2 https://$1$3 -> $result"
		failures=$((failures + 1))
	else
		echo "ok   blocked:   $2 https://$1$3"
	fi
}

expect_forwarded() { # host method path
	local result
	result="$(request "$1" "$2" "$3")"
	if [[ "$result" != "200 upstream $3 port=80 bytes=0" ]]; then
		echo "FAIL forwarded: $2 https://$1$3 -> $result"
		failures=$((failures + 1))
	else
		echo "ok   forwarded: $2 https://$1$3"
	fi
}

for host in "${HOSTS[@]}"; do
	expect_blocked "$host" GET /admin
	expect_blocked "$host" GET /admin/
	expect_blocked "$host" GET /admin/.env
	expect_blocked "$host" GET /admin/phpinfo.php
	expect_blocked "$host" GET /admin/metrics
	expect_blocked "$host" POST /admin/handles/migrate
	expect_blocked "$host" GET /ADMIN/metrics
	expect_blocked "$host" GET //admin/metrics
	expect_blocked "$host" GET /./admin/metrics
	expect_blocked "$host" GET /x/../admin/metrics
	expect_blocked "$host" GET /admin%2Fmetrics
	expect_blocked "$host" GET /%61dmin/metrics

	expect_forwarded "$host" GET /.well-known/atproto-did
	expect_forwarded "$host" GET /.well-known/webfinger
	expect_forwarded "$host" POST /inbox
	expect_forwarded "$host" GET /xrpc/com.atproto.sync.getRepo
done

# ── coves.social request-body limits ────────────────────────────────────
# Each case: label method path content-type body-bytes expected-status
# expected-port. A 200 case must show the receiving port and the full byte
# count; a 413 case must not leave a complete body in the upstream log (Caddy
# may forward part of an over-limit body before answering, so partial reads
# are allowed).
UPLOAD=/api/proxy/xrpc/social.coves.media.uploadImage
PROFILE=/api/proxy/xrpc/social.coves.actor.updateProfile
COMMUNITY_CREATE=/api/proxy/xrpc/social.coves.community.create
COMMUNITY_UPDATE=/api/proxy/xrpc/social.coves.community.update
POST_CREATE=/api/proxy/xrpc/social.coves.community.post.create
BODY_CASES=(
	"B1 POST $UPLOAD image/jpeg 9900000 200 3000"
	"B1 POST $UPLOAD image/jpeg 10000000 200 3000"
	"B2 POST $PROFILE application/json 4200000 200 3000"
	"B2 POST $COMMUNITY_CREATE application/json 4200000 200 3000"
	"B2 POST $COMMUNITY_UPDATE application/json 4200000 200 3000"
	"B3 POST $POST_CREATE application/json 1000000 200 3000"
	"B3 POST $POST_CREATE application/json 1040000 413 -"
	"B3 POST $POST_CREATE application/json 1100000 413 -"
	"B3 PUT $UPLOAD image/jpeg 1100000 413 -"
	"B3 PUT $PROFILE application/json 1100000 413 -"
	"B3 PUT $COMMUNITY_UPDATE application/json 1100000 413 -"
	"B4 POST $UPLOAD image/jpeg 10600000 413 -"
	"B4 POST $PROFILE application/json 10600000 413 -"
	"B4 POST $COMMUNITY_CREATE application/json 10600000 413 -"
	"B4 POST $COMMUNITY_UPDATE application/json 10600000 413 -"
	"B5 POST /xrpc/social.coves.media.uploadImage image/jpeg 10000000 200 8080"
	"B5 POST /xrpc/social.coves.media.uploadImage image/jpeg 12000000 200 8080"
)

body_file() { # bytes -> path of a file of exactly that many bytes
	local file="$WORKDIR/body-$1"
	[[ -f "$file" ]] || head -c "$1" /dev/zero >"$file"
	echo "$file"
}

# Sends one body to coves.social; sets send_rc, send_status, send_body.
send_body() { # id method path content-type bytes
	local out="$WORKDIR/response-$1"
	send_rc=0
	send_status="$(curl -sk --http1.1 -H 'Expect:' --noproxy '*' --max-time 120 \
		--resolve "coves.social:$PORT:127.0.0.1" -X "$2" \
		-H "Content-Type: $4" -H "X-Edge-Test-Id: $1" \
		--data-binary "@$(body_file "$5")" -o "$out" -w '%{http_code}' \
		"https://coves.social:$PORT$3")" || send_rc=$?
	send_body="$(cat "$out" 2>/dev/null || true)"
}

# Prints the upstream's log lines for one request id. A 413 can reach the
# client before the upstream logs its short read, so poll (bounded) for the
# line to appear; no line at all means nothing was forwarded.
upstream_records() { # id
	local lines
	for _ in $(seq 1 15); do
		lines="$(docker logs "$NAME-upstream" 2>/dev/null | grep -F "request id=$1 " || true)"
		if [[ -n "$lines" ]]; then
			echo "$lines"
			return 0
		fi
		sleep 0.2
	done
}

case_number=0
for body_case in "${BODY_CASES[@]}"; do
	read -r label method path content_type bytes want_status want_port <<<"$body_case"
	case_number=$((case_number + 1))
	id="edge-$case_number-$$"
	desc="$label $method https://coves.social$path ($bytes bytes)"
	send_body "$id" "$method" "$path" "$content_type" "$bytes"
	if ((send_rc != 0)); then
		echo "FAIL body:      $desc -> curl exit $send_rc status=$send_status"
		failures=$((failures + 1))
		continue
	fi
	if [[ "$want_status" == 200 ]]; then
		want_body="upstream $path port=$want_port bytes=$bytes"
		if [[ "$send_status" != 200 || "$send_body" != "$want_body" ]]; then
			echo "FAIL body:      $desc -> $send_status $send_body"
			failures=$((failures + 1))
		else
			echo "ok   body:      $desc -> 200 port=$want_port bytes=$bytes"
		fi
	else
		records="$(upstream_records "$id")"
		if [[ "$send_status" != "$want_status" ]]; then
			echo "FAIL body:      $desc -> $send_status $send_body"
			failures=$((failures + 1))
		elif grep -qE "bytes=$bytes complete=yes" <<<"$records"; then
			echo "FAIL body:      $desc -> $send_status but upstream received the complete body: $records"
			failures=$((failures + 1))
		else
			echo "ok   body:      $desc -> $send_status, no complete body upstream"
		fi
	fi
done

# ── img.coves.social client IP ──────────────────────────────────────────
# Both clients share Caddy's network namespace. The trusted one sends from a
# Cloudflare address added to that namespace's lo (never a Docker network on a
# Cloudflare subnet: Docker would route the host's real traffic for that range
# into it). The untrusted one sends from 127.0.0.1, so 127.0.0.1 is the peer
# address Caddy sees.
CF_PEER=173.245.48.10
docker pull -q "$CLIENT_IMAGE" >/dev/null
docker run --rm --network "container:$NAME-caddy" --cap-add NET_ADMIN "$CLIENT_IMAGE" \
	ip addr add "$CF_PEER/32" dev lo

# Sends GET https://img.coves.social/img/... from source to source:443 inside
# Caddy's netns, retrying (bounded) until TLS is up; prints the HTTP status.
netns_get() { # id source header...
	local id="$1" source="$2"
	shift 2
	local args=(-sk --max-time 5 --interface "$source"
		--resolve "img.coves.social:443:$source"
		-H "X-Edge-Test-Id: $id" -o /dev/null -w '%{http_code}')
	for header in "$@"; do
		args+=(-H "$header")
	done
	docker run --rm --network "container:$NAME-caddy" "$CLIENT_IMAGE" \
		sh -c 'for _ in $(seq 1 25); do if out="$(curl "$@" "https://img.coves.social/img/edge-client-ip")"; then echo "$out"; exit 0; fi; sleep 0.2; done; exit 1' \
		sh "${args[@]}" || true
}

expect_client_ip() { # label id source want-ip header...
	local label="$1" id="$2" source="$3" want="$4" status records
	shift 4
	status="$(netns_get "$id" "$source" "$@")"
	records="$(upstream_records "$id")"
	if [[ "$status" != 200 ]]; then
		echo "FAIL client-ip: $label -> status ${status:-none}"
		failures=$((failures + 1))
	elif ! grep -qE "port=8080 .* x_real_ip=\[${want//./\\.}\] x_forwarded_for=\[${want//./\\.}\]\$" <<<"$records"; then
		echo "FAIL client-ip: $label -> want X-Real-IP and X-Forwarded-For $want, upstream logged: ${records:-nothing}"
		failures=$((failures + 1))
	else
		echo "ok   client-ip: $label -> $want"
	fi
}

expect_client_ip "B6 trusted peer $CF_PEER with CF-Connecting-IP" "edge-cf-trusted-$$" \
	"$CF_PEER" 203.0.113.7 'CF-Connecting-IP: 203.0.113.7'
expect_client_ip "B7 untrusted peer 127.0.0.1 forging CF-Connecting-IP, X-Real-IP, X-Forwarded-For" \
	"edge-cf-untrusted-$$" 127.0.0.1 127.0.0.1 'CF-Connecting-IP: 203.0.113.7' \
	'X-Real-IP: 198.51.100.9' 'X-Forwarded-For: 198.51.100.9'

# ── plain HTTP on :80 ───────────────────────────────────────────────────
# Every host, configured or not, answers plain HTTP with a 308 to the same
# host and URI over HTTPS, and a pending ACME HTTP-01 challenge is served
# with its key authorization instead of being redirected.
http_get() { # host path -> "status location body"
	curl -s --max-time 10 --noproxy '*' --path-as-is \
		--resolve "$1:$HTTP_PORT:127.0.0.1" \
		-w '%{http_code} %header{location} ' -o "$WORKDIR/http-body" \
		"http://$1:$HTTP_PORT$2" || echo "curl-failed "
	cat "$WORKDIR/http-body" 2>/dev/null || true
}

redirect_path='/some/path?a=1&b=two'
for host in coves.social img.coves.social tdpl.io pds.coves.me coves.me gaming.coves.social unknown.example; do
	result="$(http_get "$host" "$redirect_path")"
	want="308 https://$host$redirect_path "
	if [[ "$result" != "$want"* ]]; then
		echo "FAIL redirect:  GET http://$host$redirect_path -> $result, want $want"
		failures=$((failures + 1))
	else
		echo "ok   redirect:  GET http://$host$redirect_path -> 308 https://$host$redirect_path"
	fi
done

for host in "${ACME_HOSTS[@]}"; do
	challenge_path="/.well-known/acme-challenge/$ACME_TOKEN"
	result="$(http_get "$host" "$challenge_path")"
	want="200  $ACME_TOKEN.keyauth-$host"
	if [[ "$result" != "$want" ]]; then
		echo "FAIL acme:      GET http://$host$challenge_path -> $result, want $want"
		failures=$((failures + 1))
	else
		echo "ok   acme:      GET http://$host$challenge_path -> 200 key authorization"
	fi
	result="$(http_get "$host" "/.well-known/acme-challenge/notPending$$")"
	want="308 https://$host/.well-known/acme-challenge/notPending$$ "
	if [[ "$result" != "$want"* ]]; then
		echo "FAIL acme:      GET http://$host/.well-known/acme-challenge/notPending$$ -> $result, want $want"
		failures=$((failures + 1))
	else
		echo "ok   acme:      unknown token on $host -> 308 redirect"
	fi
done

# ── search query redaction in the Caddy access log ──────────────────────
# Each request carries a unique X-Edge-Test-Id, which the JSON access line
# records under request.headers, so every line maps back to one request.
# Expected URIs are literals. Markers are unique per run.
RUN_TAG="$$-$RANDOM"
LOG_REQUEST_IDS=()
SEARCH_BATCH_IDS=()
declare -A LOG_WANT_URI=()  # id -> exact request.uri expected ("" = no exact check)
declare -A LOG_DESC=()      # id -> human-readable description
declare -A LOG_NO_QUERY=()  # id -> yes when the uri must carry no '?'

log_get() { # id host path-with-query [extra curl args...]
	local status
	status="$(curl -sk --max-time 10 --noproxy '*' --path-as-is \
		--resolve "$2:$PORT:127.0.0.1" -H "X-Edge-Test-Id: $1" "${@:4}" \
		-o /dev/null -w '%{http_code}' "https://$2:$PORT$3")" || status="curl-failed"
	LOG_REQUEST_IDS+=("$1")
	LOG_DESC[$1]="GET https://$2$3 (status $status)"
}

log_get_http() { # id host path-with-query
	local status
	status="$(curl -s --max-time 10 --noproxy '*' --path-as-is \
		--resolve "$2:$HTTP_PORT:127.0.0.1" -H "X-Edge-Test-Id: $1" \
		-o /dev/null -w '%{http_code}' "http://$2:$HTTP_PORT$3")" || status="curl-failed"
	LOG_REQUEST_IDS+=("$1")
	LOG_DESC[$1]="GET http://$2$3 (status $status)"
}
declare -A LOG_WANT_NONE=() # id -> yes when the request must have no access line
declare -A LOG_WANT_REFERER=() # id -> exact request.headers.Referer expected

SEARCH_PATHS=(
	/xrpc/social.coves.community.search
	/xrpc/social.coves.feed.searchPosts
	/xrpc/social.coves.feed.searchComments
	/xrpc/social.coves.actor.searchActors
	/xrpc/social.coves.actor.searchActorsTypeahead
)
SEARCH_MARKERS=()

# B1: every search path on coves.social, query and cursor markers.
search_number=0
for search_path in "${SEARCH_PATHS[@]}"; do
	search_number=$((search_number + 1))
	id="edge-log-b1-$search_number-$RUN_TAG"
	q_marker="srchq${search_number}x$RUN_TAG"
	cursor_marker="srchcur${search_number}x$RUN_TAG"
	SEARCH_MARKERS+=("$q_marker" "$cursor_marker")
	log_get "$id" coves.social "$search_path?q=$q_marker&cursor=$cursor_marker&limit=5"
	LOG_WANT_URI[$id]="$search_path"
	LOG_NO_QUERY[$id]=yes
	SEARCH_BATCH_IDS+=("$id")
done

# B2: percent-encoded marker (RLO + space) and a repeated q.
encoded_marker="srchenc$RUN_TAG"
id="edge-log-b2-encoded-$RUN_TAG"
log_get "$id" coves.social "/xrpc/social.coves.feed.searchPosts?q=%E2%80%AE$encoded_marker%20term&limit=5"
LOG_WANT_URI[$id]=/xrpc/social.coves.feed.searchPosts
LOG_NO_QUERY[$id]=yes
SEARCH_BATCH_IDS+=("$id")
SEARCH_MARKERS+=("$encoded_marker")
repeat_first="srchrepa$RUN_TAG"
repeat_second="srchrepb$RUN_TAG"
id="edge-log-b2-repeated-$RUN_TAG"
log_get "$id" coves.social "/xrpc/social.coves.actor.searchActors?q=$repeat_first&q=$repeat_second"
LOG_WANT_URI[$id]=/xrpc/social.coves.actor.searchActors
LOG_NO_QUERY[$id]=yes
SEARCH_BATCH_IDS+=("$id")
SEARCH_MARKERS+=("$repeat_first" "$repeat_second")

# B3: the other three site blocks with a log block.
for host in img.coves.social tdpl.io pds.coves.me; do
	host_marker="srchhost${host%%.*}x$RUN_TAG"
	id="edge-log-b3-${host%%.*}-$RUN_TAG"
	log_get "$id" "$host" "/xrpc/social.coves.feed.searchPosts?q=$host_marker&limit=5"
	LOG_WANT_URI[$id]=""
	LOG_NO_QUERY[$id]=yes
	SEARCH_BATCH_IDS+=("$id")
	SEARCH_MARKERS+=("$host_marker")
done

# B4 guard: a non-search route and a path that only starts with a search
# path keep their full URI.
guard_profile_marker="guardprof$RUN_TAG"
guard_prefix_marker="guardpref$RUN_TAG"
id="edge-log-b4-profile-$RUN_TAG"
log_get "$id" coves.social "/xrpc/social.coves.actor.getProfile?actor=$guard_profile_marker"
LOG_WANT_URI[$id]="/xrpc/social.coves.actor.getProfile?actor=$guard_profile_marker"
id="edge-log-b4-prefix-$RUN_TAG"
log_get "$id" coves.social "/xrpc/social.coves.feed.searchPostsX?q=$guard_prefix_marker"
LOG_WANT_URI[$id]="/xrpc/social.coves.feed.searchPostsX?q=$guard_prefix_marker"

# B8: the browser's same-origin proxy path for a search (the frontend stub on
# port 3000 answers it) logs the bare path; a non-search proxy path keeps its
# query.
proxy_marker="srchproxy$RUN_TAG"
id="edge-log-b8-proxy-search-$RUN_TAG"
log_get "$id" coves.social "/api/proxy/xrpc/social.coves.community.search?q=$proxy_marker&limit=5"
LOG_WANT_URI[$id]=/api/proxy/xrpc/social.coves.community.search
LOG_NO_QUERY[$id]=yes
SEARCH_BATCH_IDS+=("$id")
SEARCH_MARKERS+=("$proxy_marker")
guard_proxy_marker="guardproxy$RUN_TAG"
id="edge-log-b8-proxy-guard-$RUN_TAG"
log_get "$id" coves.social "/api/proxy/xrpc/social.coves.actor.getProfile?actor=$guard_proxy_marker"
LOG_WANT_URI[$id]="/api/proxy/xrpc/social.coves.actor.getProfile?actor=$guard_proxy_marker"

# B9: suffixes that leave the route a search route (trailing slash, an
# encoded slash, a ;param) and the case, doubled-slash and dot-segment forms
# all log the path without the query.
suffix_number=0
for suffix_path in \
	/xrpc/social.coves.feed.searchPosts/ \
	/xrpc/social.coves.feed.searchPosts%2F \
	"/xrpc/social.coves.feed.searchPosts;x" \
	"/xrpc/social.coves.actor.searchActors;x/y" \
	/api/proxy/xrpc/social.coves.community.search/ \
	/XRPC/social.coves.feed.SEARCHPOSTS \
	//xrpc//social.coves.feed.searchComments \
	/x/../xrpc/social.coves.actor.searchActorsTypeahead; do
	suffix_number=$((suffix_number + 1))
	suffix_marker="srchsuffix${suffix_number}x$RUN_TAG"
	id="edge-log-b9-$suffix_number-$RUN_TAG"
	log_get "$id" coves.social "$suffix_path?q=$suffix_marker&limit=5"
	LOG_WANT_URI[$id]="$suffix_path"
	LOG_NO_QUERY[$id]=yes
	SEARCH_BATCH_IDS+=("$id")
	SEARCH_MARKERS+=("$suffix_marker")
done

# B10: plain HTTP on :80 (the redirect) logs exactly like HTTPS: a search
# path once, without its query (the Location header included); any other
# path once, in full; community subdomains not at all.
for host in coves.social img.coves.social tdpl.io pds.coves.me coves.me; do
	http_marker="srchhttp${host//./-}x$RUN_TAG"
	id="edge-log-b10-${host//./-}-$RUN_TAG"
	log_get_http "$id" "$host" "/xrpc/social.coves.feed.searchPosts?q=$http_marker&limit=5"
	LOG_WANT_URI[$id]=/xrpc/social.coves.feed.searchPosts
	LOG_NO_QUERY[$id]=yes
	SEARCH_BATCH_IDS+=("$id")
	SEARCH_MARKERS+=("$http_marker")
done
http_guard_marker="guardhttp$RUN_TAG"
id="edge-log-b10-guard-$RUN_TAG"
log_get_http "$id" pds.coves.me "/xrpc/social.coves.actor.getProfile?actor=$http_guard_marker"
LOG_WANT_URI[$id]="/xrpc/social.coves.actor.getProfile?actor=$http_guard_marker"
id="edge-log-b10-community-$RUN_TAG"
log_get_http "$id" gaming.coves.social "/xrpc/social.coves.actor.getProfile?actor=$http_guard_marker"
LOG_WANT_NONE[$id]=yes

# B11: a page URL with a search query in it reaches the log as the Referer of
# every same-origin request the page makes (Referrer-Policy is
# strict-origin-when-cross-origin), so the Referer loses its query on a search
# path and on any other path, and keeps its path.
referer_search_marker="srchrefs$RUN_TAG"
id="edge-log-b11-referer-search-$RUN_TAG"
log_get "$id" coves.social "/api/proxy/xrpc/social.coves.community.search?q=$referer_search_marker" \
	-H "Referer: https://coves.social/explore/communities?q=$referer_search_marker"
LOG_WANT_URI[$id]=/api/proxy/xrpc/social.coves.community.search
LOG_NO_QUERY[$id]=yes
LOG_WANT_REFERER[$id]=https://coves.social/explore/communities
SEARCH_BATCH_IDS+=("$id")
SEARCH_MARKERS+=("$referer_search_marker")
referer_other_marker="srchrefo$RUN_TAG"
id="edge-log-b11-referer-other-$RUN_TAG"
log_get "$id" coves.social "/_app/immutable/entry/start.js" \
	-H "Referer: https://coves.social/search?q=$referer_other_marker&cursor=x"
LOG_WANT_URI[$id]=/_app/immutable/entry/start.js
LOG_WANT_REFERER[$id]=https://coves.social/search
SEARCH_BATCH_IDS+=("$id")
SEARCH_MARKERS+=("$referer_other_marker")

# B12: Saved, bookmark, Space callback and OAuth callback requests, directly,
# through /api/proxy/ and in normalized forms, log once without the query;
# near misses keep their full URI.
declare -A LOG_WANT_LOCATION=() # id -> exact resp_headers.Location expected
private_number=0
for private_path in \
	/xrpc/social.coves.actor.getSaved \
	/api/proxy/xrpc/social.coves.actor.getSaved \
	/xrpc/social.coves.feed.bookmark.create \
	/api/proxy/xrpc/social.coves.feed.bookmark.create \
	/xrpc/social.coves.feed.bookmark.delete \
	/api/proxy/xrpc/social.coves.feed.bookmark.delete \
	/xrpc/com.atproto.space.confirmRegistration \
	/api/proxy/xrpc/com.atproto.space.confirmRegistration \
	/xrpc/com.atproto.space.notifySpaceUpdate \
	/api/proxy/xrpc/com.atproto.space.notifySpaceUpdate \
	/oauth/callback \
	/oauth/authorize \
	/oauth/authorize/retention \
	/oauth/authorize/redeem \
	/oauth/authorize/disconnect \
	/oauth/authorize/unknown \
	/api/proxy/oauth/authorize/cancel \
	/xrpc/social.coves.actor.getSaved/ \
	/xrpc/social.coves.actor.getSaved%2F \
	"/xrpc/social.coves.feed.bookmark.delete;x" \
	/XRPC/SOCIAL.COVES.ACTOR.GETSAVED \
	/xrpc/social.coves.actor.get%53aved \
	//xrpc//com.atproto.space.notifySpaceUpdate \
	/api/proxy/x/../xrpc/social.coves.actor.getSaved \
	"/oauth/callback;x" \
	/x/../oauth/callback; do
	private_number=$((private_number + 1))
	private_marker="prvq${private_number}x$RUN_TAG"
	id="edge-log-b12-$private_number-$RUN_TAG"
	log_get "$id" coves.social "$private_path?cursor=$private_marker&token=$private_marker&code=$private_marker&state=st"
	LOG_WANT_URI[$id]="$private_path"
	LOG_NO_QUERY[$id]=yes
	SEARCH_BATCH_IDS+=("$id")
	SEARCH_MARKERS+=("$private_marker")
done
private_guard_marker="guardprv$RUN_TAG"
guard_number=0
for guard_path in /xrpc/social.coves.actor.getSavedX /oauth/callbackX /oauth/authorizeX; do
	guard_number=$((guard_number + 1))
	id="edge-log-b12-guard-$guard_number-$RUN_TAG"
	log_get "$id" coves.social "$guard_path?cursor=$private_guard_marker"
	LOG_WANT_URI[$id]="$guard_path?cursor=$private_guard_marker"
done

# B13: the plain-HTTP OAuth callback redirect keeps its whole query in the
# real Location, while the log drops it from request.uri and Location; a
# callback Referer on an asset request loses its query in the ordinary log.
callback_code="prvcode$RUN_TAG"
callback_state="prvstate$RUN_TAG"
callback_uri="/oauth/callback?code=$callback_code&state=$callback_state"
id="edge-log-b13-redirect-$RUN_TAG"
result="$(curl -s --max-time 10 --noproxy '*' --path-as-is \
	--resolve "coves.social:$HTTP_PORT:127.0.0.1" -H "X-Edge-Test-Id: $id" \
	-o /dev/null -w '%{http_code} %header{location}' "http://coves.social:$HTTP_PORT$callback_uri")" ||
	result="curl-failed"
if [[ "$result" != "308 https://coves.social$callback_uri" ]]; then
	echo "FAIL redirect:  GET http://coves.social$callback_uri -> $result, want 308 https://coves.social$callback_uri"
	failures=$((failures + 1))
else
	echo "ok   redirect:  GET http://coves.social/oauth/callback -> 308 with its query"
fi
LOG_REQUEST_IDS+=("$id")
LOG_DESC[$id]="GET http://coves.social$callback_uri (status ${result%% *})"
LOG_WANT_URI[$id]=/oauth/callback
LOG_NO_QUERY[$id]=yes
LOG_WANT_LOCATION[$id]=https://coves.social/oauth/callback
SEARCH_BATCH_IDS+=("$id")
SEARCH_MARKERS+=("$callback_code" "$callback_state")
callback_referer_marker="prvref$RUN_TAG"
id="edge-log-b13-referer-$RUN_TAG"
log_get "$id" coves.social "/_app/immutable/entry/start.js" \
	-H "Referer: https://coves.social/oauth/callback?code=$callback_referer_marker&state=st"
LOG_WANT_URI[$id]=/_app/immutable/entry/start.js
LOG_WANT_REFERER[$id]=https://coves.social/oauth/callback
SEARCH_MARKERS+=("$callback_referer_marker")

# B14: the AppView's callback redirect carries the saves outcome in the
# Location fragment. Neither the private return path nor the outcome may log.
fragment_number=0
for return_path in /saved "/c/test/post/prvpath$RUN_TAG?sort=prvretq$RUN_TAG"; do
	fragment_number=$((fragment_number + 1))
	fragment_marker="prvfrag${fragment_number}x$RUN_TAG"
	location="$return_path#saves_authorization=$fragment_marker&code=$fragment_marker"
	id="edge-log-b14-$fragment_number-$RUN_TAG"
	log_get "$id" coves.social "/oauth/callback?code=cbcode$RUN_TAG&state=st" \
		-G --data-urlencode "edge_location=$location"
	if [[ "${LOG_DESC[$id]}" != *"(status 302)" ]]; then
		echo "FAIL redirect:  ${LOG_DESC[$id]}, want 302"
		failures=$((failures + 1))
	fi
	LOG_WANT_URI[$id]=/oauth/callback
	LOG_WANT_LOCATION[$id]=""
	SEARCH_MARKERS+=("$fragment_marker")
done
SEARCH_MARKERS+=("prvpath$RUN_TAG" "prvretq$RUN_TAG" "cbcode$RUN_TAG")

# The hosted PDS redirects with the code before the AppView callback.
id="edge-log-pds-redirect-$RUN_TAG"
log_get_http "$id" pds.coves.me "/oauth/authorize/redirect?code=pdscode$RUN_TAG&state=pdsstate$RUN_TAG"
LOG_WANT_URI[$id]=/oauth/authorize/redirect
LOG_WANT_LOCATION[$id]=https://pds.coves.me/oauth/authorize/redirect
SEARCH_MARKERS+=("pdscode$RUN_TAG" "pdsstate$RUN_TAG")

# Hosted PDS Space reads must not log the space URI, record key or cursor.
for space_method in getSpace getDelegationToken getRecord listRecords getRepo listSpaces getLatestCommit; do
	space_path="/xrpc/com.atproto.space.$space_method"
	space_marker="pds$space_method$RUN_TAG"
	id="edge-log-pds-$space_method-$RUN_TAG"
	log_get "$id" pds.coves.me "$space_path?space=$space_marker&rkey=$space_marker&cursor=$space_marker" \
		-H "Signature: $space_marker" -H "Signature-Input: $space_marker" -H "DPoP: $space_marker"
	LOG_WANT_URI[$id]="$space_path"
	SEARCH_MARKERS+=("$space_marker")
done

csrf_post() {
	local id="edge-log-csrf-$1-$RUN_TAG"
	log_get "$id" coves.social "/oauth/authorize/cancel?subject=private-$id" -X POST -H "X-CSRF-Token: secret-$id"
	LOG_DESC[$id]="${LOG_DESC[$id]/#GET/POST}"
	LOG_WANT_URI[$id]=/oauth/authorize/cancel
	SEARCH_MARKERS+=("secret-$id" "private-$id")
	if [[ "${LOG_DESC[$id]}" != *"(status $1)" ]] ||
		[[ "$1" == 200 && "$(upstream_records "$id")" != *"csrf_match=True"* ]]; then
		echo "FAIL csrf: ${LOG_DESC[$id]}, expected $1 and header forwarded when available"
		failures=$((failures + 1))
	fi
}
csrf_post 200

# An upstream outage also emits a separate HTTP error record. Include it
# in the all-output marker scan below, not just the access-line checks.
docker stop -t 1 "$NAME-upstream" >/dev/null
csrf_post 502
id="edge-log-outage-$RUN_TAG"
log_get "$id" coves.social "/api/proxy/xrpc/social.coves.actor.getSaved?cursor=outcursor$RUN_TAG" \
	-H "X-CSRF-Token: outcsrf$RUN_TAG" \
	-H "Referer: https://coves.social/oauth/callback?code=outref$RUN_TAG"
if [[ "${LOG_DESC[$id]}" != *"(status 502)" ]]; then
	echo "FAIL outage: ${LOG_DESC[$id]}, want 502"
	failures=$((failures + 1))
fi
LOG_WANT_URI[$id]=/api/proxy/xrpc/social.coves.actor.getSaved
LOG_WANT_REFERER[$id]=https://coves.social/oauth/callback
SEARCH_MARKERS+=("outcursor$RUN_TAG" "outref$RUN_TAG" "outcsrf$RUN_TAG")

# Access lines (msg "handled request") for one id, from a log snapshot file.
access_lines_for() { # snapshot id
	jq -cR --arg id "$2" 'fromjson? | select(type == "object" and .msg == "handled request")
		| select((.request.headers["X-Edge-Test-Id"] // []) | index($id))' "$1"
}

# Poll (bounded) until every request has at least one access line, then take
# the final snapshot that every check below reads.
LOG_SNAPSHOT="$WORKDIR/caddy-log-snapshot"
for _ in $(seq 1 50); do
	docker logs "$NAME-caddy" >"$LOG_SNAPSHOT" 2>&1
	missing=0
	for id in "${LOG_REQUEST_IDS[@]}"; do
		[[ "${LOG_WANT_NONE[$id]:-}" == yes ]] && continue
		if [[ -z "$(access_lines_for "$LOG_SNAPSHOT" "$id")" ]]; then
			missing=$((missing + 1))
		fi
	done
	((missing == 0)) && break
	sleep 0.2
done
docker logs "$NAME-caddy" >"$LOG_SNAPSHOT" 2>&1

if ! jq -eR --arg id "edge-log-csrf-502-$RUN_TAG" 'fromjson? | select(.logger == "http.log.error.search" and .status == 502)
	| select((.request.headers["X-Edge-Test-Id"] // []) | index($id))' "$LOG_SNAPSHOT" >/dev/null; then
	echo "FAIL csrf: missing proxy error log for failed POST"
	failures=$((failures + 1))
fi

# Every string value in every JSON log line, JSON-decoded, one per line.
LOG_DECODED="$WORKDIR/caddy-log-decoded"
jq -rR 'fromjson? | [.. | strings] | .[]' "$LOG_SNAPSHOT" >"$LOG_DECODED"

# B5 + per-request uri checks.
for id in "${LOG_REQUEST_IDS[@]}"; do
	lines="$(access_lines_for "$LOG_SNAPSHOT" "$id")"
	count=0
	[[ -n "$lines" ]] && count="$(wc -l <<<"$lines")"
	desc="${LOG_DESC[$id]}"
	if [[ "${LOG_WANT_NONE[$id]:-}" == yes ]]; then
		if ((count != 0)); then
			echo "FAIL log-count: $desc -> $count access lines, want none"
			failures=$((failures + 1))
		else
			echo "ok   log-count: $desc -> no access line"
		fi
		continue
	fi
	if ((count != 1)); then
		echo "FAIL log-count: $desc -> $count access lines, want exactly 1"
		failures=$((failures + 1))
		continue
	fi
	echo "ok   log-count: $desc -> 1 access line"
	uri="$(jq -r '.request.uri' <<<"$lines")"
	want="${LOG_WANT_URI[$id]}"
	if [[ -n "$want" && "$uri" != "$want" ]]; then
		echo "FAIL log-uri:   $desc -> request.uri $uri, want $want"
		failures=$((failures + 1))
	elif [[ "${LOG_NO_QUERY[$id]:-}" == yes && "$uri" == *"?"* ]]; then
		echo "FAIL log-uri:   $desc -> request.uri $uri still has a query string"
		failures=$((failures + 1))
	else
		echo "ok   log-uri:   $desc -> request.uri $uri"
	fi
	want_location="${LOG_WANT_LOCATION[$id]:-}"
	if [[ -v LOG_WANT_LOCATION[$id] ]]; then
		location="$(jq -r '(.resp_headers.Location // []) | join(",")' <<<"$lines")"
		if [[ "$location" != "$want_location" ]]; then
			echo "FAIL log-loc:   $desc -> Location $location, want $want_location"
			failures=$((failures + 1))
		else
			echo "ok   log-loc:   $desc -> Location $location"
		fi
	fi
	want_referer="${LOG_WANT_REFERER[$id]:-}"
	if [[ -n "$want_referer" ]]; then
		referer="$(jq -r '(.request.headers.Referer // []) | join(",")' <<<"$lines")"
		if [[ "$referer" != "$want_referer" ]]; then
			echo "FAIL log-ref:   $desc -> Referer $referer, want $want_referer"
			failures=$((failures + 1))
		else
			echo "ok   log-ref:   $desc -> Referer $referer"
		fi
	fi
done

# No search marker anywhere in the Caddy output (stdout and stderr), raw or
# JSON-decoded. Markers are ASCII, so this also covers the percent-decoded
# form; the decoded RLO form is checked explicitly too.
for marker in "${SEARCH_MARKERS[@]}"; do
	if grep -qF "$marker" "$LOG_SNAPSHOT" || grep -qF "$marker" "$LOG_DECODED"; then
		leak="$(grep -F "$marker" "$LOG_SNAPSHOT" | head -1 |
			jq -rR 'fromjson? | .request.uri // .msg // empty' || true)"
		echo "FAIL log-leak:  search marker $marker appears in the Caddy log (${leak:-non-JSON line})"
		failures=$((failures + 1))
	else
		echo "ok   log-leak:  search marker $marker absent from the Caddy log"
	fi
done
decoded_encoded=$'‮'"$encoded_marker term"
if grep -qF "$decoded_encoded" "$LOG_DECODED" || grep -qF "%E2%80%AE$encoded_marker" "$LOG_SNAPSHOT"; then
	echo "FAIL log-leak:  encoded search query (raw or decoded) appears in the Caddy log"
	failures=$((failures + 1))
else
	echo "ok   log-leak:  encoded search query absent raw and decoded"
fi

# No access line of the search batch carries a literal q=.
for id in "${SEARCH_BATCH_IDS[@]}"; do
	lines="$(access_lines_for "$LOG_SNAPSHOT" "$id")"
	if grep -qF 'q=' <<<"$lines"; then
		echo "FAIL log-leak:  ${LOG_DESC[$id]} -> access line contains q="
		failures=$((failures + 1))
	fi
done

if ((failures > 0)); then
	echo "$failures check(s) failed"
	exit 1
fi
echo "all checks passed"
