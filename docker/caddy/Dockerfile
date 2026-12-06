# Production Caddy with the Cloudflare DNS plugin, built from the official
# Docker Official Image rather than pulled from a third-party registry.
#
# Why: this container terminates TLS for every host we serve and holds both
# Cloudflare DNS tokens. A mutable third-party tag (the previous
# ghcr.io/slothcroissant/caddy-cloudflaredns:latest) meant anyone who could
# push that tag could ship a Caddy that intercepts all traffic. Building it
# here narrows trust to the official caddy image (pinned by digest) plus the
# caddy-dns/cloudflare Go module (pinned to a tag; Go's sumdb verifies it).
# mholt/caddy-ratelimit (pinned to a tag the same way) adds the rate_limit
# directive that limits the PDS's hosted sign-in and forgot-password
# submissions, which the PDS itself leaves unlimited (see the
# `pds.coves.me, coves.me` block in the Caddyfile).
#
# Upgrading: bump the caddy version + BOTH digests together (resolve with
# `docker buildx imagetools inspect caddy:<ver>` and `caddy:<ver>-builder`),
# bump the plugin tags if newer ones exist and the CADDY_VERSION default in
# docker-compose.prod.yml, then `docker compose -f docker-compose.prod.yml build caddy`
# and `up -d --no-deps caddy`. Certs/ACME state live in the caddy-data volume and
# survive the recreate.

FROM caddy:2.11.9-builder@sha256:cda07fe9d82728c7ac44d844306d435e98131423dc7b114f05a8a8ecfff94707 AS builder

RUN GOTOOLCHAIN=go1.27.4 xcaddy build \
    --with github.com/caddy-dns/cloudflare@v0.2.4 \
    --with github.com/mholt/caddy-ratelimit@v0.1.0

FROM caddy:2.11.9@sha256:4851e54a46b206517c574821bb5cc67f170d2156041e9fbc4c9193b45e84a75b

COPY --from=builder /usr/bin/caddy /usr/bin/caddy
