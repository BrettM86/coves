# Production Jetstream Spaces

The production overlay `docker-compose.prod.spaces.yml` keeps the archive and
debug listeners on shared loopback. The callback proxy owns the network so
stopping Spaces does not remove AppView DNS. Only AppView publishes a host
endpoint through it (127.0.0.1:8080). The existing TLS edge routes just the two
POSTs below on `https://coves.social` to `spaces-callback:3005`. The proxy has
no archive or credential mounts, but shares trusted loopback and can read
private status and archive endpoints. Never attach another container.

Each production change requires separate approval. Before cutover:

1. Reconcile the live PDS and redaction configuration before pulling. Verify
   the AppView schema through migration 144 and full database restore checks.
   Leave `SAVES_AUTHORIZATION_ENABLED=false` during setup. In `/opt/coves/.env`
   leave `SAVES_ACCOUNT_FEED_URL` unset for Bluesky's public account events
   (`https://jetstream.us-east.bsky.network`). Overrides must support account
   events and cursor resume over HTTPS. No bookmark data goes there. Keep the
   existing independent base64 `SAVES_CREDENTIAL_KEY` and hex `SAVES_BROKER_TOKEN`
   outside Git. Only AppView receives the credential key.
2. Use persistent local disk outside the checkout. The image includes the
   storage engine. The daemon writes its database under `/data`, bound to
   `/opt/coves-private/spaces/archive` on the host. Replacing the container
   preserves those files. No separate database service or encrypted mount is
   required. Treat the files as unencrypted private data and exclude them from
   snapshots. As root with tracing off, stage the existing 32-byte token:

   ```bash
   set -euo pipefail
   cd /opt/coves
   d=/opt/coves-private/spaces
   umask 077
   install -d -m 0700 -o root -g root "$d"
   install -d -m 0750 -o root -g 65532 "$d/control"
   printf 'off\n' > "$d/control/mode"
   chown root:65532 "$d/control/mode"
   chmod 0440 "$d/control/mode"
   staging=$(mktemp "$d/.broker.XXXXXX")
   trap 'rm -f "$staging"' EXIT
   awk '/^SAVES_BROKER_TOKEN=/ {n++; sub(/^[^=]*=/, ""); token=$0}
        END {if (n!=1 || length(token)!=64 || token !~ /^[[:xdigit:]]+$/) exit 1; print token}' .env > "$staging"
   chown root:65532 "$staging"
   chmod 0440 "$staging"
   mv "$staging" "$d/broker"
   ```

   Both containers read the same file by group, never a token environment
   variable. Replacing a bind-mounted file requires recreating both readers.
3. Set the literal line `COMPOSE_FILE=docker-compose.prod.yml:docker-compose.prod.spaces.yml`
   in `.env`. From `/opt/coves` use `docker compose config -q` (never print
   expanded secrets) and `docker compose pull spaces-callback spaces`. Do not
   use a single `-f` for AppView operations: it bypasses the overlay.
