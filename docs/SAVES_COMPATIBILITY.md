# Private saves: Spaces compatibility baseline

**Status 2026-12-24: schemas defined locally, publication and rollout on
hold.** The approved Indigo upgrade is in, and the five saves Lexicons load and
validate locally. Nothing is published, no DNS changed, and enrollment and
access stay off. Publication waits for operator review of the runbook's
saves step; rollout waits for the hosted-provider gates. This is local evidence
for the [PRD](PRD_SAVES.md#release-gates), not approval to publish or roll out.

## Current evidence (2026-12-24)

**Pins.** Original pin Indigo `a20146f0f81d` (every historical result below)
→ current pin `v0.0.0-20261130212241-c6fa5eee6ba5`. Only Indigo and its two
sums changed; no SDK, Go directive or other module.

**Schemas.** On the current pin the [schema tests](../tests/saves_lexicon_test.go)
validate representative records, exchanges and viewer states.
`@atproto/lex-document` 0.2.3 distinguished all 6 valid and 12 invalid
upstream controls and accepted all seven local files (the five saves files
plus the post and comment defs). goat v0.2.11 rejects a Space without a title
(`space-no-title`), so `feed.saves` carries the nonempty title `Private saves`.

**Refresh.** The explicitly narrowed refresh probe, rerun on the current pin,
passed: only `atproto` remains. The original pin kept the Space scope. The
probe is an overlay, not a committed test.

**Provider** (disposable, PDS 0.7.3, Indigo `c6fa5eee6ba5`, daemon and SDK
`7916fc1dad44`):

* Six clean natural renewals: five withdrawal/re-enrollment soaks and one
  no-withdrawal control converged. A deliberately disconnected consumer
  reproduced the missing-delete symptom; SDK replay recovered the exact
  delete. The original failed gate run remains **unexplained**; no root-cause
  fix is claimed.
* Only the current pin builds `NewAtprotoClientAttestation`; the original
  fails to compile it.
* `listSpaces` needs a wildcard grant and returns 403 for an owner grant. Use
  exact `getSpace` on `self`. Competing personal creates: one succeeds, the
  other gets `SpaceAlreadyExists`, and both reopen the same Space.
* A same-TID create is rejected. A stale delete retried after a re-save
  leaves the newer save.
* With a published custom schema the PDS reports validation `unknown`, and
  `validate:true` rejects the record. **Publication does not mean the PDS
  enforces the schema.** Coves must validate writes and imports itself.

Limitations that still hold:

* Indigo still accepts a Space with an empty title, and goat still accepts a
  non-main Space. Publication preflight requires both the independent
  `@atproto/lex-document` check and a Space-aware goat; neither Go tool is
  sufficient alone.
* Local schema validation does not check personal policy, owner authority or
  writer, record keys or immutability, DID-only subject authority, or
  undeclared snapshot/CID properties. The runtime tasks enforce those.
* Refresh logging and persistence of narrowed scopes still need review.
* Nothing is published and no DNS changed. The runbook's saves step and
  `--include-bookmark` delegation wait for operator review. Hosted and
  external providers are still unverified, and enrollment stays off.

## Historical baseline (2026-12-23, original pin)

Everything from here to the end of this document records the 2026-12-23
baseline on the original pin, before the upgrade and schemas, including the
final decision list. “Pin” there means `a20146f0f81d` and “candidate” means
the current pin. Read it as history; the current state is above.

### What worked and where

“Supported” means only the operation in that row, on the named graph. The two
committed [T0 tests](../tests/saves_compatibility_test.go) exercise real pinned
libraries with disposable identities. Other rows describe separate experiments;
the suite does not assert that an incompatibility must persist.

| Boundary | Result | Observation and limit |
| --- | --- | --- |
| Space document → pinned Indigo / installed goat | **Incompatible** | Indigo rejects both valid and invalid examples at JSON decode (`unexpected schema type: space`). Installed goat v0.2.8, built with a different Indigo, also fails to parse the upstream example. No schema check or publication follows from this. |
| Candidate Indigo / rebuilt goat | **Incompatible as sole validators** | Candidate admits even an empty title. Rebuilt goat catches it but accepts an invalid non-main Space and rejects a valid omitted title. See cases below. |
| Web and mobile start → pushed authorization request (PAR) | **Supported in a configured test client** | Both Coves handler starts sent the exact owner read scope and saved the resolved DID. Normal login requests only base scopes. There is no opt-in upgrade demonstrated here. |
| Shared backend OAuth callback | **Supported for initial exchange** | `TestSavesOAuthOwnerSpaceScopeCallback` checks PAR scope, hint and redirect, then the bound owner and actual full or reduced grant. A different subject yields no session. A reduced grant yields an ordinary session, **not** permission to use saves. |
| Explicitly narrowed refresh | **Incompatible on pin** | Reply `scope: atproto` left the Space grant in `ClientSession.Data.Scopes`. Candidate retained only `atproto`. Neither result proves subject revalidation, safe persistence, logout fencing or continuing consent. |
| Coves → PDS delegation and renewal request | **Supported on pin for transport** | The resumed owner session sends two authenticated `getDelegationToken` queries for the exact owner Space and decodes distinct proofs. The reduced session can still send the query; the TLS peer denies it with 403 and no proof. Indigo does not enforce the grant here. |
| Daemon → authority registration and renewal | **Supported upstream only** | Local peers exercised `authorizeSpaceSync`, whole-Space versus `read_self`, credential replacement with in-flight handles, renewal and invalid proof/credential rejection. One exchange fixture uses a bearer stand-in and reuses proof; it does not establish single use or provider attestation. |
| Authority → daemon callbacks | **Supported upstream only** | Only the daemon receives `com.atproto.space.confirmRegistration` and `com.atproto.space.notifySpaceUpdate`, not the Coves OAuth callback. Known Space token echoed; invalid notifications, wrong-Space tokens and enrollment hints without authority do not admit work. Public HTTPS reachability, port, certificate and provider callbacks unverified. |
| Private archive row and live frames | **Supported for fixture decoding** | `TestSavesJetstreamSpacesCaptures` checks literal scope, writer, outer sequence, time, revision, keys and record CIDs. Fractional sequence fails. Generic AT data decoding is not protocol validation, authorization, archive consumption or bookmark indexing. |
| Private transport and restart | **Supported upstream only** | Local SDK tests covered segment/block reads, compressed live delivery, scoped reset, backfill, restart, changed archive identity, malformed frames, incompatible headers and no public fallback. No Coves checkpoint transaction or withdrawal barrier tested. |
| Hosted and external providers | **Unverified** | Local image incompatible; running production image and configuration not inspected. No accounts, publication, resolution, remote writes or real delegation attempted. |

### Reproduce the 2026-12-23 evidence

Start from Coves base `e4bd99d112a0ba10fd56dbdd176508d693a4a61e` plus
the tests and fixtures in this change. Go `1.27`, toolchain `go1.27.4`, tested
on `go1.27.4 linux/amd64`. From the Coves root, with the modules cached:

```sh
go list -mod=readonly -m github.com/bluesky-social/indigo
GOPROXY=off go test -mod=readonly -count=1 -v tests/saves_compatibility_test.go
```

Use disposable checkouts and modfiles for the rest. The PRD's moving ATProtocol
links are compared here at [atproto ffb1c16a9db8ce50130efab334747d501015afb2](https://github.com/bluesky-social/atproto/tree/ffb1c16a9db8ce50130efab334747d501015afb2).
Use [jetstream-spaces 7916fc1dad4476a09818550f9e52c7899ec26946](https://github.com/bluesky-social/jetstream-spaces/tree/7916fc1dad4476a09818550f9e52c7899ec26946)
for **both** code and the PRD's `docs/JETSTREAM_SPACES_APP_GUIDE.md` and
`docs/SECURITY_BOUNDARY.md`. Below, `$AT`, `$JS` and `$GOAT` are absolute paths
to those checkouts and [goat v0.2.8](https://github.com/bluesky-social/goat/tree/d2ec65acb0fbeb815a1fa56186ec059edcb356a4)
(`d2ec65acb0fbeb815a1fa56186ec059edcb356a4`); `$P` is an empty absolute scratch directory.

### Go graphs and exact changes

The guide revision's daemon declares Go `1.27.3` and the candidate Indigo.
The Coves graph does not provide `indigo/atproto/spaces/lthash` or the daemon
client. Running a separate daemon does **not** require importing its SDK.

```sh
candidate=github.com/bluesky-social/indigo@v0.0.0-20261130212241-c6fa5eee6ba5
cp go.mod "$P/candidate.mod"; cp go.sum "$P/candidate.sum"
go get -modfile="$P/candidate.mod" "$candidate"
go build -modfile="$P/candidate.mod" ./...
cp "$P/candidate.mod" "$P/sdk.mod"; cp "$P/candidate.sum" "$P/sdk.sum"
sdk=github.com/bluesky-social/jetstream-spaces
go mod edit -modfile="$P/sdk.mod" -replace="$sdk=$JS"
go get -modfile="$P/sdk.mod" "$sdk/appclient@v0.0.0" "$sdk/jetstream@v0.0.0"
go build -mod=mod -modfile="$P/sdk.mod" ./... "$sdk/appclient" "$sdk/jetstream"
for m in go.mod "$P/candidate.mod" "$P/sdk.mod"; do
  GOPROXY=off go test -mod=readonly -modfile="$m" -count=1 ./tests ./internal/atproto/oauth ./internal/atproto/pds
done
```

Both builds and all three targeted runs passed. Compare each scratch pair with
`diff -u go.mod "$P/sdk.mod"` and `diff -u go.sum "$P/sdk.sum"` (likewise for
`candidate`). No project pins changed.

* **Indigo only:** `v0.0.0-20261106080107-a20146f0f81d` → `v0.0.0-20261130212241-c6fa5eee6ba5`;
  two sums added (module and go.mod), none removed. No other changes.
* **Optional SDK:** relative to the original graph, same Indigo change, `go 1.27` →
  `1.27.3`, unchanged toolchain, local replacement at the guide SHA (`v0.0.0`
  is not a release). 62 sums added in total, none removed; `-mod=mod` allowed
  the missing goautoneg sum in this copy. Other version changes and additions:

```text
github.com/multiformats/go-multihash v0.2.3 -> v0.3.0
github.com/whyrusleeping/cbor-gen v0.2.1-0.20241030202151-b7a6831be65e -> v0.3.1
golang.org/x/sync v0.24.0 -> v0.25.0
github.com/golang-jwt/jwt/v5 v5.3.1 -> v5.4.0
github.com/prometheus/client_golang v1.17.0 -> v1.25.0
github.com/prometheus/client_model v0.5.0 -> v0.6.3
github.com/prometheus/common v0.45.0 -> v0.72.0
golang.org/x/crypto v0.58.0 -> v0.59.0
golang.org/x/sys v0.49.0 -> v0.50.0
golang.org/x/text v0.43.0 -> v0.44.0
lukechampine.com/blake3 v1.4.1 -> v1.5.3
+ github.com/bluesky-social/gttp v0.1.2
+ github.com/bluesky-social/jetstream-spaces v0.0.0
+ github.com/cockroachdb/crlib v0.0.0-20241112164430-1264a2edc35b
+ github.com/cockroachdb/errors v1.14.0
+ github.com/cockroachdb/logtags v0.0.0-20230118201751-21c54148d20b
+ github.com/cockroachdb/pebble/v2 v2.1.7
+ github.com/cockroachdb/redact v1.1.5
+ github.com/coder/websocket v1.8.15
+ github.com/getsentry/sentry-go v0.46.0
+ github.com/jcalabro/atmos v0.8.0
+ github.com/jcalabro/gloom v0.1.0
+ github.com/jcalabro/gt v0.0.14
+ github.com/klauspost/compress v1.20.5
+ github.com/kr/pretty v0.3.1
+ github.com/kr/text v0.2.0
+ github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822
+ github.com/pkg/errors v0.9.1
+ github.com/rogpeppe/go-internal v1.14.1
+ github.com/zeebo/xxh3 v1.1.0
```

### Schema probes (not passing compatibility tests)

Use the `.lexicon` objects named `space with empty collections` (valid) and
`space with empty title` (invalid) from `$AT/packages/lex/lex-document/tests/lexicon-{valid,invalid}.json`,
respectively. For each, `json.Unmarshal` into Indigo `atproto/lexicon.SchemaFile`,
then `sf.CheckSchema()` and `lexicon.NewBaseCatalog().AddSchemaFile(sf)`, stopping
at the first error. Require success only for the valid case. The pin fails that
case at decode; the candidate passes **all three steps for both**, failing the
negative control. Do not treat a successful build as a fix.

```sh
go version -m "$(command -v goat)"
goat lex lint "$AT/packages/lex/lex/lexicons/com/example/space.json"
go -C "$GOAT" get "$candidate"
go -C "$GOAT" build -mod=mod -o "$P/goat-candidate" .
go version -m "$P/goat-candidate"
```

Installed goat uses Indigo `v0.0.0-20261013002844-ce54c42cbda9`. Rebuilding
the tag replaced that with the candidate, moved `go.opentelemetry.io/otel`,
`otel/metric` and `otel/trace` from v1.45.0 to v1.47.0 and added `otel/log`
v1.47.0 (missing sum without `-mod=mod`). Run `"$P/goat-candidate" lex lint`
on each Space `.lexicon` object separately, not the enclosing array. Basic Space
and empty collections passed; missing collections, non-NSID collection, missing
key and invalid key failed. `space-no-title` failed both empty and absent titles
despite the latter being valid. `space as non-main definition` incorrectly passed.

### OAuth and private transport probes

The TLS test adapts the guide's wildcard example using the owner boundary in
`demo/trailfeed/auth_scope_test.go`: `atproto` plus
`space:com.example.board?authority=self&skey=self&action=read`. This tests
transport of a whole-Space read request, not write, creation or management rights.
To repeat the extra probes in a disposable Go test overlay in `internal/atproto/oauth`:

1. For each of `startScopeWebLogin` and `startScopeMobileLogin`, create
   `newScopeLoginFixture(t)`, set both `Client.Config.Scopes` and
   `Client.ClientApp.Config.Scopes` to that pair, and add the test's owner DID
   as `alice.example.com` at `https://pds.example.net`. Start by handle; check
   `PARScopes()` and `SavedAccountDIDs(t)` for exactly that pair and DID.
2. Give Indigo `ClientSession` the same public config, owner, scopes, a dummy
   refresh token, generated P-256 DPoP key and `httptest.NewTLSServer` client.
   Set both auth server URL and token endpoint to the peer. Return HTTP 200 JSON
   with dummy access and refresh tokens, `token_type: DPoP`, `expires_in: 3600`,
   same `sub` and `scope: atproto`. After `RefreshTokens`, require only `atproto`.
   Run `go test -count=1 -overlay=overlay.json ./internal/atproto/oauth` with
   each modfile. Review candidate `atproto/auth/oauth/session.go:184–190` for
   logging old/new scopes before adoption. Coves' missing-scope warning in
   `handlers.go` is not an authorization check.

The committed callback test adapts the PDS half of the upstream `spaces/auth_test.go`
case `TestExplicitDelegationAndExchangeUseCallerClientsAndSigners`. It uses
`ResumeSession` → `APIClient().Get` → `ClientSession.DoWithAuth` on the Coves pin.
The peer checks the DPoP authorization value, presence of a proof header and exact
`space` query. The second reply models a new delegation under the same grant,
not OAuth refresh. The peer does not validate signatures, and this does not test
the private broker, membership rechecks, single use or confidential attestation.

The upstream runs used the daemon's own graph, not the Coves pin. Reproduce the
key cases from the 57 passing upstream tests with:

```sh
go -C "$JS" test -count=1 ./jetstream ./internal/core ./demo/trailfeed ./appclient ./spaces ./jetstream/internal/subscribe \
  -run '^Test(SpacesClientArchiveAndCompressedLive|SpacesDoesNotDiscoverOrFallBackToPublic|RawBlockHeaderAndBodyVersionFailuresSurfaceOnce|DecodeLiveFrameMalformed|AuthorizationAcceptance(BackfillAndRestart|InvalidProofsAndBroker|CredentialRejectedAndInvalid)|ArchiveIdentitySurvivesRestartAndChangesWithStorage|WorkerRenewsRegistrationAndCredentialWithoutReplacingInFlightHandle|ConfirmRegistrationEchoesOnlyKnownSpaceToken|ReceiverRejectsInvalidNotificationsWithoutAdmittingWork|TrailfeedOAuthScopes|AuthorizationCallbackLifetime|ScopeAllowsSpaceReadBoundaries|ExplicitDelegationAndExchangeUseCallerClientsAndSigners|AuthorizationRegistersNotifyAndReturnsSpaceRevision|AggregateSubscriptionRejectsForeignOrigin)$'
```

To regenerate [the three fixtures](../tests/testdata/saves), in a disposable
copy of `$JS/jetstream/scoped_protocol_test.go` import `os` and insert this
immediately before `dir := t.TempDir()` in `TestSpacesClientArchiveAndCompressedLive`:

```go
if tc.filtered && tc.mode == "segment" {
    for _, i := range []int{1, 6, 8} {
        frame, err := subscribe.EncodeV2(&rows[i])
        require.NoError(t, err)
        require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("CAPTURE_DIR"), strconv.Itoa(i+1)+".json"), frame, 0600))
    }
}
```

```sh
CAPTURE_DIR="$P" go -C "$JS" test -count=1 ./jetstream -run '^TestSpacesClientArchiveAndCompressedLive$'
for n in 2 7 9; do cmp "$P/$n.json" "tests/testdata/saves/$n.json" || exit 1; done
```

`2.json` serializes an archive input row, **not raw segment bytes**. `7.json`
and `9.json` are live rows before compression. The writer `did:plc:author`
differs from the board authority; these are not eligible personal bookmarks.
`same-original-key` at 2 and `after-live-reset` at 9 share a record CID but
are different identities. The scoped sync at 7 has nested `seq: 0`; use the
outer sequence, not that zero. Changing 7 to 7.5 fails decoding. Get `archiveId`
separately from status; never reuse the cursor on replacement storage.

### Local PDS and required decisions (2026-12-23)

`docker-compose.prod.yml` matches the PRD tag. The locally cached image ID was
`sha256:545c48136098a211cc38dc7617910ceb8e419ae1ed41ed8586289677f01f4372`,
labelled bluesky-social/pds `5aeb1a41477f1112fc7793d6be1c833b9292e83c`
(`0.4.5044`). Its packaged `@atproto/pds` was **0.5.44**. The API index listed
only admin, identity, moderation, repo, server, sync and temp. No matching
Space handlers appeared in compiled JS. Inspect without starting a PDS:

```sh
image=coves/pds:0.4.5044-longhandles-4
docker image inspect --format '{{.Id}} {{json .Config.Labels}}' "$image"
docker run --pull=never --rm --network none --read-only --entrypoint sh "$image" -c '
  cd /app/node_modules/.pnpm/@atproto+pds@0.5.44/node_modules/@atproto/pds || exit 2
  grep version package.json; cat dist/api/com/atproto/index.js
  find dist -name "*.js" -exec grep -El "createSpace|getDelegationToken|authorizeSpaceSync" {} +'
```

Decision list as of 2026-12-23 (historical; items 1–3 were exercised by the
disposable provider run summarized above, item 4 remains open). Before
proceeding, require a human to review sanitized results and approve the
tooling, dependency and provider path:

1. Select a validator and publisher that distinguish the upstream cases. Verify
   disposable NSID publication and independent resolution. Choose a refresh
   path that cannot preserve removed authority. Do not adopt the SDK graph just
   to deploy the daemon.
2. On a real Spaces-capable test PDS with a disposable account, verify both
   upgrades, reduced grants, mismatched DID, discovery and competing personal
   creates, writes, exact-key reads and deletes. At the ATProtocol revision above,
   `lexicons/com/atproto/space/deleteRecord.json` takes `space`, `repo`,
   `collection`, `rkey` and no expected CID. Exercise stale retries after re-save.
3. With a matching daemon, verify fresh single-use proofs, current membership
   and grant checks, confidential-client attestation where required, renewal,
   expiry and confirmed withdrawal. Expose only `confirmRegistration` and
   `notifySpaceUpdate` on stable HTTPS port 443. Verify private delivery,
   decoding, backfill barriers, restart and archive replacement.
4. Stage the actual hosted build and configuration. If incompatible, review a
   separate upgrade preserving Coves patches and rehearse recovery per the
   [deployment gate](PRD_SAVES.md#deployment-verify-the-production-pds-before-enabling-saves).
   Check external providers independently. No public or local-only fallback.
