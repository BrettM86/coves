# Local development

The dev stack runs in Docker from `docker-compose.dev.yml` with settings from `.env.dev`. The AppView itself runs on the host. `make help` lists every target.

## Ports

| Service | Host port | Started by |
|---|---|---|
| Postgres (dev, `coves_dev`) | 5435 | `make dev-up` |
| Postgres (PLC) | 5436 | `make dev-up` |
| Postgres (test, `coves_test`) | 5434 | `make test-integration` |
| PDS | 3001 | `make dev-up` |
| PLC directory | 3002 | `make dev-up` |
| Dev server DID document (plain http) | 3003 (127.0.0.1 only) | `make dev-up` |
| Mail catcher (Mailpit) UI and API | 8025 (127.0.0.1 only) | `make dev-up` |
| Mail catcher (Mailpit) SMTP | 1025 (127.0.0.1 only) | `make dev-up` |
| Jetstream / metrics | 6008 / 6009 | `make dev-up` |
| AppView | 8081 | `make run` or `make run-web` |
| Web proxy (Caddy) | 8080 | `make web-proxy` |
| Jaeger UI / OTLP gRPC | 16686 / 4317 | `make dev-up-otel` |
| Relay | 2471 | not started by any dev target (`relay` profile) |

## Running

`make dev-up` starts Postgres, the PLC directory and its Postgres, Mailpit, the dev server DID document server, the PDS and Jetstream. `make run` runs `make db-migrate` and then `scripts/dev-run.sh`, which sources `.env.dev` and runs `go run -tags dev,nodynamic ./cmd/server`. The server also applies migrations itself at startup.

The `dev` build tag compiles in the localhost OAuth resolvers (`internal/atproto/oauth/dev_resolver.go`, `dev_auth_resolver.go`). Without it the server falls back to stubs and OAuth against the local HTTP PDS does not work. Do not start the dev AppView with plain `go run ./cmd/server`.

The AppView ingests through Jetstream, not the PDS firehose. `.env.dev` sets `JETSTREAM_FEEDS=self=ws://localhost:6008`, and the dev Jetstream reads the local PDS's `subscribeRepos`.

## Email

The dev PDS sends every email (email confirmation codes, password reset codes) to the `mailpit` service over `smtp://mailpit:1025`. Nothing leaves the machine. Read the messages at `http://localhost:8025`. The dev PDS does not require invite codes.

The AppView sends the sign-up form's 6-digit code (`social.coves.actor.requestSignupEmailCode`) through its own mailer, set by `APPVIEW_EMAIL_SMTP_URL` and `APPVIEW_EMAIL_FROM_ADDRESS` (both or neither). `.env.dev` points it at `smtp://127.0.0.1:1025`, the Mailpit SMTP port `docker-compose.dev.yml` publishes on host loopback for a host-run AppView, so these codes also land at `http://localhost:8025`. With the two variables unset, or `APPVIEW_EMAIL_DAILY_BUDGET` unset, the code request answers `verification: "skipped"` and sends nothing.

## Web frontend

`make run-web` runs migrations, starts the frontend's Vite server from `../coves-frontend` (override with `COVES_FRONTEND_DIR`) on 5173, and runs the AppView on 8081 with `APPVIEW_PUBLIC_URL=http://127.0.0.1:8080`. Start the proxy separately with `make web-proxy` (or `web-proxy-bg`). `Caddyfile.dev` sends `/oauth/*`, `/xrpc/*`, `/m/*`, `/oauth-client-metadata.json`, `/img/*` and `/api/me` to the AppView and everything else to Vite, so the browser sees one origin.

Open the app at `http://127.0.0.1:8080`, not `localhost`. The PDS rejects `localhost` in an OAuth `redirect_uri` (RFC 8252), and the session and OAuth binding cookies are host-only, so mixing the two names splits them and login fails. The same rule applies to `make run`, where `APPVIEW_PUBLIC_URL` is `http://127.0.0.1:8081`.

## Identity

Identity, handle checks and OAuth resolve through the local PLC (`PLC_DIRECTORY_URL=http://localhost:3002`) and the local PDS. Never point dev at public Bluesky services: a lookup that succeeds there does not prove local login works.

`HANDLE_WELL_KNOWN_HOSTS` sends handle verification for `.local.coves.dev`, `.coves.social` and `.dev-server.coves.dev` to the local PDS, because the dev PDS mints handles under all three (`PDS_SERVICE_HANDLE_DOMAINS`). Config refuses it unless `IS_DEV_ENV=true`. A side effect: a dev AppView that consumes a feed carrying real `coves.social` communities verifies them against the local PDS, gets a 404 and indexes nothing for them.

## Dev server identity

The dev stack has its own server identity, `SERVER_DID=did:web:dev-server.coves.dev`, never production's `did:web:coves.social`. Its document is the file `data/dev-server-did/did.json` (gitignored), served by the `server-did-front` nginx service (`docker/dev-server-did/nginx.conf`):

- over https on port 443 inside the `coves-dev` network, where the service carries the network alias `dev-server.coves.dev`. The PDS fetches did:web documents over https (plain http only for `localhost`, which inside its container is the PDS itself), so it trusts a dev CA through `NODE_EXTRA_CA_CERTS`; `server-did-tls-cert` generates that CA and the leaf certificate once into the `coves-dev-server-did-tls` volume.
- over plain http on host `127.0.0.1:3003`, which the AppView reaches through `DID_WEB_HOSTS=dev-server.coves.dev=127.0.0.1:3003`.

