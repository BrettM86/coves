# Production deploy

The production host runs several Compose projects. This repo's `docker-compose.prod.yml` in `/opt/coves` runs Postgres, the AppView, the PDS and Caddy. Each aggregator under `aggregators/` is its own project from the same checkout. The SvelteKit frontend runs as its own project from `/opt/coves-frontend`, and Tidepool from its own checkout. The `Caddyfile` at this repo's root is the production edge config for every hostname.

## Topology

For private bookmarks, use the [Spaces overlay and cutover procedure](../docker/jetstream-spaces/README.md). Once selected, use `docker compose` without `-f` for AppView operations. A base-only command would bypass its shared network. The two Space notification POSTs go to the callback proxy before the general `/xrpc/*` route.

The frontend and Tidepool join `coves-prod-network`, which this repo declares and their compose files mark `external`. Caddy addresses the frontend by container name, `coves-prod-frontend:3000`, never by the `frontend` service alias: aliases are not unique across Compose projects on one network. The frontend's server side reaches the AppView at `http://appview:8080` over the same network.

The frontend container publishes no port. Its `ADDRESS_HEADER=x-real-ip` makes adapter-node trust `X-Real-IP` from any peer, and Caddy overwrites that header on every frontend route (`header_up X-Real-IP {remote_host}`), so a client-supplied value never reaches it. The frontend stamps that address on its `/api/proxy` and `/api/me` calls to the AppView, so the AppView's rate limits key on the real user. The trust boundary is membership of `coves-prod-network`: any container on it (appview, pds, postgres, tidepool) could dial `:3000` and assert any address. That is accepted, not enforced. Never publish the frontend port and never join an untrusted container to that network.

## coves.social routing

The `coves.social` site block is an explicit allowlist for the AppView plus a frontend catch-all. The `@appview` matcher names every Go route meant to be reachable there: `/xrpc/*`, `/oauth/*`, the OAuth metadata and key files, `/api/me`, Go-served static and policy pages, and `/health*`. Everything else goes to the frontend.

A new non-XRPC Go route must be added to `@appview`, or the frontend answers it with its 404 page. `internal/api/routes/caddy_allowlist_test.go` (T0, runs in `make test`) walks the real router against the matcher in both directions and fails on drift. Keep `@appview` on one `path` line, because the test parses the block literally, and keep its paths disjoint from every other `handle` in the block: Caddy gives a multi-path named matcher its precedence from position only.

`/api/me` belongs to the AppView. Every other `/api/*` (`/api/auth/*`, `/api/proxy/*`) belongs to the frontend. A future Go `/api/*` route must join `@appview`, and a frontend `/api/me` would be shadowed.

Other rules in the block:

- The apex `/` splits on `Accept`. A request asking for `activity+json` or `ld+json`, or sending no `Accept` header at all, goes to Tidepool's instance actor, which must answer peers that send no `Accept`. Everything else, including `Accept: */*`, goes to the frontend. A bare `curl https://coves.social/` therefore returns the HTML home page; `curl -H 'Accept: application/activity+json' https://coves.social/` returns the actor JSON.
- `/img/*` on `coves.social` is a 301 to `img.coves.social`. The AppView serves the image proxy on any host, and only the media hostname passes through the scanning edge.
- `/.well-known/*` is served from `./static` by Caddy and shadows the AppView's own handlers. WebFinger, NodeInfo and `/ap/*` go to Tidepool.
- The frontend catch-all caps request bodies at 1 MB, because the frontend's `/api/proxy` buffers bodies in memory. The four POST routes that carry images (`uploadImage`, `updateProfile`, `community.create`, `community.update`) get 10,500,000 bytes, equal to the frontend's `BODY_SIZE_LIMIT`; change both together. The route list appears twice in the Caddyfile (`@image_body` and its negation in `@default_body`), and `scripts/caddy-edge-test.sh` checks each route.
- The frontend upstream has no active health check on purpose. There is one upstream and nothing to fail over to, so a single slow probe would take the site down.

## Content-Security-Policy

The AppView's fallback CSP is set-if-absent inside the `@appview` handle only. `@frontend_static` (build assets, service worker, files from the frontend's `static/`) gets a minimal fallback because adapter-node serves those before the app's hooks run. Page responses get no Caddy CSP: the frontend emits its own nonce'd policy, and a missing one must stay visibly missing. The check after any routing change:

```sh
curl -sI -H 'Accept: text/html' https://coves.social/ | grep -io "'nonce-[^']*'"
```

The `Accept: text/html` header keeps the check explicit; curl's default `*/*` also reaches the frontend. Only an `activity+json` or `ld+json` Accept, or no Accept header at all (`-H 'Accept:'`), reaches Tidepool.

## Frontend environment contract

The authoritative reference is `coves-frontend/docs/ENVIRONMENT.md`. These values in the frontend's `.env.prod` must agree with this stack:

| Frontend variable | Value | Must match |
|---|---|---|
| `PUBLIC_INSTANCE_URL`, `ORIGIN` | `https://coves.social` | `APPVIEW_PUBLIC_URL` in `docker-compose.prod.yml` |
| `PUBLIC_INTERNAL_INSTANCE` | `http://appview:8080` | the `appview` service name and its `PORT` |
| `ALLOW_HTTP_INTERNAL_INSTANCE` | `true` | required by the `http://` upstream; without it the frontend proxy returns 400 |
| `ADDRESS_HEADER` | `x-real-ip` | `header_up X-Real-IP` on the frontend routes |
| `BODY_SIZE_LIMIT` | `10500000` | `max_size` of `@image_body` in the `Caddyfile` |
| `CSP_VIDEO_ORIGINS` | `https://pds.coves.me https://coves.me https://tdpl.io` | `media-src` in the `@appview` fallback CSP |

## Compose and Caddy changes

Deploy with Compose directly from `/opt/coves`. Compose reads `/opt/coves/.env` (not in the repository) for `${VAR}` interpolation, and a value there overrides the `${VAR:-default}` defaults in the compose file. After bumping a pin in the compose file, check that `.env` does not still set the variable, or the bump does nothing. The server identity variables were renamed: `SERVER_HANDLE`, `SERVER_REPO_PASSWORD`, `SERVER_DID`, `SERVER_DOMAIN` and `SERVER_ATPROTO_PUBLIC_KEY` replace `PDS_INSTANCE_HANDLE`, `PDS_INSTANCE_PASSWORD`, `INSTANCE_DID`, `INSTANCE_DOMAIN` and `INSTANCE_ATPROTO_PUBLIC_KEY`. The old names still work as a deprecated fallback. An old name set alone logs a warning naming it and its replacement; an old name set to the same value as its replacement is silent; an old name with a different value logs a warning and is ignored. The `INSTANCE_*` and `PDS_INSTANCE_*` lines in `docker-compose.prod.yml` exist only so a rollback to a pre-rename image still works, and can be dropped once that rollback is no longer needed. Do not shell-source `.env`: some values (for example `OTEL_EXPORTER_OTLP_HEADERS`) are unquoted and contain spaces, which Compose accepts and bash does not.

