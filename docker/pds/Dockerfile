# Coves PDS: the stock Bluesky PDS with patches to its handle checks for
# accounts on its own service domains.
#
# Why: the AppView creates every community with one
# com.atproto.server.createAccount on its real handle <name>.<instance domain>,
# and a community name can be on the PDS reserved-name list (news, nba, ...)
# or longer than the stock 18-character label limit. Every handle on this
# PDS gets a 24-character label cap instead of 18 (community names and user
# handles are 3 to 24 characters). Only a createAccount carrying the PDS admin
# credentials (basic auth admin:<PDS admin password>) gets the reserved-name
# bypass and the 63-character cap. Invite codes alone are not a trust boundary:
# hand-minted invites (aggregator accounts) and a dev or self-hosted PDS with
# invites off would otherwise let anyone take a reserved or long handle.
#
# 1. handle/index.js: ensureHandleServiceConstraints allows labels up to 63
#    characters (the DNS label maximum) when allowReserved is true; otherwise
#    the limit is 24 (stock: 18).
# 2. account-manager/account-manager.js: normalizeAndValidateHandle takes a new
#    allowServiceReserved option that passes allowReserved to
#    ensureHandleServiceConstraints (skip the reserved list, 63-character cap)
#    without skipping the slur check, which stays gated on allowAnyValid only.
# 3. api/com/atproto/server/createAccount.js: a request whose Authorization
#    is Basic is verified with the PDS's own admin check
#    (ctx.authVerifier.adminToken); a wrong user or password gets 401
#    AuthRequired, as on the admin endpoints. Any other request (none, or a
#    Bearer service-auth token) goes through the stock
#    userServiceAuthOptional. The local-PDS createAccount passes
#    allowServiceReserved only when the request carried the admin credentials.
#
# The admin com.atproto.admin.updateAccountHandle (allowAnyValid) also gets the
# 63-character cap. com.atproto.identity.updateHandle and the OAuth sign-up
# path (oauth-store.js verifyHandleAvailability) call normalizeAndValidateHandle
# without either option, so they keep 3-24 characters and the reserved-name
# list. createAccount without the admin credentials behaves as stock apart
# from the 24-character cap.
#
# The base image digest is pinned here, not in the Compose files. Upgrading:
# bump the tag + digest below (resolve with
# `docker buildx imagetools inspect ghcr.io/bluesky-social/pds:<tag>`), check
# the @atproto/pds version in PDS_DIST, bump the coves/pds image tag in
# the Compose files, then `docker compose -f docker-compose.prod.yml build pds`
# and `up -d --no-deps pds`. If the build fails on the patch guard, upstream
# changed the line and the patch has to be redone against the new source.
FROM ghcr.io/bluesky-social/pds:0.4.5044@sha256:26ac2c219014bed23e68db7fd37df10766bf6733cb2269e457f9a57d2d5b1fbc

# The only copy of @atproto/pds loaded at runtime (the .js.map files beside
# its modules are source maps, not code).
ARG PDS_DIST=/app/node_modules/.pnpm/@atproto+pds@0.5.44/node_modules/@atproto/pds/dist
ARG PDS_HANDLE_JS=${PDS_DIST}/handle/index.js

# Guards for patch 1: the function must still take allowReserved (true only
# for the admin rename and, after patches 2 and 3, admin-credentialed
# createAccount), the stock 18-character length line must be found exactly
# once before and the patched (63 admin / 24 everyday) line once after,
# and the patched module must still parse.
RUN set -eu; \
    signature='export const ensureHandleServiceConstraints = (handle, availableUserDomains, allowReserved = false) => {'; \
    if [ "$(grep -c -F "$signature" "$PDS_HANDLE_JS" || true)" != "1" ]; then \
      echo "pds patch guard: ensureHandleServiceConstraints no longer has the expected allowReserved signature in $PDS_HANDLE_JS" >&2; \
      exit 1; \
    fi; \
    original='if (front.length > 18) {'; \
    patched='if (front.length > (allowReserved ? 63 : 24)) {'; \
    count="$(grep -c -F "$original" "$PDS_HANDLE_JS" || true)"; \
    if [ "$count" != "1" ]; then \
      echo "pds patch guard: expected the original length check once in $PDS_HANDLE_JS, found ${count:-0}" >&2; \
      exit 1; \
    fi; \
    sed -i 's/if (front\.length > 18) {/if (front.length > (allowReserved ? 63 : 24)) {/' "$PDS_HANDLE_JS"; \
    count="$(grep -c -F "$patched" "$PDS_HANDLE_JS" || true)"; \
    if [ "$count" != "1" ]; then \
      echo "pds patch guard: expected the patched length check once in $PDS_HANDLE_JS, found ${count:-0}" >&2; \
      exit 1; \
    fi; \
    if grep -q -F "$original" "$PDS_HANDLE_JS"; then \
      echo "pds patch guard: original length check still present after patch" >&2; \
      exit 1; \
    fi; \
    node --check "$PDS_HANDLE_JS"