4. In a maintenance window fence AppView traffic, stop and remove the old
   AppView container to release 8080, then `docker compose up -d --no-deps spaces-callback`.
   Run `scripts/deploy-appview.sh` with Saves disabled. Verify ordinary health
   and sign-in and reopen ordinary traffic. Do not wait for Saves approval.
   With callbacks still fenced, verify the private directory and pinned images.
   On first installation only run `bash scripts/init-saves-archive.sh` as root.
   It creates a new directory, starts the pinned daemon with backfill and admits
   its ID at cursor zero only if all private tables are empty. If interrupted,
   inspect before proceeding. Never delete a directory or reset a checkpoint to retry.
   Follow [archive verification](../../docs/SAVES_AUTHORIZATION.md#archive-admission-and-withdrawal-launch-blocked).
   Verify both callbacks after the approved Caddy update. Never log headers or bodies.
5. After admission and launch approval, enable `SAVES_AUTHORIZATION_ENABLED=true`
   and run `scripts/deploy-appview.sh` in a later clock second. Normal deployments
   replace only AppView. Atomically switch `control/mode` to `on` per the
   [emergency controls](../../docs/SAVES_PILOT.md). Verify health, sign-in,
   registration, renewal and delivery. If Spaces is down, set authorization
   false for AppView deploys or rollbacks; preserve the credential key.

**Failure or reboot:** the archive intentionally does not restart automatically.
Fence AppView workers and callbacks before restarting Spaces. Repeat provenance,
socket and backfill checks before resuming. After any restart or replacement of
`spaces-callback`, recreate both joiners and check `curl -fsS http://127.0.0.1:8080/xrpc/_health`
from the host. In-container health alone cannot confirm ingress.
For rollback to base Compose, stop and remove the joiners
and proxy first, remove the overlay selection and keep Saves off. Preserve the
archive and database. Never run `down -v` or reset an existing checkpoint.

## Isolated example (not the production overlay)

Keep Saves off until provider, privacy, fresh-import and retention gates pass.
This example has no public AppView route. Run **one** broker and **one** daemon
per instance, in a dedicated network namespace shared only with its AppView
and trusted callback proxy. No host networking. Use a different project, namespace,
volume, token, database, keys and callback origin for every instance.

1. Build the unmodified `github.com/bluesky-social/jetstream-spaces` Dockerfile
   at `7916fc1dad4476a09818550f9e52c7899ec26946`. Set `SPACES_IMAGE` to that
   immutable build and `SPACES_NAMESPACE` to the namespace holder container.
   Use persistent local storage for the project volume `archive`.
   Only the daemon (UID 65532) should have filesystem access. Never mount the
   archive into the proxy or include it in ordinary backups or snapshots.
2. Provision a unique 32-byte random hex token outside the repo, mode 0600.
   Set `BROKER_FILE` to its absolute path. Mount the same value read-only
   into the AppView as `SAVES_BROKER_TOKEN_FILE` (path), with per-process
   ownership. Check readability as each service user; Compose file secrets
   may preserve host ownership. Never put the value on a command line or in
   environment variables. Rotate by replacing both copies and restarting both
   processes. This is separate from the AppView's `SAVES_CREDENTIAL_KEY`.
3. Set `ACCOUNT_FEED_URL` to a trusted public Jetstream HTTPS root for account
   events only. Allow outbound HTTPS for identity, authorities and PDSes.
   Keep backfill enabled. Replace `sync.example.invalid` in **both** examples
   with one stable HTTPS hostname. Validate using `docker compose config -q`
   and `caddy adapt --config Caddyfile`. Only expose TCP 443 on the dedicated
   callback proxy. Do not publish 3002, 3003, 3004 or Caddy admin. Only the
   two POSTs reach 3004. The private 3002 listener serves `/app`, status,
   events and archive; the broker secret authenticates control, **not** reads.
   Disable access logs, tracing, crash dumps and payload/header capture on
   every hop. Do not collect raw daemon logs or per-Space status.
4. In an approved isolated environment, apply migrations through 144 and verify
   PostgreSQL backup recovery. Start the daemon first. Independently verify
   that **one pinned process** owns both 3002 and private `--debug-addr`
   127.0.0.1:3003 in this namespace. Neither socket may be proxied, balanced,
   cached or hot-swapped. Never forward or log `/metrics` or debug responses.
   Follow the admission steps in `docs/SAVES_AUTHORIZATION.md` before setting
   `SAVES_BROKER_URL=http://127.0.0.1:3002` and
   `SAVES_SPACES_DEBUG_ADDR=127.0.0.1:3003` on the AppView (empty by default).
   The broker also requires enabled, keyed Saves authorization and the
   confidential client. Start the AppView; check private connectivity,
   rejected unauthenticated control, callback routing and archive persistence
   across restart. Alert on aggregate `failures_total` increases and monitor
   connectivity separately: SDK dial retries are silent. Never label by owner.

Disconnect immediately retires local permission. Five minutes of catalogue
omission gives several normal one-minute polls, **not** proof of receipt or
credential expiry. Only new consent allows retry. Keep returning owners syncing
until independent fresh import evidence; neither status nor a successful proof
is enough. Never rebuild a shared archive for a reconnect. A disconnected
owner's marker can be swept after cooldown if no current enrollment remains;
absence is never evidence of freshness. This component does not ingest events.

Stop private access and delegation on isolation failures. For restore, follow
[the full database recovery procedure](../../docs/PRODUCTION_BACKUPS.md).
Verify actual purge and compaction
times, residual copies and outstanding credentials before release. No timer here
certifies physical erasure. See `docs/PRD_SAVES.md` and `docs/PRODUCTION_BACKUPS.md`.