To deploy the AppView, run the deploy script from the checkout after pulling:

```sh
cd /opt/coves
./scripts/deploy-appview.sh
```

It builds `coves/appview:<short commit>`, records `VERSION=<short commit>` in `/opt/coves/.env`, recreates only the `appview` container with `--no-deps`, and waits for it to report healthy on that image. The image line in `docker-compose.prod.yml` is `coves/appview:${VERSION:?}` with no default, and `.env` is where Compose finds the value, so every later Compose command in this project (an `up` after an env edit, a Caddy recreate) resolves to the image that is deployed. Do not export `VERSION` by hand and do not keep a `coves/appview:latest` tag on the host: a floating fallback tag lets a bare `up` start an old image against the live database.

Setup and deploy both use `bash scripts/build-appview.sh`. It builds a temporary archive of the committed `HEAD` tree, stamps the full commit ID in `org.opencontainers.image.revision`, and prints the short tag. Commit source changes first: staged, unstaged and untracked edits are not build inputs. Compose still reads runtime settings and mounts from the production checkout. It cannot build or pull AppView on `up`; if the local image is missing, deploy again. After first setup, put the printed `VERSION` in `.env` before running Compose manually.

The first run of the script on a host replaces an existing `VERSION=latest` line; after it, remove the floating tag with `docker image rm coves/appview:latest` (the guard accepts any non-empty value, `latest` included, so the tag must not exist).

To go back to an image that is still on the host, run `./scripts/deploy-appview.sh --rollback <tag>`; it records that tag in `.env` the same way.

The AppView also refuses to start when the database has an applied migration newer than any migration in its image. A rollback across a migration therefore needs `DATABASE_SCHEMA_ACCEPT_NEWER=<database schema version>` in `.env` (the refusal in `docker logs coves-prod-appview` names the number). Only that exact number is accepted. Remove the line once the image and the database match again. Only use it when the newer migrations are additive and carry no removal, erasure, moderation or visibility state, because the older code ignores what they added. Images built before this check existed (before 2026-12-14) start against any schema without refusing and ignore the variable, so establish compatibility yourself before rolling back to one of those.

Until the Caddy `rate_limit` block (below, under PDS email) has shipped, a `git pull` that brings it in must be followed by its Caddy rebuild and recreate in the same session, even for an AppView-only deploy.

The AppView applies pending migrations at startup. Always name the service and pass `--no-deps`. Plain `up -d` recreates every service whose config changed, and without `--no-deps` Compose also recreates any dependency whose config changed; Caddy depends on the AppView and the PDS, so a Caddy deploy after an image pin bump once restarted the database and PDS as a side effect.

Caddy mounts the `Caddyfile` as a single-file bind mount. `git pull` replaces the file with a new inode and the running container keeps reading the old one, so a Caddyfile change needs the container recreated, not reloaded. Validate first in a fresh container, because validating inside the running one reads the stale file:

```sh
cd /opt/coves
docker compose -f docker-compose.prod.yml run --rm --no-deps caddy caddy validate --config /etc/caddy/Caddyfile
docker compose -f docker-compose.prod.yml up -d --no-deps --force-recreate caddy
```

Then confirm the host and container inodes match (`stat -c %i Caddyfile` against `docker exec coves-prod-caddy stat -c %i /etc/caddy/Caddyfile`) and run the CSP check above. Recreation drops every hostname this Caddy terminates for a few seconds: `coves.social`, the PDS hostnames, `img.coves.social`, `tdpl.io` and the handle wildcards (`*.coves.social`, `*.tdpl.io`).

After a routing or Caddy change, these must each return 200. The first three are served by the AppView, `/healthz` by the frontend. Then do a browser login round trip (login, feed, logout).

```sh
for path in /oauth-client-metadata.json /xrpc/_health /safety/child-safety /healthz; do
  curl -sS -o /dev/null -w "%{http_code} $path\n" "https://coves.social$path"
done
```

To roll back a Caddyfile change, find its commit with `git log --oneline -1 -- Caddyfile`, run `git checkout <sha>^ -- Caddyfile`, validate, and force-recreate Caddy as above. That leaves `/opt/coves` dirty; before the next deploy, either `git checkout -- Caddyfile` or land a revert commit.

## AppView sign-up email

The sign-up form's 6-digit code is sent by the AppView itself, not the PDS. Set `APPVIEW_EMAIL_SMTP_URL` (for example `smtp://USERNAME:PASSWORD@smtp.atmos.email:587?requireTLS=true`; `requireTLS=true` refuses to send without STARTTLS) and `APPVIEW_EMAIL_FROM_ADDRESS` together in `/opt/coves/.env`; exactly one set fails startup. Each sent code counts against `APPVIEW_EMAIL_DAILY_BUDGET`. With the SMTP pair unset, the budget unset or spent, or the relay refusing for quota or unreachable, sign-up continues with email verification skipped. Keyed hashes of the address and code use `CURSOR_SECRET`. The URL holds the relay password and is never logged.

## PDS email, rate limits and PDS URLs

Enable SMTP only after both the Caddy limit on the PDS's hosted sign-in and forgot-password submissions is deployed and probed, and `PDS_RATE_LIMITS_ENABLED=true` is set. The XRPC routes `com.atproto.server.requestPasswordReset` (which sends the same email) and `resetPassword` are limited only by the PDS limits, so with SMTP on and those limits off they are open to unlimited requests. The sign-in page posts to `/@atproto/oauth-provider/~api/sign-in`, `/reset-password-request` and `/reset-password-confirm`; neither the provider nor `PDS_RATE_LIMITS_ENABLED` (XRPC only) limits them, and with SMTP on the forgot-password request sends an email. The `rate_limit` block in the `pds.coves.me, coves.me` site allows 10 POSTs per minute per client address on each path and answers 429 past that. It needs the Caddy image built with `mholt/caddy-ratelimit` (`docker/caddy/Dockerfile`), so the first deploy of that block rebuilds the image (the tag is the `CADDY_VERSION` default in `docker-compose.prod.yml`; if `/opt/coves/.env` sets `CADDY_VERSION`, update or remove it) and recreates the container (a reload would also miss the new Caddyfile inode, see above).

The image Caddy runs before this change cannot parse `rate_limit`. The running container keeps the old Caddyfile inode, so nothing breaks at once, but the next container start (the monthly reboot timer, a crash restart, `docker restart`) reads the new file, fails on `unrecognized directive: rate_limit`, and Caddy crash-loops, taking down every hostname it terminates. So the first `git pull` that brings in this Caddyfile must be followed in the same session by these three commands, whatever service is being deployed:

```sh
cd /opt/coves
docker compose -f docker-compose.prod.yml build caddy
docker compose -f docker-compose.prod.yml run --rm --no-deps caddy caddy validate --config /etc/caddy/Caddyfile
docker compose -f docker-compose.prod.yml up -d --no-deps --force-recreate caddy
```