# Guards for patches 2 and 3: each original line must be found exactly once,
# the patched line exactly once afterwards with the original gone, the slur
# check must still be gated on allowAnyValid alone, the reserved-list check in
# handle/index.js must still exist, the OAuth sign-up path must still call
# normalizeAndValidateHandle without options, and each patched module must
# still parse.
RUN set -eu; \
    patch_once() { \
      file="$1"; original="$2"; patched="$3"; \
      count="$(grep -c -F "$original" "$file" || true)"; \
      if [ "$count" != "1" ]; then \
        echo "pds patch guard: expected the original line once in $file, found ${count:-0}: $original" >&2; \
        exit 1; \
      fi; \
      node -e 'const fs = require("fs"); const [file, original, patched] = process.argv.slice(1); fs.writeFileSync(file, fs.readFileSync(file, "utf8").split(original).join(patched));' "$file" "$original" "$patched"; \
      count="$(grep -c -F "$patched" "$file" || true)"; \
      if [ "$count" != "1" ]; then \
        echo "pds patch guard: expected the patched line once in $file, found ${count:-0}: $patched" >&2; \
        exit 1; \
      fi; \
      if grep -q -F "$original" "$file"; then \
        echo "pds patch guard: original line still present in $file after patch: $original" >&2; \
        exit 1; \
      fi; \
    }; \
    account_manager="$PDS_DIST/account-manager/account-manager.js"; \
    create_account="$PDS_DIST/api/com/atproto/server/createAccount.js"; \
    auth_verifier="$PDS_DIST/auth-verifier.js"; \
    if [ "$(grep -c -F "return { credentials: { type: 'admin_token' } };" "$auth_verifier" || true)" != "1" ]; then \
      echo "pds patch guard: adminToken no longer returns credentials of type admin_token in $auth_verifier; the createAccount gate below depends on it" >&2; \
      exit 1; \
    fi; \
    patch_once "$account_manager" \
      'async normalizeAndValidateHandle(handle, { did, allowAnyValid = false, } = {}) {' \
      'async normalizeAndValidateHandle(handle, { did, allowAnyValid = false, allowServiceReserved = false, } = {}) {'; \
    patch_once "$account_manager" \
      'ensureHandleServiceConstraints(normalized, this.serviceHandleDomains, allowAnyValid);' \
      'ensureHandleServiceConstraints(normalized, this.serviceHandleDomains, allowAnyValid || allowServiceReserved);'; \
    slur='if (!allowAnyValid && hasExplicitSlur(normalized)) {'; \
    count="$(grep -c -F "$slur" "$account_manager" || true)"; \
    if [ "$count" != "1" ]; then \
      echo "pds patch guard: expected the slur check gated on allowAnyValid once in $account_manager, found ${count:-0}" >&2; \
      exit 1; \
    fi; \
    reserved='if (!allowReserved && reservedSubdomains[front]) {'; \
    count="$(grep -c -F "$reserved" "$PDS_HANDLE_JS" || true)"; \
    if [ "$count" != "1" ]; then \
      echo "pds patch guard: expected the reserved-list check gated on allowReserved once in $PDS_HANDLE_JS, found ${count:-0}" >&2; \
      exit 1; \
    fi; \
    oauth_store="$PDS_DIST/account-manager/oauth-store.js"; \
    oauth_call='const normalized = await this.accountManager.normalizeAndValidateHandle(handle);'; \
    count="$(grep -c -F "$oauth_call" "$oauth_store" || true)"; \
    if [ "$count" != "1" ]; then \
      echo "pds patch guard: expected OAuth sign-up to call normalizeAndValidateHandle without options once in $oauth_store, found ${count:-0}" >&2; \
      exit 1; \
    fi; \
    if grep -q -F 'allowServiceReserved' "$oauth_store"; then \
      echo "pds patch guard: $oauth_store passes allowServiceReserved" >&2; \
      exit 1; \
    fi; \
    patch_once "$create_account" \
      'auth: ctx.authVerifier.userServiceAuthOptional,' \
      'auth: (reqCtx) => (/^basic /i.test(reqCtx.req.headers.authorization ?? "") ? ctx.authVerifier.adminToken(reqCtx) : ctx.authVerifier.userServiceAuthOptional(reqCtx)),'; \
    patch_once "$create_account" \
      ': await validateInputsForLocalPds(ctx, input.body, requester);' \
      ': await validateInputsForLocalPds(ctx, input.body, requester, auth.credentials?.type === "admin_token");'; \
    patch_once "$create_account" \
      'const validateInputsForLocalPds = async (ctx, input, requester) => {' \
      'const validateInputsForLocalPds = async (ctx, input, requester, isAdmin = false) => {'; \
    patch_once "$create_account" \
      'const handle = await ctx.accountManager.normalizeAndValidateHandle(input.handle, { did: input.did });' \
      'const handle = await ctx.accountManager.normalizeAndValidateHandle(input.handle, { did: input.did, allowServiceReserved: isAdmin });'; \
    node --check "$account_manager"; \
    node --check "$create_account"