Nothing fetches the document, or any `*.dev-server.coves.dev` name, from the public internet: the PDS reaches `dev-server.coves.dev` through the network alias, and the AppView through `DID_WEB_HOSTS` (the document) and `HANDLE_WELL_KNOWN_HOSTS=...,.dev-server.coves.dev=localhost:3001` (community handle checks, sent to the local PDS). The server account (`SERVER_HANDLE=coves-server.local.coves.dev`) lives on the dev PDS under that DID. New communities get `<name>.dev-server.coves.dev` handles and `hostedBy` the dev DID.

One-time setup:

1. Merge the server identity settings from the committed `.env.dev` into your local copy by hand, since local copies carry their own edits: `SERVER_DID`, `SERVER_HANDLE`, `SERVER_REPO_PASSWORD`, `SERVER_DID_DOCUMENT_PATH`, `SERVER_DID_DOCUMENT_URL`, `DID_WEB_HOSTS`, the new `PDS_SERVICE_HANDLE_DOMAINS`, and `HANDLE_WELL_KNOWN_HOSTS` with `.dev-server.coves.dev=localhost:3001` appended. Leave `LABEL_SIGNING_KEY` and `SERVER_ATPROTO_PUBLIC_KEY` unset there.
2. `make dev-up`. It recreates the PDS (new CA, new handle domain) and starts the document server.
3. `make dev-server-account`. It creates and activates the account on the dev PDS, writes the document, and writes `LABEL_SIGNING_KEY` (generated on the first run) and `SERVER_ATPROTO_PUBLIC_KEY` to `.env.dev.server-account` (mode 0600, gitignored). It prints `created` or `exists` and the public values. Rerunning it is safe while `.env.dev.server-account` (or `LABEL_SIGNING_KEY` in the environment) holds the label key the DID document lists. If that key is lost, the run fails without writing the env file and says to restore `.env.dev.server-account`, or to delete `data/dev-server-did/did.json` and the server account on the dev PDS and then rerun.
4. Restart the AppView with `make run` (or `make run-web`); both source `.env.dev.server-account` after `.env.dev`.

Existing local communities were indexed under `hostedBy: did:web:coves.social` with `c-<name>.coves.social` handles. They stay indexed through the hosting-record migration seed, and the hosting-record sweep writes their hosting records into the dev server repo. `.coves.social` stays in `PDS_SERVICE_HANDLE_DOMAINS` and `HANDLE_WELL_KNOWN_HOSTS` for them.

Known dev changes from switching `SERVER_DID`:

- Moderation, ban, removal, restriction and classification rows and labels written under `did:web:coves.social` stop applying.
- Existing `coves.social`-domain communities no longer count as local: name collisions, `!name@domain` addresses and local-community signals treat them as remote.
- Feed generator at-uris move to the dev DID.
- The service-JWT audience becomes the dev DID; tokens minted for `did:web:coves.social` are refused.
- Labeler proxying through the dev PDS (`atproto-proxy: ...#atproto_labeler`) does not work: the document's `#atproto_labeler` is `http://127.0.0.1:8081`, which the PDS container cannot reach.
- OAuth client metadata is unaffected; it derives from `APPVIEW_PUBLIC_URL`.
- In-app sign-up handles move from `.coves.social` to `.dev-server.coves.dev`; sign-up validates handles against the domain of `SERVER_DID`.
- Dev now always has a `LABEL_SIGNING_KEY`, so it publishes signed labels, mounts the AppView's own `/.well-known/did.json`, and permits `CLASSIFIER_AUTO_LABEL_ENABLED`. At its first boot with the key it exports every active instance moderation decision as a signed label. Each boot checks that stored labels were signed by the configured key and fails if not (it re-signs them only when `LABEL_SIGNING_KEY_RETIRING` names the old key). Once labels are published, booting without `LABEL_SIGNING_KEY` fails.

## Secrets that must stay stable

Keep `OAUTH_SEAL_SECRET` and `ENCRYPTION_KEY` set in `.env.dev`. If `OAUTH_SEAL_SECRET` is unset, the server generates one per boot and every restart signs out every user, mobile sessions included. If `ENCRYPTION_KEY` is unset, it generates a random key per boot and every stored community and aggregator credential becomes unreadable at the next restart. The server logs a warning at startup for either case.

## Migrations

Migrations are goose SQL and Go files in `internal/db/migrations/`, named with a sequential three-digit prefix (`053_name.sql`), and embedded into the binary through `migrations.FS`. Create one with `goose -s -dir internal/db/migrations create name sql`; without `-s` goose uses a timestamp prefix, which breaks the ordering. Write both `Up` and `Down`. Never edit a migration that has been applied anywhere; add a new one.

`make db-migrate` and `make db-migrate-down` run `go run ./cmd/migrate up|down`, which applies the embedded migrations the same way the server does at startup. Set `MIGRATE_DSN=...` to target another database. Go backfills register with `goose.AddMigrationContext` in `init()`. The stock `goose` CLI cannot run them; apply migrations through `cmd/migrate` or the server.

## Tests

The test tiers, targets and the merge gate are in [TEST_ARCHITECTURE.md](TEST_ARCHITECTURE.md).

The test Postgres (`coves-test-postgres`) keeps its data in memory with durability off, like the CI one. Recreating the container discards everything, including the template; the next `make test-integration` rebuilds it.