Then confirm the inodes match, check that the plugin is loaded (`docker exec coves-prod-caddy caddy list-modules | grep rate_limit` prints `http.handlers.rate_limit`), run the curl routing checks above, and probe each limited path. Do the browser login round trip after the probe, or wait a minute after any browser sign-in from the same address: that sign-in counts against the probe's first host. Probe each limited path from one address: of 12 POSTs in a row, the first 10 get the PDS's own 4xx answer (the probe carries no CSRF token or session) and the last 2 must get 429. Both hostnames share one count per path, so the loop waits a minute between hosts:

```sh
for host in pds.coves.me coves.me; do
  for path in sign-in reset-password-request reset-password-confirm; do
    for i in $(seq 1 12); do
      curl -sS -o /dev/null -w "%{http_code} " -X POST -H 'Content-Type: application/json' -d '{}' \
        "https://$host/@atproto/oauth-provider/~api/$path"
    done
    echo " $host $path"
  done
  sleep 61
done
```

The PDS reads three settings from `/opt/coves/.env`, all empty by default, so nothing changes until they are set:

- `PDS_EMAIL_SMTP_URL` and `PDS_EMAIL_FROM_ADDRESS`: Comail, `smtp://USERNAME:PASSWORD@smtp.atmos.email:587?requireTLS=true` from `no-reply@coves.social` (see `.env.prod.example`). Set both or neither; the PDS refuses to start with one. Empty values count as unset.
- `PDS_RATE_LIMITS_ENABLED`: set `true` together with `PDS_RATE_LIMIT_BYPASS_IPS`. Measured 2026-12-06 over 26 hours of logs: every AppView, frontend and Tidepool call reached the PDS from the `coves-prod-network` gateway (`172.18.0.1`), busiest 5 minutes 357 requests against the PDS's global 3,000. With limits on and no bypass, the PDS's per-IP limits apply to that one address for the whole site: 3,000 requests per 5 minutes, `uploadBlob` 1,000 a day, `createAccount` 100 per 5 minutes.
- `PDS_RATE_LIMIT_BYPASS_IPS`: the `coves-prod-network` gateway (`docker network inspect coves-prod-network`), an exact IP (the PDS drops any `/cidr` suffix). Requests from it skip every PDS limit; every other client keeps them. Caddy overwrites `X-Forwarded-For` with the connecting address, so a client cannot claim the gateway. Checked 2026-12-06 against the pinned PDS image and Caddy 2.11.7 with the same `header_up` lines: from the gateway, 40 `createSession` attempts and 3,100 `describeServer` calls got no 429; from another address, `createSession` was refused after 30 with or without a forged `X-Forwarded-For`; with the bypass unset, the gateway was refused after 30 sign-ins and after 3,000 requests. Every container on the network and any host process calling `127.0.0.1:3000` is exempt. Docker presents IPv6 clients as the gateway too, so the exemption is safe only while Caddy publishes 80 and 443 on IPv4 alone; `docker-compose.prod.yml` binds them to `0.0.0.0` for this reason. Removing AAAA records is not enough, because a client can still connect to the host's IPv6 address directly. Before this binding, the host listened on `[::]:443` (checked 2026-12-06). A changed port binding takes effect only when the container is recreated, so turn the exemption on in this order: recreate Caddy (`docker compose -f docker-compose.prod.yml up -d --no-deps caddy`), confirm `ss -ltn '( sport = :443 or sport = :80 )'` lists no `[::]` listener, then set `PDS_RATE_LIMITS_ENABLED=true` and `PDS_RATE_LIMIT_BYPASS_IPS=172.18.0.1` and recreate the PDS (`up -d --no-deps pds`).

After changing them, recreate only the PDS:

```sh
cd /opt/coves
docker compose -f docker-compose.prod.yml up -d --no-deps pds
```

Then check that email works by requesting a confirmation email for a test account.

The AppView's `PDS_ADDITIONAL_URLS` (set in `docker-compose.prod.yml` to `https://pds.coves.me`, beside `PDS_URL: https://coves.me`) lists other URLs of the same PDS. The AppView uses it with `PDS_URL` to decide whether an account is hosted on the Coves PDS. Production config rejects entries that are not https scheme-and-host URLs. It takes effect on the next AppView deploy.

## Derived PDS image

The PDS runs `coves/pds`, built from `docker/pds/Dockerfile`: the stock `ghcr.io/bluesky-social/pds` image, pinned by tag and digest there, with patches to its handle checks. The stock PDS refuses any handle on its own service domains whose label is longer than 18 characters or on its reserved-name list. The patches raise that everyday label cap to 24 for every handle on its service domains (community names and user handles are both 3 to 24 characters), let a `com.atproto.server.createAccount` that carries the PDS admin credentials (HTTP basic auth `admin:<PDS_ADMIN_PASSWORD>`) take reserved names and labels up to 63 characters (the slur check stays), so the AppView creates every community directly on `<name>.<instance domain>`, and let the admin route `com.atproto.admin.updateAccountHandle` set labels up to 63 characters. Everything else is stock apart from the 24-character cap: `createAccount` without an `Authorization` header or with a Bearer token, a user's own `com.atproto.identity.updateHandle` and the PDS's OAuth sign-up take 3-24 characters and keep the reserved-name list. A `createAccount` with basic auth is checked with the PDS's own admin check, and a wrong user or password gets 401 `AuthRequired`. The gate is the admin credentials, not invite codes: invites are not a trust boundary, because invites minted by hand (for aggregator accounts, for example) and a dev or self-hosted PDS with invites off would otherwise let any client take a reserved handle or a label longer than 24 characters.

The AppView sends the admin credentials on every community `createAccount` when `PDS_ADMIN_PASSWORD` is set. Without `PDS_ADMIN_PASSWORD`, community names on the PDS reserved list are refused on `name` before the PDS is contacted.

### First upgrade to the Spaces PDS

The move from `0.4.5044-longhandles-4` to `0.4.7001-longhandles-1` changes SQLite stores and can publish `#atproto_kem` in hosted accounts' DID documents. This is independent of AppView enrollment. Production Compose sets `PDS_SPACES_MIGRATION=disabled` unless overridden. That pauses background migration of existing accounts only. New accounts publish keys at creation and the PDS exposes Spaces APIs. Keep Saves off. Verify private request logging, S3, SMTP, hosted OAuth and account creation in staging before rollout.

