# Private Saves broker — isolated example, not deployment configuration

Keep Saves off until provider, privacy, fresh-import and retention gates pass.
This example has no public AppView route. Run **one** broker and **one** daemon
per instance, in a dedicated network namespace shared only with its AppView
and trusted callback proxy. No host networking. Use a different project, namespace,
volume, token, database, keys and callback origin for every instance.

1. Build the unmodified `github.com/bluesky-social/jetstream-spaces` Dockerfile
   at `7916fc1dad4476a09818550f9e52c7899ec26946`. Set `SPACES_IMAGE` to that
   immutable build and `SPACES_NAMESPACE` to the namespace holder container.
   Use encrypted persistent local storage for the project volume `archive`.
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
4. In an approved isolated environment, apply migrations through 140 and verify
   PostgreSQL backup exclusions. Start the daemon first. Independently verify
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

Stop private access and delegation on isolation failures. For restore, fence old
workers, secrets and archives; start empty, require new consent and import. Never
reuse an archive after restoring PostgreSQL. Verify actual purge and compaction
times, residual copies and outstanding credentials before release. No timer here
certifies physical erasure. See `docs/PRD_SAVES.md` and `docs/PRODUCTION_BACKUPS.md`.
