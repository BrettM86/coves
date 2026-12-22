# Coves

Coves is an open-source forum platform built on [atproto](https://atproto.com),
running live at [coves.social](https://coves.social).

This repository contains the Go AppView backend, the published `social.coves.*`
lexicon schemas, and first-party content aggregators. Coves is under active
development.

![Coves web client showing the Discover feed](docs/images/home-feed.png)

*The [coves-frontend](https://tangled.org/bretton.dev/coves-frontend) web client
powered by this AppView (see also [coves-mobile](https://tangled.org/bretton.dev/coves-mobile)
for iOS and Android).*

## Features

- **Communities** — Each community is its own AT Protocol account (`did:plc`) with
  a dedicated handle (`<name>.coves.social`), profile, subscriptions, and moderator
  roster.
- **Author-owned posts and comments** — Posts (`social.coves.community.postv2`),
  comments, and votes live in their authors' repositories, with rich text facets,
  link embeds, and image uploads. Communities publish acceptance and removal
  records to decide what appears on their surfaces.
- **Feeds and search** — Built-in feed generators (`social.coves.feed.getFeed`)
  for Discover (with per-viewer seen-post tracking), Home timeline, community
  feeds, and full-text post search.
- **Moderation and labeling** — Community moderator tools (removals, bans, NSFW
  labeling, reports, appeals), instance admin moderation, automated content
  classification, a public modlog, and signed AT Protocol label publication
  (`com.atproto.label.*`).
- **Notifications and media** — In-app notifications with grouped upvotes, an
  image proxy with format conversion, blob-reference gating, and CDN purge, plus
  deterministic default avatars.
- **Federation and aggregators** — Two-way ActivityPub federation for bridged
  threadiverse communities (Lemmy, PieFed, PyLova, and Mbin) via
  [Tidepool](https://tangled.org/bretton.dev/tidepool) (`name@host` account
  lookup, origin attribution, and bridged votes), plus first-party aggregators
  for [Kagi News](aggregators/kagi-news/README.md) and
  [Bluesky Topics](aggregators/bluesky-topics/README.md).

## How it works

```text
         XRPC APIs (reads & writes)
Client ◀────────────────────────────▶ AppView ──▶ Postgres
                                       │   ▲
                    OAuth PDS writes   │   │ Jetstream
                                       ▼   │
                                 User / Community PDS
```

Clients talk to the AppView over XRPC using a sealed session token; OAuth/DPoP
sessions stay server-side. On writes, the AppView calls PDS APIs
(`com.atproto.repo.*`) on the user's or community's Personal Data Server (PDS) —
it never writes CAR files or touches PDS internals. External clients and bridges
(like Tidepool) can also write `social.coves.*` records directly to a PDS.
Jetstream streams all commits back to the AppView, which indexes them into
PostgreSQL to serve reads.

Because posts live in their authors' repositories while communities publish
separate acceptance and removal records, authorship stays unforgeable and
communities can fork without orphaning posts, comments, or votes. See
[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) and [docs/POSTS.md](docs/POSTS.md)
for details.

## Repositories

| Repository | Purpose |
| --- | --- |
| **coves** (this repository) | Go AppView, `social.coves.*` lexicons, and aggregators |
| [coves-frontend](https://tangled.org/bretton.dev/coves-frontend) | SvelteKit web client |
| [coves-mobile](https://tangled.org/bretton.dev/coves-mobile) | Flutter mobile client |
| [tidepool](https://tangled.org/bretton.dev/tidepool) | ActivityPub ↔ atproto federation bridge |

Backend source is hosted on [Tangled](https://tangled.org/bretton.dev/coves) and
mirrored on [GitHub](https://github.com/BrettM86/coves).

## Repository layout

| Path | Contents |
| --- | --- |
| `cmd/` | AppView server (`cmd/server`) and CLI tools (migrations, lexicon validator, backfills, CI helpers) |
| `internal/core/` | Domain packages (communities, posts, comments, votes, feeds, moderation, notifications, media, classification) |
| `internal/api/` | XRPC handlers, middleware, and Chi routes |
| `internal/atproto/` | Jetstream consumers, OAuth/DPoP, PDS client, identity resolution, and `social.coves.*` lexicon JSON |
| `internal/db/` | PostgreSQL repositories and embedded Goose migrations |
| `aggregators/` | First-party content aggregators ([Kagi News](aggregators/kagi-news/README.md), [Bluesky Topics](aggregators/bluesky-topics/README.md)) |
| `tests/` | Lexicon fixtures, shared testkit, pipeline (`e2e`), and opt-in `live` suites |
| `docs/` | Subsystem notes, security model, test architecture, and deployment runbooks |
| `scripts/` | Local dev runners, CI stack orchestration, audits, backups, and aggregator setup |

## Getting started

### Prerequisites

- Git, Make, and the Go toolchain specified in [go.mod](go.mod)
- Docker and `docker-compose` (only needed for the local dev stack and
  integration/pipeline tests)

### Run the unit tests

Unit tests need no Docker services or database. Go downloads dependencies on the
first run:

```sh
git clone https://tangled.org/bretton.dev/coves
cd coves
make test
```

### Run the local stack

Start local PostgreSQL, PLC directory, PDS, Jetstream, and Mailpit, then run the
AppView (migrations apply automatically):

```sh
make dev-up
make run
```

For full-stack web development alongside `coves-frontend`, use `make run-web` with
`make web-proxy` and open `http://127.0.0.1:8080` (do not use `localhost`, which
OAuth rejects). Local emails are captured in Mailpit at `http://localhost:8025`.
See [docs/LOCAL_DEVELOPMENT.md](docs/LOCAL_DEVELOPMENT.md) for ports, OAuth
build tags, and configuration.

### Common commands

Run `make help` for the full list.

| Command | Purpose |
| --- | --- |
| `make test` | Unit tests (no Docker, no external network) |
| `make lint` | Format check and pinned `golangci-lint` |
| `make validate-lexicon` | Validate all `social.coves.*` schemas and fixtures |
| `make test-integration` | Integration tests against local Postgres (and dev PDS where required) |
| `make test-e2e` | Pipeline tests in an isolated Docker stack |
| `make ci` | Full merge gate (lint, audits, and all three test tiers in an egress-blocked stack) |

## Self-hosting, lexicons, and documentation

See the [changelog](CHANGELOG.md), [release guide](RELEASING.md) and
[shared release policy](docs/RELEASES.md) for milestones and upgrade notes.

> **Warning:** Server-to-server community federation between independent Coves
> instances is untested end-to-end. Cross-PDS firehose indexing is tested and
> federation should work in principle, but running multiple federated Coves
> instances together has not yet been verified E2E.

Production deploys via [docker-compose.prod.yml](docker-compose.prod.yml) with
configuration from [.env.prod.example](.env.prod.example) and reverse proxying
in [Caddyfile](Caddyfile). See [docs/PRODUCTION_DEPLOY.md](docs/PRODUCTION_DEPLOY.md)
for the production ops runbook, alongside
[docs/PRODUCTION_BACKUPS.md](docs/PRODUCTION_BACKUPS.md) and
[docs/PRODUCTION_HOST_MAINTENANCE.md](docs/PRODUCTION_HOST_MAINTENANCE.md).

The `social.coves.*` schemas live under
[internal/atproto/lexicon/social/coves/](internal/atproto/lexicon/social/coves/)
and are designed to be reusable by other atproto forum implementations. See
[docs/LEXICON_PUBLISHING.md](docs/LEXICON_PUBLISHING.md) for the publishing
runbook and [tests/lexicon-test-data/README.md](tests/lexicon-test-data/README.md)
for schema fixtures.

Browse the full [documentation index](docs/README.md) for subsystem notes and
runbooks, including:

- [Architecture](docs/ARCHITECTURE.md) — package layering, startup, background jobs, and configuration
- [Local development](docs/LOCAL_DEVELOPMENT.md) — dev stack, ports, and local identity
- [Test architecture](docs/TEST_ARCHITECTURE.md) — test tiers, testkit, and CI enforcement
- [Security model](docs/SECURITY_MODEL.md) — auth, write-path, and firehose trust boundaries
- [Production deploy](docs/PRODUCTION_DEPLOY.md) — Docker Compose projects, Caddy routing, and ops

## Contributing, community, and security

- **Contributing**: Read [CONTRIBUTING.md](CONTRIBUTING.md) before opening a pull request.
- **Issues**: Report bugs or propose changes on the [Tangled issue tracker](https://tangled.org/bretton.dev/coves/issues).
- **Community**: Questions, feedback, and meta discussion happen in [c/coves](https://coves.social/c/coves).
- **Security**: Report suspected vulnerabilities privately using [SECURITY.md](SECURITY.md) — do not open public issues for security bugs.

## License

Coves is licensed under the GNU Affero General Public License, version 3.
See [LICENSE](LICENSE) for the full text.