1. Retain the previous patched image and configuration. Fence all writers, including direct PDS traffic, stop the PDS and take a fresh [PDS backup](PRODUCTION_BACKUPS.md#restore-the-pds). Verify recovery in isolation. Check the effective migration setting before starting the new image. Keep writes fenced through the rollback decision.
2. Build and start only the PDS as below. Verify `/xrpc/_health` reports `0.4.7001` and `spacesMigration.publisher` is `disabled`. Check existing account access. Before accepting writes or publishing keys, rollback means stopping the PDS, restoring the matching pre-upgrade volume and previous Compose configuration, and starting the **previous patched image**. Never run the old binary on migrated data.
3. Obtain separate approval for public identity updates. Set `PDS_SPACES_MIGRATION=enabled` and recreate only the PDS. Monitor the aggregate health counts against the account inventory. The publisher may initially wait up to a day. Investigate failures and unpublishable accounts, including externally managed DID documents. Do not mark migration complete based on elapsed time or a healthy process.
4. Verify the new backup contains each migrated account's `kem_key` alongside `key` and `store.sqlite`. The backup script copies these files but only checks the signing key and store. Verify restored keys match published identities. After publication or new writes, a pre-upgrade restore can lose keys and data and cannot rewind PLC. Fence writes, preserve the current volume and keys, and recover forward with a compatible build. Do not automatically revert the image or restore the old snapshot.

On the first deploy of this image, and after every bump of the base digest in the Dockerfile (bump the `coves/pds` tag in all Compose files with it):

```sh
cd /opt/coves
docker compose -f docker-compose.prod.yml build pds
docker compose -f docker-compose.prod.yml up -d --no-deps pds
```

Deploy this PDS image before the AppView. Do not substitute a stock image for the previous patched build. Stock rejects the Basic authorization header on every community `createAccount` and limits ordinary handles to 18 characters. Removing `PDS_ADMIN_PASSWORD` would also break sign-up because the AppView uses it to mint invites.

The build checks that `ensureHandleServiceConstraints` still takes `allowReserved` and that its reserved-list check (`if (!allowReserved && reservedSubdomains[front]) {`) appears exactly once, that the slur check in `normalizeAndValidateHandle` is still gated on `allowAnyValid` alone, that the OAuth sign-up path (`oauth-store.js`) still calls `normalizeAndValidateHandle` without options, that each original line (the length check, the `normalizeAndValidateHandle` signature and its `ensureHandleServiceConstraints` call, and in `createAccount.js` the local verifier, the `validateInputsForLocalPds` signature and call, and its `normalizeAndValidateHandle` call) appears exactly once before patching, that each patched line appears exactly once after, and that every patched file still parses (`node --check`). A build that fails on that guard means upstream changed a line or moved a file; redo the patch against the new source before deploying.

## Image proxy render version r3

The deploy that bumps the image proxy's `renderVersion` to `r3` serves WebP (unless a side exceeds 16383 px) and 192px `avatar_small`. The disk cache is not keyed by render version, so already-cached renders keep their old JPEG or PNG bytes and 360px avatars until the cache is cleared. Clear it while no AppView is running: an r3 container serving an old entry would give it an r3 ETag, and a browser holding that ETag gets 304 before the cache is read, so it keeps the old bytes. Build the new image, stop the AppView, clear the `coves-prod-imageproxy-cache` volume (mounted at `IMAGE_PROXY_CACHE_PATH`) with a one-off container, then start the new AppView:

```sh
cd /opt/coves
bash scripts/build-appview.sh   # pre-build only, to keep the stop window short
docker compose -f docker-compose.prod.yml stop appview
docker run --rm -v coves-prod-imageproxy-cache:/cache alpine find /cache -mindepth 1 -delete
./scripts/deploy-appview.sh   # the build is cached; records VERSION in .env and starts the new image
```

Then run Purge Everything on the `coves.social` zone in Cloudflare; only `img.coves.social` is proxied, so this drops only cached images (see [MEDIA.md](MEDIA.md#edge-purge)). Images are served with `public, max-age=86400` (and `s-maxage=31536000` on purgeable URLs when CDN purge is configured), so without the purge edges keep the old renders for up to a day, or a year for those URLs. Browsers holding an `r2` ETag fetch the new render on their next revalidation.

## Bridged handle reconciliation

`cmd/reconcile-handles` is rollout steps 6 and 6a of the Tidepool handle rename (Tidepool `docs/PRD_HANDLE_RENAME.md` §6). It selects every `users` and `communities` row whose `pds_url` is a trusted bridge host, resolves each DID fresh against PLC, and writes changed handles through the same per-DID locked refresh the identity-event consumers run: users' OAuth session handles are updated too, and a community handle must pass handle validation and the hostedBy check first. It loads the AppView's configuration, so it needs the environment the AppView container gets.

The image built from `Dockerfile` contains only the server. Build the tool from the `/opt/coves` checkout in the Dockerfile's builder image and run it on `coves-prod-network`, because Postgres publishes no port:

```sh
cd /opt/coves
(
  set -a; . <(grep -E '^(POSTGRES_USER|POSTGRES_PASSWORD|POSTGRES_DB|ENCRYPTION_KEY|OAUTH_SEAL_SECRET|CURSOR_SECRET|IMAGE_PROXY_BASE_URL)=' .env); set +a
  export DATABASE_URL="postgresql://${POSTGRES_USER}:${POSTGRES_PASSWORD}@coves-prod-postgres:5432/${POSTGRES_DB}?sslmode=disable"
  docker run --rm --network coves-prod-network \
    -e DATABASE_URL -e ENCRYPTION_KEY -e OAUTH_SEAL_SECRET -e CURSOR_SECRET \
    -e IMAGE_PROXY_BASE_URL="${IMAGE_PROXY_BASE_URL:-https://img.coves.social}" \
    -e SERVER_DID=did:web:coves.social -e SERVER_DOMAIN=coves.social \
    -e APPVIEW_PUBLIC_URL=https://coves.social -e PDS_URL=https://coves.me \
    -e 'JETSTREAM_FEEDS=bsky=wss://jetstream2.us-east.bsky.network;self=ws://tidepool-prod-jetstream:8080' \
    -e AUTH_SKIP_VERIFY=false -e SKIP_DID_WEB_VERIFICATION=false \
    -e PORT=8080 -e ENV=production -e LOG_LEVEL=info \
    -e IMAGE_PROXY_CACHE_PATH=/var/cache/coves/images \
    -v "$PWD":/src:ro -w /src golang:1.27.4-alpine3.24 \
    sh -c 'CGO_ENABLED=0 go build -buildvcs=false -o /tmp/reconcile-handles ./cmd/reconcile-handles && exec /tmp/reconcile-handles -trusted-hosts https://tdpl.io -dry-run'
)
```

- The subshell exports only the seven `.env` keys the tool needs, so the shell strips quotes from their values the way Compose does for the AppView, and nothing stays in the operator's shell afterwards. Do not source the whole file: bash fails on its unquoted values with spaces and prints part of the value. Do not use `docker run --env-file .env`: it passes values verbatim, so a quoted value such as `ENCRYPTION_KEY="<base64>"` reaches the tool with its quotes and configuration loading refuses it.
- Bare `-e NAME` copies the value from that environment without putting it on the command line. Only the `.env` values that configuration loading requires in production are passed: `ENCRYPTION_KEY`, `OAUTH_SEAL_SECRET`, `CURSOR_SECRET`, and `IMAGE_PROXY_BASE_URL` with the compose default `https://img.coves.social`. The AppView's other `.env` settings are optional and unused by the tool, so their defaults load.
- The `-e NAME=value` flags are the literals in the `appview` service's `environment:` block of `docker-compose.prod.yml`. `.env` may lack them or hold a different value. Keep them in step with that block.
- `DATABASE_URL` is built from `.env`'s `POSTGRES_*` values as compose builds it, with host `coves-prod-postgres` instead of `postgres`, because Tidepool's stack shares `coves-prod-network` and its `postgres` alias can resolve to Tidepool's database.
- At startup the tool prints `reconcile-handles: plc_url=<url>` on stderr. It must be `https://plc.directory`, the AppView's PLC directory: the compose file passes the AppView neither `PLC_DIRECTORY_URL` nor `IDENTITY_PLC_URL`, and this command passes neither. Any other value means the command was changed to pass one; stop and remove it.

Flags: `-trusted-hosts https://tdpl.io` (comma-separated scheme and host; replaces `TRUSTED_BRIDGE_PDS_HOSTS`, and with neither set the tool exits before opening anything), `-clear-identity-cache` (deletes every `identity_cache` row before the sweep and prints `identity_cache_deleted=<n>`), `-dry-run` (resolves and verifies only: no lock, no purge, no writes; a row that would change is listed with `reason=-`), and `-concurrency N` (default 4). `-dry-run` with `-clear-identity-cache` is refused, because a dry run must not change the cache.

Exit status: 0 means every bridged row matches its PLC-verified handle. 1 with `differs` lines means rows still differ. 1 with no `differs` lines means the run failed; see stderr. 2 means a flag or setting was refused (for example `-dry-run` with `-clear-identity-cache`, or no trusted hosts).

- Step 6, once the rename job has finished: rehearse with `-dry-run`, then run with `-clear-identity-cache` in place of `-dry-run`. The dry run lists every row it would update with `reason=-` and exits 1; that is expected before the real run. Clearing the cache alone does not fix rows already stored with an old handle.
- Step 6a, the gate: re-run without `-clear-identity-cache` until it exits 0. Each remaining row is printed as `differs kind=<user|community> did=<did> stored=<handle> verified=<handle|-> reason=<code>` before the totals line, and stderr has a `reconcile-handles: cause kind=<kind> did=<did> reason=<reason>: <error>` line for it. `lock-busy` (a live refresh held the DID's lock) and `hostedby-pending` (the hostedBy DID document could not be fetched in this run) mean re-run. The other reasons (`resolve-error`, `unverified`, `subject-mismatch`, `handle-conflict`, `invalid-handle`, `hostedby-mismatch`, `error`) need a look at the identity or the conflicting row; the row's `cause` line says what failed.

## Coves profile record backfill

After the deploy that adds migration 111 (`users.coves_profile_record_seen_at`), run `cmd/backfill-coves-profile-records` once. New accounts get their `social.coves.actor.profile/self` record at create-account and at each sign-in; the command covers users who signed in before that deploy. It reads users with an unexpired interactive OAuth session, resumes the most recently updated one, and creates the record with only `$type` and `createdAt` (the users row's creation time). It never overwrites or deletes a record. Users already marked seen, author-hydration rows, bridged users and aggregators are skipped.

Build and run it the way the handle reconciliation above is run, with the same subshell, network and `-e` flags, plus the OAuth client key the AppView uses. Add `OAUTH_CLIENT_PRIVATE_KEY|OAUTH_CLIENT_KEY_ID` to the `grep -E` key list and `-e OAUTH_CLIENT_PRIVATE_KEY -e OAUTH_CLIENT_KEY_ID` to `docker run`, and build and run this command instead:

```sh
sh -c 'CGO_ENABLED=0 go build -buildvcs=false -o /tmp/backfill-coves-profile-records ./cmd/backfill-coves-profile-records && exec /tmp/backfill-coves-profile-records -dry-run'
```

1. Dry run first (`-dry-run`): it builds no session and writes nothing. Check `would_write` against the number of signed-in users you expect.
2. Run again without `-dry-run`.

It prints one line: `written=N already_existed=N skipped=N failed=N would_write=N`.

- `written`: records created by this run.
- `already_existed`: the record was already on the user's PDS. Both of these mark the user seen, so a later run skips them.
- `skipped`: excluded users (already seen, author hydration, bridged, aggregator).
- `failed`: the session could not be resumed or the PDS refused the write. Each is logged on stderr by DID only. Re-running retries them; users whose session has expired get the record at their next sign-in.
- `would_write`: dry run only.

Flags: `-dry-run`, `-page-size N` (default 100), `-timeout D` (default 2h). The exit status is non-zero only when reading candidates from the database fails.

## Enabling or re-enabling the content classifier

The consumers queue a classification job only while `CLASSIFIER_ENABLED=true`. Posts, comments and communities indexed while the classifier is off are never queued, and there is no initial back-fill. After turning the classifier back on after a period off, queue the content indexed while it was off with `social.coves.moderation.enqueueClassification`, called as an admin listed in `MODERATION_ADMINS` (`RequireInstanceAdmin`: an OAuth session or a PDS service JWT for that DID):

1. Set `CLASSIFIER_ENABLED=true`, `CLOUDFLARE_ACCOUNT_ID` and `CLOUDFLARE_WORKERS_AI_API_TOKEN` in `/opt/coves/.env`, and deploy the AppView as above.
2. Re-enabling only (D13: no initial back-fill); a first enable runs neither this step nor step 3. Queue posts and comments indexed while the classifier was off: `POST /xrpc/social.coves.moderation.enqueueClassification` with `{"target": "postsAndComments", "since": "<start>", "until": "<now>"}`. `<start>` is the time the classifier was turned off, minus a margin at least as long as the worst consumer lag in that period (an hour is a safe default). `<now>` is the time you make the call, not the moment the AppView came back with the classifier on. `since` is inclusive and `until` exclusive. The range is on each post's and comment's `indexed_at`, which is the Jetstream event time of the last applied create or update, not the time the AppView processed it. An event delivered late (consumer lag, cursor replay) carries an earlier event time, which is why `<start>` needs the margin. A later update moves `indexed_at` forward even when it changes no classified field, such as a bridged vote-count update; that update queues nothing, so a post indexed while the classifier was off and updated after it came back has an `indexed_at` after the re-enable moment, and only an `until` of the call time selects it. An overlap costs nothing: a subject whose job already exists under the current evaluation is counted, not queued twice.
3. Re-enabling only: queue every indexed community with the same call with `{"target": "allCommunities"}` and no range.

Each call answers `{created, revived, alreadyPresent}`: jobs inserted; failed jobs under the same evaluation (same record CID, policy version and models), queued again due now with their attempt count, last error code and deferral backoff reset; and in-scope subjects whose identical job already existed in any other state. A closed job is not revived: its subject was superseded, not visible, or past its age limit. Repeating a call is safe: it creates nothing new and revives only jobs that failed again since the last call, so re-running a range is how to retry jobs that failed, for example during a provider outage. The worker drains the queue under `CLASSIFIER_DAILY_REQUEST_CAP`, so a large range can take several days to classify. With the classifier off the endpoint answers `ClassifierNotConfigured`.

A policy version or model change is a new evaluation: the same calls over already-scored content queue new jobs under it, and earlier results are kept.

### Classifier configuration

Set these in `/opt/coves/.env`; `docker-compose.prod.yml` forwards each one to the AppView with the default below. With `CLASSIFIER_ENABLED=true` the AppView refuses to start when a required value is missing, an interval, limit or delay is not greater than 0 (the two age limits and the closed-job retention may be 0), or `CLASSIFIER_SCORE_ALERTS` does not parse.

| Key | Default | Meaning |
|---|---|---|
| `CLASSIFIER_ENABLED` | `false` | Queue and classify posts, comments and communities. |
| `CLOUDFLARE_ACCOUNT_ID` | none, required when enabled | Cloudflare account that runs Workers AI: the account holding the `coves.social` zone (D12). |
| `CLOUDFLARE_WORKERS_AI_API_TOKEN` | none, required when enabled | Workers AI API token (scope below). |
| `CLASSIFIER_TEXT_MODEL_ID` | `@cf/cloudflare/clef-flash` | Model for text-only requests. |
| `CLASSIFIER_IMAGE_MODEL_ID` | `@cf/cloudflare/clef` | Model for requests carrying images. |
| `CLASSIFIER_DAILY_REQUEST_CAP` | `5000` | Workers AI requests per UTC day across both models; once reached, jobs wait in the queue until the next UTC day. |
| `CLASSIFIER_WORKER_INTERVAL` | `30s` | How often the worker runs. |
| `CLASSIFIER_CONCURRENCY` | `2` | Requests in flight per run; a run claims 4 jobs per slot. |
| `CLASSIFIER_TEXT_CHAR_LIMIT` | `8000` | Characters of text sent per request; longer text is truncated and the result says so. |
| `CLASSIFIER_ATTEMPT_LIMIT` | `5` | Attempts before a job is marked failed. |
| `CLASSIFIER_RETRY_BASE_DELAY` | `1m` | First retry delay; each later retry doubles it. |
| `CLASSIFIER_PENDING_DEFERRAL` | `10m` | First wait before re-checking a subject that is not yet visible (for example a post awaiting community acceptance); each later deferral of the same job doubles it, capped at 6 hours, and the count resets when the subject is accepted. |
| `CLASSIFIER_SCORE_ALERTS` | `sexual_minors:0.3` | Comma-separated `question:threshold[:scope]` entries. Global thresholds are in (0, 1] and scoped thresholds in (0, 1). |
| `CLASSIFIER_SCORE_ALERT_ATTEMPT_LIMIT` | `8` | Send attempts per score alert before it stays undelivered. |
| `CLASSIFIER_SCORE_ALERT_RETRY_BASE_DELAY` | `1m` | First score alert retry delay; each later retry doubles it, capped at 6 hours. |
| `CLASSIFIER_SCORE_ALERT_SWEEP_INTERVAL` | `5m` | How often failed score alerts are retried. |
| `CLASSIFIER_TEXT_MAX_AGE_DAYS` | `7` | The limit applies only to content by bridged (Tidepool) authors: an author whose indexed handle and PDS are a trusted bridge actor under `TRUSTED_BRIDGE_PDS_HOSTS`. Content by native authors is always classified, since `createdAt` is author-asserted. A bridged post or comment without images created more than this many days before it is indexed is not classified when it has never been queued before (no job under any policy or model other than closed `too_old`); its job is recorded closed `too_old`. A post or comment that already has another job is enqueued as normal. `0` means no limit. Communities have no age limit. `enqueueClassification` does not apply the limit, but counts a subject already recorded `too_old` as `alreadyPresent`. |
| `CLASSIFIER_IMAGE_MAX_AGE_DAYS` | `0` | The same limit for posts and comments with at least one image. `0` means no limit. |
| `CLASSIFIER_AUTO_LABEL_ENABLED` | `false` | Apply the instance NSFW label to posts and comments whose image result meets the automatic label rule ([MODERATION.md](MODERATION.md) § Automatic NSFW labels). Requires `LABEL_SIGNING_KEY`: with it unset the AppView refuses to start. Results stored before it is turned on are not labelled. |
| `CLASSIFIER_CLOSED_JOB_RETENTION_DAYS` | `30` | Closed jobs last updated more than this many days ago are deleted by the hourly prune. A job with a result is never deleted. Under the current evaluation the prune also keeps a subject's newest job and its newest job that is not closed `too_old`; a closed job under an older evaluation is deleted once past the retention unless it is the subject's newest job, under any evaluation, that is not closed `too_old` (the age limit counts jobs under every evaluation as seen). `0` disables the prune; the maximum is `36500` (100 years). |
| `CLASSIFIER_POLICY_FILE` | `/etc/coves/classifier-policy/policy.json` | The private classifier policy file (see below). Read at startup whether or not the classifier is enabled; a missing or invalid file stops startup. Unset outside production, the AppView uses the embedded public default (version `public-1`). |

Two maintenance jobs run with the classifier, each once at startup. Every 5 minutes the stale-evaluation sweep re-queues waiting work stranded by a policy or model change: for up to 200 subjects with a queued, retrying or deferred job under an older evaluation, it relabels the subject's newest waiting old job to the current evaluation in place, so the job keeps its id and its place in the queue (its status, due time, attempt and deferral counts and last error are kept; its stored batches are discarded). It falls back to queueing the subject's current record CID under the current evaluation (no age limit) when relabeling is unsafe: the newest old job has a result, is at another CID, or is not yet due (leased by a worker, or still backing off), or the subject already has a current-evaluation job at that CID or a waiting one at another CID. The subject's remaining old jobs are closed with `close_reason` `stale_evaluation` (or all of them `not_visible` when the subject is gone or soft-deleted or its author erased), keeping their rows and any results. A subject whose re-queue fails is rolled back and skipped, logged with `error_code` `classification_requeue_subject_failed` and its `sqlstate`, and its old jobs are deferred for 1 hour so later runs reach other subjects; it is retried after that. A failed deferral is logged with `error_code` `classification_requeue_defer_failed`. The sweep continues with the next subject. No manual cleanup is needed after a policy or model change. Every hour the closed-job prune deletes old closed jobs per `CLASSIFIER_CLOSED_JOB_RETENTION_DAYS`, at most 10 batches of 5,000. Both log only counts (`subjects_relabeled`, `subjects_recreated` and `subjects_closed_not_visible` for the sweep, `jobs_deleted` for the prune), fixed error codes and, on a database failure, the Postgres `sqlstate`.

The classifier policy (the questions and their wording) is private. Production keeps it at `/opt/coves-private/classifier-policy/policy.json`, outside the `/opt/coves` build folder; `docker-compose.prod.yml` mounts that directory read-only at `/etc/coves/classifier-policy` and sets `CLASSIFIER_POLICY_FILE` to `/etc/coves/classifier-policy/policy.json`. The AppView reads it once at startup, whether or not the classifier is enabled, and refuses to start when the file is missing, unreadable or invalid. To install or change it:

1. Copy the policy JSON to `/opt/coves-private/classifier-policy/policy.json`. The directory must be traversable and the file readable by UID 1000, the AppView container user (for example `chown -R 1000:1000 /opt/coves-private/classifier-policy`, directory `0750`, file `0640`).
2. Give any changed wording a new `version`. Results record the version they were scored under, and the stale-evaluation sweep moves waiting jobs to the new one.
3. Restart the AppView in place with `docker compose -f docker-compose.prod.yml restart appview`. The directory mount shows the replaced file to the running container, so no recreate is needed.

Install the file before deploying a build that mounts it. The private source copy is kept outside the public repository.

#### Image-only questions

A policy question may set `"imageOnly": true`. When the policy has at least one such question, a post with images is classified in two kinds of request, whether or not the image proxy is on:

- One request per batch of up to four images, to `CLASSIFIER_IMAGE_MODEL_ID`, carrying only the images (no title, body or community line) and asking only the image-only questions. A batch whose images all fail to fetch, or every batch when the image proxy is off, sends nothing and its images count as skipped.
- One more request per post, to `CLASSIFIER_TEXT_MODEL_ID`, carrying the post's text and no image, asking every question that is neither image-only nor `requiresImage`. When no image of the post could be sent, it also asks the image-only questions that do not require an image, so such a post is scored like a text-only post.

The stored result is still each question's highest answer across the requests, with the image model as its model when any image was sent. When an image was sent, a post's sexual scores, and the automatic NSFW label decided from them, come from the images alone, and the post costs one more text-model request against `CLASSIFIER_DAILY_REQUEST_CAP` than before. The requests are stored per batch, so a post stopped by the cap continues with the unfinished ones, the text request included, the next UTC day. The post is checked again before its text request, so a post hidden or edited during its image requests gets no text request. A post whose final request fails stores a partial result (see Partial results) that has only the questions of the requests that were answered: when the text request is the one that failed, the result has only the image-only scores. Comments, communities and posts without images are classified as before (one request per image batch carrying the text and every question, or one text request), apart from `textScope` questions (below). A policy with no image-only question behaves exactly as before. A policy that marks any question image-only must mark every `requiresImage` question image-only too, or the AppView refuses to start. Adding or removing `imageOnly` changes what a version asks, so give the policy a new `version` (step 2 above).

A text question in a policy with an image-only question may also set `"textScope"`, which limits where it is asked:

- Absent: asked on every text request, as before.
- `"imagePosts"`: asked only on the text request of a post with images. That includes a post none of whose images could be fetched and every post with images while the image proxy is off, since those posts still get their text request. It is not asked of text-only posts, comments or communities.
- `"postsAndComments"`: asked on the text request of a post with images and also on every request of a text-only post or a comment (a comment's requests carry its text, with or without images). Never asked of communities.

Neither value is asked on a split post's image requests. A comment is never split: each of its requests, with or without images, carries its text and asks the `"postsAndComments"` questions. The AppView refuses to start when a `textScope` is any other value (an empty string, `null`, a boolean or a number included), when the question is also `imageOnly` or `requiresImage`, or when the policy has no image-only question. The error names the policy version and the question key. Adding or changing a `textScope` changes what a version asks, so give the policy a new `version`.

A text-scoped question has its own key, stored and thresholded separately from the image-only question it accompanies. For example, a policy with an image-only `sexual_minors` and a `textScope` question `sexual_minors_text` can alert on each at its own threshold (example values; production thresholds are set in the private `/opt/coves/.env`):

```
CLASSIFIER_SCORE_ALERTS=sexual_minors:0.5,sexual_minors_text:0.6
```

The keys are checked against the loaded policy at startup, and each alert message names the question key that met its threshold. Cost: one more question on the text request (text model) of each post with images, and with `"postsAndComments"` also on every request of each text-only post and comment. When the policy already has another question for the text request, the number of requests does not change; a policy whose split text request had nothing to ask gains one text request per post with images.

The build that adds image-only questions also drops a `cross-posted from: <Lemmy post link>` line (`http(s)://<host>/post/<number>`) at the start of a post's body before classifying it, whatever the policy. That changes what the current policy version scores, so deploy it together with policy v6 (v5's wording with `imageOnly` on `sexual_explicit`, `sexual_suggestive` and `sexual_minors`) so the new code and v6 go live in the same restart:

1. Copy the v6 file into place (steps 1 and 2 above) but do not restart the running AppView: the older build refuses a policy file with `imageOnly` and would not start.
2. Deploy the AppView. Its first start reads v6.
3. To roll back to an older build, put the v5 file back first.

The stale-evaluation sweep moves jobs still waiting under v5 to v6; results scored under v5 keep v5.

Score alerts go to the Telegram chat configured by `TELEGRAM_ALERTS_ENABLED`, `TELEGRAM_BOT_TOKEN` and `TELEGRAM_CHAT_ID`, the same chat as admin report alerts. With Telegram off, alerts are still recorded but nobody is notified; the AppView logs a warning at startup.

### Cloudflare token

Create the token in the Cloudflare dashboard on the account that holds the `coves.social` zone, with one permission: Account, Workers AI, Read and Edit (Edit is what allows running a model). Give it no zone permissions and no other account permissions.

Production uses its own long-lived token, created at deploy and stored only in `/opt/coves/.env`. The one-week token used during development (D12) is a different token; do not copy it to production, and let it expire. To rotate the production token, create the new one, replace `CLOUDFLARE_WORKERS_AI_API_TOKEN` in `.env`, deploy the AppView, then delete the old token in the dashboard.

#### When Cloudflare refuses the token

A 401 or 403 from Workers AI (a revoked, expired, mistyped or under-scoped token) is not counted against any job. The worker gives back every job it claimed in that run with its attempt count unchanged, stops the run, and pauses claiming: 5 minutes the first time, doubling on each refusal after a pause (10, 20, 40 minutes) up to 1 hour, and back to 5 minutes after the next accepted request. Each pause logs one Error line, `classification paused: provider refused the API token`, with `code=provider_auth`, `http_status` (401 or 403), `paused_for` and `paused_until`; the token is never logged. While paused, `getClassificationMetrics` answers `authPausedUntil`. Jobs wait in `queued` or `retrying` and none fails, so no re-enqueue is needed afterwards.

To fix it, check `CLOUDFLARE_WORKERS_AI_API_TOKEN` and `CLOUDFLARE_ACCOUNT_ID` in `/opt/coves/.env` against the dashboard (the token must be active and carry Account, Workers AI, Read and Edit on that account), replace the token if needed, and deploy the AppView. The pause is held in memory, so the restart clears it and the first request tests the new token; a token that is still refused starts a new 5-minute pause and logs again.

### Partial results

A subject with more than four images is sent as several requests, one per batch of four. When a later batch's request fails at `CLASSIFIER_ATTEMPT_LIMIT` after earlier batches were answered, the job still ends `failed` (its attempt count and `last_error_code` are kept), and the answered batches are stored as a result with `partial: true` in `listClassificationResults`: each question's highest answer across those batches, with the images never sent counted in `imagesSkipped`. The log line has `code=partial_result_stored`. A partial result raises score alerts like any result, so a minors answer from the first batch is not lost to a failure on the second. It accepts a verdict and counts toward precision like any result. A job that failed before any batch was answered, including every single-request subject, stores nothing.

Re-enqueueing a range revives a failed job that holds a partial result. When the revived job completes, its result replaces the partial one in place: same result ID (verdicts stay attached), `partial: false`, `createdAt` set to the replacement time, and an alert already raised for a question is not raised again.

### Score alerts

Each policy question can appear once in `CLASSIFIER_SCORE_ALERTS`. Choose the scope per question.

| Entry | When Telegram receives an alert |
|---|---|
| `question:threshold` | A score at or above the threshold anywhere, including community profiles. |
| `question:threshold:hosted` | A score strictly above the threshold on a post or comment by any author in an active community whose profile and indexed hosting record both identify this instance as host. |
| `question:threshold:participant` | Everything covered by `hosted`, plus posts and comments above the threshold in federated communities by non-bridged ATProto authors, including aggregators and users with custom handles. |

For example, `fraud_scam:0.7:participant,hate_harassment:0.8:hosted` covers fraud in both scopes and harassment in hosted communities. Check `TRUSTED_BRIDGE_PDS_HOSTS` before enabling participant alerts. The bridge check uses the stored verified handle and PDS URL. An unconfigured bridge can cause its users to count as native. Restore the previous setting before rolling back to a version that only accepts global entries.

After a result is stored, each matching question sends one Telegram message: `Classifier score alert: result <id>, question <key>, subject <post|comment|community>`, then a `URI: <subject AT-URI or community DID>` line and an `Open: <link>` line pointing at the subject on the web app under `APPVIEW_PUBLIC_URL` (left out when no link can be built, such as a comment whose row is gone). Link previews are disabled, so Telegram never fetches the linked page. Question keys are those of the policy (the production policy file; the embedded default `internal/core/classification/policy/default.json` has the same keys): `sexual_explicit`, `sexual_suggestive`, `sexual_minors` (asked only in requests that carry an image, so a text-only result never raises a `sexual_minors` alert), `graphic_violence`, `hate_harassment`, `fraud_scam`, `commercial_spam`. Policy v5 removed `spam_scam`: a `CLASSIFIER_SCORE_ALERTS` value that still names it does not parse, and the AppView refuses to start, so replace it with `fraud_scam` or `commercial_spam` in `/opt/coves/.env` before deploying v5. A failed send is retried by the sweep; an alert that reaches `CLASSIFIER_SCORE_ALERT_ATTEMPT_LIMIT` stays undelivered and is counted in the metrics below.

The URI and Open lines name the subject. To see the result's scores, or when an alert has no Open line, list results with `GET /xrpc/social.coves.moderation.listClassificationResults?question=<key>&minProbability=<threshold in parts per million>&subjectKind=<kind>` as an admin and pick the entry whose `id` is the alert's result ID; its `subjectUri` and `subject` name the content.

On a `sexual_minors` alert:

1. Look at the subject through the result's `subject` view and decide whether it is CSAM. The score is not a confirmation.
2. If it is, follow the [CSAM matches](MEDIA.md#csam-matches) steps: preserve, then remove the subject with `removeContent` and reason `illegal-content` before anything deletes the record or the account, then take down the record and blob on the owning PDS and act on the account. The [CSAM response PRD](PRD_CSAM_RESPONSE.md) describes the planned tooling. Coves' own NCMEC report is not automated yet (D5).
3. Record a verdict on the result with `recordClassificationVerdict` either way, so the precision report reflects it.

### Classifier metrics

`GET /xrpc/social.coves.moderation.getClassificationMetrics`, called as an admin listed in `MODERATION_ADMINS` (an OAuth session or a PDS service JWT for that DID), answers the classifier's state read from its tables. It is served whether or not the classifier is enabled.

- `jobs`: current job counts: `queued`, `deferred` (awaiting community acceptance, re-checked after `CLASSIFIER_PENDING_DEFERRAL`), `retrying`, `sent` (classified with a stored result), `failed` (attempts exhausted; a failed job may hold a partial result, see below), `closedSuperseded` (an edit replaced the job), `closedNotVisible` (the subject was deleted or hidden) and `closedTooOld` (the subject was older than its age limit when indexed, see `CLASSIFIER_TEXT_MAX_AGE_DAYS`). With the classifier enabled, `queued`, `deferred` and `retrying` count only jobs under the current policy version and models, the ones the worker claims; jobs waiting under another policy version or model are never claimed and are counted in `waitingStaleEvaluation` instead. With the classifier disabled `queued`, `deferred` and `retrying` count every pending job and `waitingStaleEvaluation` is 0. `waitingStaleEvaluation` counts queued, deferred and retrying jobs under any other policy version or model, due or not, which the stale-evaluation sweep has yet to move to the current evaluation or close. `closedStaleEvaluation` counts jobs the sweep closed with `close_reason` `stale_evaluation`, under every evaluation. The other counts cover every policy version and model.
- `usage`: Workers AI requests and input tokens per model per UTC day, newest day first.
- `workerLagSeconds`: seconds since the oldest due pending job became due; 0 when nothing is due. With the classifier enabled it covers only jobs under the current policy version and models, so a policy or model change does not leave it growing on jobs the worker no longer claims. The worker claims due `retrying` and `deferred` jobs first, earliest due first, then `queued` jobs newest first, so new content is scored before an old backlog. A lag that keeps growing therefore means either the worker is stopped, failing, or held by the daily request cap, or new jobs arrive as fast as it scores them and the oldest queued jobs wait; check `queued` and `usage` to tell which. With the classifier disabled it covers every pending job and grows while any is due, because no worker runs.
- `authPausedUntil`: present only while the worker is paused because Cloudflare refused the API token; when the pause ends. See "When Cloudflare refuses the token".
- `undeliveredFlagEvents` and `undeliveredScoreAlerts`: community NSFW flag events and score alerts not yet delivered, including those that exhausted their attempts. Flag events are recorded but never sent while `COMMUNITY_SIGNAL_ALERTS_ENABLED` is false (the default) or Telegram is not enabled, so with either setting off `undeliveredFlagEvents` grows on every community NSFW flag change and no per-event line is logged. Score alerts are never sent while Telegram is not enabled. With sending on, a count that stays above 0 means sends are failing: a failed flag event send logs `send_failed`, a failed score alert send logs `send_failed`, and a score alert's last allowed failed send logs `attempts_exhausted`.
