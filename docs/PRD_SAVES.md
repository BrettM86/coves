# PRD: Private saves

People can save posts and comments privately on web or mobile and find them later on either device. Each account owns its bookmarks in a personal AT Protocol Space. With explicit consent, Coves keeps a private archive and a PostgreSQL index so opening a feed never requires fetching bookmarks from the user's PDS.

**Status:** Backend implemented, launch blocked. [Stage 16](#stage-16-private-spaces-end-to-end) records the current decisions and remaining release gates. It supersedes earlier pilot notes.

## One account has one library across compatible instances

The library belongs to the user's DID. A client authenticates to its chosen AppView and calls that instance's XRPC endpoints. The backend handles OAuth, writes to the user's PDS and serves reads from its own index. No client needs PDS credentials, and no AppView needs to trust or contact another AppView to sync bookmarks.

| Scenario | Required outcome |
| --- | --- |
| Web and mobile use A | Both use A's index. Each session must have approved Saves at sign-in. Consent to background sync on A does not authorize every session bearing that DID. |
| The same DID signs in to B | B sees no saves until the owner approves Saves at sign-in on B. B then discovers the same Space, imports its history and subscribes independently. No second Space, shared database or public relay of bookmarks. |
| A saves, B unsaves | The PDS holds the shared records. Each authorized AppView eventually reflects the change, even if one was offline. Local moderation or missing content can produce different views of the same bookmark. |
| All access for A is revoked at the provider | **Target:** On confirmation, A stops serving and syncing saves and queues local erasure. **Today:** A receives no such confirmation. A rejected refresh does not trigger erasure. Local cleanup follows confirmed Space or account deletion or the latest authorized session expiry on A. B continues under its own grant. Unsave, by contrast, removes the observed bookmark records from the PDS for all instances. |
| A third-party client connects | It must support that AppView's OAuth sign-in and the three XRPC methods. A compatible app writing directly to the same Space must follow the record identity rules below. A different DID has a different library. |

Bind sessions, pending changes, responses and caches to the AppView origin and account. Never forward tokens, cursors or save versions to another instance. Discard late responses after a switch and clear private state on logout. Switching instances starts a new authorization check. Follow the [sign-in contract](SAVES_AUTHORIZATION.md) on each supported AppView; the Lexicons alone do not standardize login.

## A save is a private shortcut to live content

Save lets someone return to a useful answer without voting, replying or signaling interest to anyone else. Saving never changes ranking, sends a notification, exposes a count or appears in profiles, activity feeds, public search, moderation tools or the public firehose. V1 excludes folders, notes, sharing, offline copies and private communities.

1. Offer **Save** on visible posts and comments wherever their normal actions appear. Signed-out users can sign in and return to the item. If signed in without Saves permission, sign in again and approve it. Do not replay the action.
2. An authorized tap works immediately without another prompt. Find or create the user's personal Space and attempt the save. Show **Saved** with an accessible pressed state and **Unsave** action. A second save of the same item does not move it to the top. Saving again after removal does.
3. Open **Saved** from account navigation. Default to **All**, with **Posts** and **Comments** filters, newest save first. A post opens its thread; a comment opens in context. Support keyboard and screen-reader actions. Keep state consistent across repeated cards, thread views and the Saved list.
4. Resolve the current version under the viewer's usual visibility, block, moderation and content-warning rules. Edits follow the original URI. For deleted, locally unknown or inaccessible targets show only “Item unavailable” and **Unsave**, without an excerpt, author, thumbnail or reason. Recheck on later reads. A failed database or visibility check is a retryable error, never proof of removal. Unsave never requires access to the target.

| Situation | What the person sees |
| --- | --- |
| First import or recovery | “Syncing saves…” with retry on failure. Never show an empty library merely because import has not finished. |
| Complete, empty library | “No saves yet. Save a post or comment to find it here.” Distinguish an empty filter from an empty library. |
| PDS lacks Spaces | “Your account provider doesn’t support private saves yet.” Never fall back to a public record or a Coves-only save. |
| Write in progress | Show the intended state immediately across all views of the item. Serialize actions per item and ignore stale feed responses. |
| Definite rejection | Undo the optimistic change and offer a new user action. |
| Timeout, `OutcomeUnknown` or `StaleVersion` | Show “Checking save…” and refresh through the AppView. Never report a timeout as failure or automatically resend. Wait for refreshed state and a new explicit action; Unsave needs the current version. |
| Sync delayed, authorization still valid | Mark the last indexed list as updating. Keep confirmed local changes visible until reconciled. A saves outage must not break feeds, threads, voting or sign-in. |

## Consent covers both Coves copies

Approving the owner-only Saves permission during ordinary OAuth sign-in authorizes the named instance to sync existing and future saves for the account, even while the app is closed. It keeps a private archive and database copy. The provider and authorized apps can read the originals. Saves are not end-to-end encrypted. Disclose retention, including residual copies and backups. Neither web nor mobile requires a Settings link. No separate Coves prompt or action handoff.

Keep the base `oauthScopes()` unchanged. On a configured AppView request the exact scope union by default for every supported web and S256 mobile login, without a DID list. If the provider rejects the pushed request with `invalid_scope`, retry once with base scopes. Bind enrollment to the offered DID, origin, version and generation. Require a matching grant at successful browser-bound completion or verified mobile code redemption. Token persistence alone is not approval. See [sign-in and retention](SAVES_AUTHORIZATION.md).

Record consent, time, enrollment generation and grant references independently of cookies. Check active enrollment and the requesting session's permission on every read and write, including feed enrichment. Never infer permission from the DID alone or borrow another session's background grant. There is no separate Saves disconnect action.

| Event | Required behavior |
| --- | --- |
| Logout or account switch | Clear that client's private state and pending work; discard late responses. Retire the logged-out grant. Another valid grant for the same consenting owner can continue sync. |
| Expired session, transient failure or no usable grant | Pause work that lacks authorization. Hide private results when access cannot be established and offer reconnect. An outage is not a deletion request. |
| Confirmed revocation of all saves access | Immediately deny reads, writes and new delegations. Withdraw the Space from the catalogue, invalidate outstanding work and queue local erasure. Leave PDS bookmarks intact. Reconnecting requires fresh sign-in approval and a fresh import. |
| Confirmed Space or account deletion | Purge affected local records and enrollment. Do not recreate the Space in a background job. Deactivation hides results until recovery verifies current state. |

Distinguish a provider-confirmed withdrawal from an expired login, refresh rejection or outage. Offer reconnect and retry temporary failures with backoff. Retain the latest ordinary session expiry across Saves approvals and successful ordinary renewals with permission on this instance. Logout removes credentials without changing that deadline. Background sync cannot extend it. At expiry, disconnect locally without a grace period and require fresh consent. Stop accepting retired work immediately. Local withdrawal cannot instantly revoke issued sync credentials or guarantee that the daemon observed the removal.

Use unmodified Jetstream Spaces. Fence every job and write by enrollment generation and incarnation. On disconnect, omit that owner's Space from reconciliation for a durable cooldown that survives restart. Retry only after the cooldown and fresh consent, without requiring a daemon receipt or proof that unseen credentials expired. A remove/add between catalogue polls can go unnoticed.

Retry is not readiness. Isolate the fresh backfill from old archive events and cleanup. Neither elapsed time, daemon status nor catalogue absence proves withdrawal, credential expiry or a fresh import. Until fresh sync evidence is available, show “Syncing saves…” for that owner only. Keep other owners syncing without rebuilding the shared archive. Measure aggregate failures, persist erasure retries in PostgreSQL and alert on overdue work without identifying owners or items. The archive retention release gate still applies.

**Restart:** retain PostgreSQL state. Revalidate retained grants with the PDS before private use. Bound this work and run it outside feed requests so ordinary Coves stays available. Never resume an interrupted Save or Unsave.

**Restore:** exclude all private Saves state from ordinary backups, including consent, grants, pending flows, queues, index, checkpoints and archives. Migration 132 seals combined requests and the shared rotating credential family in excluded `saves_login_requests` and `saves_login_sessions`; restored ordinary references confer no authority. Fence old workers, archives and delegations. Start without enrollment; require fresh consent and a new import. Never reconstruct consent from a still-valid PDS token or resume old callbacks, events or requests. Keep Saves off if a clean recovery cannot be verified.

**Proposed retention:** erase live copies within 24 hours of disconnect or processed deletion and expire residual copies within 30 days. Verify credential removal, archive compaction and residual copies, including failed and offsite backups. Catalogue removal alone is insufficient. Block launch if retention is unknown or exceeds the limit; do not promise a deadline before testing it.

## Five Lexicons define the shared contract

| NSID | Type | Contract |
| --- | --- | --- |
| `social.coves.feed.saves` | Space | Literal key `self`, personal policy, only the bookmark collection. The authenticated DID is both authority and writer. |
| `social.coves.feed.bookmark` | Record | Immutable save with a fresh TID key, `$type`, `subject` (DID-based AT URI) and `createdAt` (UTC datetime). No content snapshot or target CID. |
| `social.coves.feed.bookmark.create` | Procedure | Accept only `subject`. Return the confirmed subject and opaque `saveVersion` for the observed save. A repeat save leaves its date unchanged. |
| `social.coves.feed.bookmark.delete` | Procedure | Accept only `subject` and `saveVersion`. Return that pair to confirm removal of the observed version only. A concurrent new save can remain. |
| `social.coves.actor.getSaved` | Query | Return `items`, `syncState` and optional cursor. Filters: `all` (default), `posts`, `comments`. Limit 1–100, default 50. No actor parameter. |

All three methods require the owner's session. Derive the Space and owner server-side. Return distinct errors for missing consent, unsupported PDS, invalid input, stale version, temporary failure and unknown outcome. Expose import progress through `getSaved` (`syncing`, `ready`, `delayed`, `failed`) with a safe reason and retry action. Ordinary sign-in handles consent. Space provisioning and withdrawal are internal. They have no separate XRPC methods.

Use `internal/atproto/oauth` and `internal/atproto/pds` for authenticated operations. Request owner-only whole-Space read, creation of this Space and only the required record writes. After successful login approval, discover and enroll an existing Space. If absent, opening Saved yields an empty list; first save creates it. While enrolled without a Space, repeat discovery in the background and on Saved refresh so A notices a first save on B. On competing creates, reopen and verify the winner. Verify authority, writer, type, key and personal policy before use and during sync. Stop on mismatch. Never use public repository writes or request other authorities.

### Unsave must not remove a later save

The Space delete API takes a record key but no expected CID. Reusing a key would let a delayed delete remove a new save. Every compatible writer must use a fresh, never-reused TID for each new record and treat records as immutable. Reject conflicting replacements and surface a sync issue.

Each AppView serializes Save and Unsave together per owner and subject from observation through dispatch and reconciliation. Recheck the requesting session and enrollment generation and incarnation before dispatch; discard late results if authorization changes. Instances do not coordinate. Keep operation state only for this call. There is no replay window or exactly-once delivery guarantee.

1. **Save is not a toggle.** If already saved, return the observed save without writing or changing its date, even before indexing catches up. Check the owner's PDS when the index cannot establish current state. Create only on verified absence; an incomplete or failed read cannot establish absence.
2. **Show one item per subject.** Concurrent records can coexist. Keep all identities and use the earliest valid date among surviving records. Bind the opaque version to the instance, enrollment, owner, subject and observed identities in create results, Saved items and saved viewer state.
3. **Unsave only the observed records.** Validate the submitted version under serialization. Reject foreign or forged versions and arbitrary keys. If the version does not match the known save identities for this instance, enrollment, owner and subject, return `StaleVersion` before dispatch. Re-enrollment invalidates prior versions even if the identities are unchanged; age alone does not. Clients refresh and wait for a new explicit action. Freeze the matched set for this call. Already absent counts as removed. Never expand the set: unseen records survive and appear after sync.
4. **Verify ambiguous writes.** The AppView makes bounded authoritative reads of the exact attempted keys on the owner's PDS, never a replacement write. Confirm a create only on a matching record; one absent read cannot settle an in-flight create. Confirm Unsave only when all matched records are removed. Partial removal or unresolved uncertainty returns `OutcomeUnknown`, not success or definite failure. Reserve `TemporarilyUnavailable` for an unattempted or definitely failed write. Clients refresh through the AppView rather than reading the PDS or replaying the action.

### Saved pages retain unavailable items

Allow new saves only for visible public `social.coves.community.postv2` and `social.coves.community.comment` targets. Do not create new legacy `social.coves.community.post` saves. Keep imported legacy references removable under their original URI, without guessing a rematerialized alias. Treat private targets, including formerly public ones, as unavailable.

Group the owner's distinct bookmarks in PostgreSQL and page them with `ORDER BY saved_at DESC, subject_uri DESC`. Use the earliest valid `createdAt` among surviving records; flag invalid or implausibly future timestamps rather than silently reordering on replay. Filter by subject collection before hydration. Reuse `social.coves.actor.getLikes` batching only. Each row returns `subject`, `savedAt`, `saveVersion` and a post, comment with visible root, or content-free unavailable variant. Never drop a row because the target or parent is hidden.

Reuse post `viewer.saved` and add comment `viewer.saved`, plus optional `viewer.saveVersion` when saved. Leave `savedUri` unset. Use optional booleans so known absence is false and unknown or unauthorized state is omitted. Update `CommentViewerState.IsEmpty()`, the hard-coded `Saved: false` in `internal/core/comments/comment_service.go` and all feed and thread hydration paths. Preserve votes and moderation actions. Disable destructive actions until a current version is available.

Use confidential, authenticated cursors bound to owner, instance, enrollment, filter and ordering. A cursor never confers permission. Set `Cache-Control: private, no-store` on private responses including enriched feeds, threads and errors. Strip Saved queries at Caddy, the web proxy and Go access logger. Do not copy vote logging: exclude account/subject pairs, keys, CIDs, versions, callback bodies, tokens and raw errors from logs, traces and failure queues. Protect stored refresh credentials and DPoP keys from database dump exposure.

## Only the private stream updates the index

Coves acknowledges confirmed PDS writes without waiting for indexing. Neither the write nor its verification changes the index. The client overlays confirmed changes during sync lag and refreshes after uncertainty without assuming success. If disagreement persists, reconcile with the authoritative records and surface sync trouble rather than holding an optimistic state indefinitely. Do not let an old response override a later action from another device.

1. Run a self-hosted Jetstream Spaces daemon with durable private storage and backfill enabled. Expose only `confirmRegistration` and `notifySpaceUpdate` over stable HTTPS. Keep control, archive, events, status and metrics on a private network. Protect the broker secret and redact callback bodies, tokens, bookmark URIs and per-user lists from logs and traces.
2. Maintain a durable catalogue of consented Spaces. Supply fresh delegations using the owner's current grant, coordinated with OAuth refresh, logout and disconnect. Recheck exact membership and grant generation before replying. Never give the daemon a refresh token. Reconcile missed enrollments after restart.
3. Consume the private stream separately from `internal/atproto/jetstream` public consumers. Track archive identity and cursor independently. In one PostgreSQL transaction apply each change and advance its checkpoint. Replay duplicates safely. Never reuse a checkpoint against a replacement archive.
4. Key raw record identity by Space, writer, collection and record key within the enrollment. Preserve all valid TIDs per subject. Index owner, subject, saved time and bookmark CID for grouped lookup and owner-first pagination. Batch viewer lookups for visible subjects only. Do not copy post bodies, create public aggregates or use saves for ranking.
5. Apply deletes and invalid replacements to the previous indexed record. A scoped `sync` replaces only that writer's records in that Space. Handle `repoRemoved`, `spaceDeleted`, account deletion and reactivation as distinct events. Suppress incomplete results until backfill and local consumption catch up. Never let replay restore a withdrawn account's access.

Count rejections by safe error code. When verification accounts for every valid bookmark and only malformed records remain, return `syncState: ready` with `reason: invalid-records` and no retry. Serve valid items. Clients can use that ready state for empty-library checks, cross-device reconciliation and uncertain Unsave results. Clear the warning after a clean verification. A new unverified rejection, conflicting identity or sync lag still makes absence uncertain. Never promote a delayed read to ready midway through the request.

Bound retries on processing failures. Before advancing past an affected Space, durably mark it delayed and queue scoped recovery in the same transaction. If the scope cannot be trusted or the checkpoint cannot commit, stop and alert. Never silently skip data or store raw private frames in a dead-letter queue.

## Release gates

Start with a disposable account and a real Spaces-capable PDS. Keep production enrollment off until the following checks pass.

- [ ] **Compatibility:** verify Coves' pinned Indigo revision `a20146f0f81d`, Go toolchain, Space Lexicon publication, web and mobile OAuth upgrade, delegation renewal, HTTPS callbacks and private stream decoding. Record any required dependency changes before building the full feature.
- [ ] **Publication:** test with disposable NSIDs first. Before production publication, prepare `_lexicon.bookmark.feed.coves.social` delegation, update `scripts/publish-lexicon-dns.sh` and `docs/LEXICON_PUBLISHING.md`, and run `tests/lexicon_publishing_runbook_test.go`. Verify resolution of all five schemas and additive post/comment viewer changes.
- [ ] **Two instances:** use two independent AppViews, grants, callback origins, archives and databases with one DID. Verify no access on B before consent, simultaneous registration and renewal, cold import, offline catch-up, differing visibility, and logout on A while B keeps syncing. Unsave on B and verify agreement after signing back in on A.
- [ ] **Authorization:** test a mismatched callback DID, two sessions for one DID with different scopes, revocation followed by re-enrollment, stale cleanup, expired grants, and private query redaction through both direct and proxy routes.
- [ ] **Concurrency:** race creates from A and B and verify one item with the earliest surviving date. Lose a delete acknowledgment on A and re-save on B while A checks the original keys. The new record survives. Verify partial deletion and unresolved timeouts trigger refresh without replay, and a changed known version blocks Unsave until refresh and a new explicit action. Test legacy migration, invalid timestamps, malformed events and temporary hydration failures.
- [ ] **Isolation:** with two accounts saving the same target, verify independent results across every feed, thread, Saved page and cache. Test anonymous requests, a moderator, a foreign cursor, logout during refresh and account switching. Confirm no save appears in the public repo, stream, logs or notifications.
- [ ] **Correctness:** import pre-existing saves, save on web and unsave on mobile, then write from another authorized client. Test concurrent first use, duplicate taps, lost acknowledgments, rapid reversal, equal timestamps across pages, edits and unavailable targets. Verify final PDS and index agreement.
- [ ] **Recovery:** interrupt the consumer mid-transaction, replay twice, replace the archive and rebuild. Exercise scoped resets, deactivation, reactivation, grant loss and withdrawal. Verify restart blocks private use until revalidation. Restore a pre-withdrawal backup twice with old tokens still valid: verify isolation, no enrollment or stale work, and a fresh import only after new consent. Verify no cross-account loss or resurrection and measure actual erasure times.
- [ ] **Performance:** verify zero bookmark PDS reads on feed requests and bounded batch queries as library size grows. Proposed target: 95% of confirmed writes visible on a second device within five seconds under normal operation. Measure with synthetic accounts; monitor aggregate lag, failed grants, import backlog and overdue erasure without recording subjects.

## Deployment: verify the production PDS before enabling saves

Spaces is in beta. Coves-hosted accounts may need a PDS upgrade even if the AppView and Jetstream Spaces are ready. Production Compose currently pins `coves/pds:0.4.5044-longhandles-4`. Check the running image and configuration rather than inferring support from the tag.

1. Test the production build in staging with a Coves-hosted test account. Verify OAuth grants, personal Space creation and discovery, save and unsave, and Jetstream Spaces registration, renewal and delivery. If these pass, skip the upgrade.
2. If needed, review a separate PDS upgrade following `docs/PRODUCTION_DEPLOY.md`. Pin the upstream tag and digest in `docker/pds/Dockerfile` and bump the derived tag in `docker-compose.prod.yml` together. Preserve the Coves patches. Test sign-up, long handles, reserved-name community creation, existing account login and the full saves flow in staging. Verify backups and rehearse recovery before changing production.
3. Deploy any required PDS upgrade before the AppView rollout. Repeat the hosted-account checks in isolation with disposable accounts. If they fail, keep saves off and follow the tested recovery plan. Check external providers independently: upgrading Coves does not enable Spaces for accounts hosted elsewhere.

If isolation fails, disable private reads, writes and delegation immediately across the instance. For sync failures, pause enrollment and show delayed status. Preserve PDS originals, keep logout and cleanup available, and verify the rebuilt index before re-enabling.

## References

- [AT Protocol Spaces](https://atproto.com/specs/space) and [personal Space creation](https://atproto.com/guides/private-app-tutorial)
- [Space delete inputs](https://github.com/bluesky-social/atproto/blob/main/lexicons/com/atproto/space/deleteRecord.json) and [sync registration](https://github.com/bluesky-social/atproto/blob/main/lexicons/com/atproto/space/authorizeSpaceSync.json)
- Coves: `docs/PRODUCTION_BACKUPS.md`, `docs/POSTS.md` and `docs/LEXICON_PUBLISHING.md`.
- [Jetstream Spaces integration guide](https://github.com/bluesky-social/jetstream-spaces/blob/7916fc1dad4476a09818550f9e52c7899ec26946/docs/JETSTREAM_SPACES_APP_GUIDE.md) and [network boundaries](https://github.com/bluesky-social/jetstream-spaces/blob/7916fc1dad4476a09818550f9e52c7899ec26946/docs/SECURITY_BOUNDARY.md)
- Coves: `cmd/server/wiring.go`, `internal/atproto/lexicon/social/coves/actor/getLikes.json`, `internal/core/posts/post.go`, `internal/core/comments/view_models.go` and `docs/PRD_VOTE_STATE_FROM_INDEX.md`.

## Implementation notes

**Backend implemented; launch blocked.** Historical pre-16 `make ci` at `41cec433`: 23,292 passed, 0 failed, 0 skipped. The hermetic stack exercised denial and public isolation, not the enabled provider lifecycle or the actual web proxy. [Disposable compatibility checks](SAVES_COMPATIBILITY.md) included six natural renewals, not production sign-off. Saves defaults off. This work did not publish schemas.

### Landed changes

- 01 Establish the Spaces compatibility baseline — `453d7f5dde409350028e2c074bf13991af52d440`
- 02 Define five private saves Lexicons — `e1cd251af1110d2d4c2bd55962df2d5caac7ee6a`
- 03 Redact private request paths — `b12766f615efd07783cc9082f3b7c0ee42f43851`
- 04 Authorize saves per instance and session (original flow superseded by sign-in approval in 16A) — `b02fde0af7b78ef6dde0a933fca8cce97e1e801a`
- 05 Fence withdrawal and retry erasure — `40941edd48c7a254568f712d217452803c26b468`
- 06 Discover the owner's personal Space — `6e3084209fc4cbf2e60ae206d862bf387494ad7a`
- 07 Register and withdraw private sync delegations — `033fee16aa7d5033d3c43cdf7f04171f9281144d`
- 08 Project the private archive atomically — `c66b258e433d804617a44888f3e08d0953313acd`
- 09 Recover scoped gaps and prove readiness — `941f849c430ee4212a986248e79a1328a8a0b802`
- 10a Read the session owner's grouped Saved projection — `cc4b5755a9d2f1b850247a3ef3d07d5d72b9129b`
- 10b Hydrate Saved items and visible roots for the current viewer — `b57f505baf7b27ff57ae05d9a47ac3c479d23437`
- 10c Serve the private getSaved XRPC query — `172cd7848c3447c69833d75006babac7873b3957`
- 11a Enrich post and feed responses from the private index — `d6f5e9379b5ef8f67766e0176fbf229eb31cb457`
- 11b Enrich actor lists, comments and threads from the private index — `73b207ace42f459d1337f17b218c3953c2394894`
- 11c Enrich searchPosts from the private index — `64241662c39cd4bb215f6696e43a68508fad9068`
- 12a Simplify the unpublished save and unsave contracts — `d246a9b626dba6375e59a4da071cb72c332bffee`
- 12b Prepare the personal Space for an eligible first save — `5780b6bd824d07b67211c7429b85b61c3f0923fa`
- 12c Execute and reconcile private Save — `05e8eb1baab0887e399f20e639bcbc2428843144`
- 12d Expose private Save over XRPC — `0d3f0f9303f55f8f2241e3a219172f77d22b9629`
- 13a Authorize internal Unsave of only the observed record set — `8d9e96abaf5ea1585dc7fcf964fbaa2058f36832`
- 13b Expose private delete XRPC through the shared Unsave service — `18b2dfe32a88f39654d97ffef00a0861490702fc`
- 14 Protect backup and restore boundaries — `f87cc78d8ea1cd9af27c978e0479883723e20d29`
- 15 Gate the pilot and expose aggregate health — `41cec433edecc78c83821305af069ba4d15bdce2`

### Decisions in the landed backend

- **Authorization.** The disposable PDS was 0.7.3. The backend adopted Indigo `c6fa5eee6ba5` and vanilla Jetstream Spaces daemon/SDK `7916fc1dad44`. Eligible sign-ins request Saves alongside ordinary scopes. Web completion or verified mobile redemption activates only that session. One sealed rotating family serves both paths under a shared lock. Confirmed withdrawal retires private access without ending ordinary login. Explicit discovery and dispatch, including nonce retries, require that session; background work may select another eligible grant.
- **Discovery and withdrawal.** Check the exact `getSpace` URI and personal policy, not `listSpaces`. Retry absence after a minute, unsupported providers after a day and failures with backoff. Scope work to generation and incarnation. Disconnect cuts off local access immediately. The durable five-minute cooldown delays retry but proves neither removal nor credential expiry. Require fresh consent and isolated import. Keep an ambiguous owner syncing without rebuilding everyone else. Migration 133 records ordinary authorization deadlines.
- **Archive and recovery.** Saves owns migrations 126–133. Share worker validation, secret loading and bounded status reads, not listeners, secrets, archives, grants or recovery state. Require a verified clean initial archive, provisioned checkpoint (explicit zero if empty) and co-located private metrics from the pinned daemon. Drain sealed windows without errors before applying them. If a quiet sealed snapshot cannot advance, read bounded live pages from the staged cursor to the exact target. Peer events can prove sequence progress, not owner data. Silence cannot establish coverage. Keep the inventory, source, durability and committed checkpoint checks. For ordinary recovery, only private events update the index; judge future dates against stable event time with a one-day tolerance. After withdrawal and fresh approval, isolate that owner from archived content and [import current records directly](SAVES_AUTHORIZATION.md#recovery-in-isolated-validation) under the new grant. Never hot-swap archives. Restart revalidates retained grants outside feeds. Restore excludes private state and requires fresh keys, a never-used `SAVES_CONSENT_VERSION` on every attempt, verified archive admission, new consent and import. No withdrawal journal or resumed writes.
- **Reads.** Only a ready first `all` page proves an empty library; check `all` with `limit=1` for an empty filter. Refresh if a compact cursor anchor changes or disappears. Recheck authorization after hydration. Keep verified, unhidden views during transient lag. Enrich detached objects in batches, preserve votes, moderation and tags, and omit unknown state rather than inheriting it. Without consent, authenticated `getSaved` returns HTTP 403 `ConsentRequired`. Private responses, including errors, use `private, no-store`.
- **Writes.** One shared `SaveService` serializes both actions locally per owner and subject. Save takes only `subject`; incomplete PDS observation cannot prove absence. Unsave also takes an opaque `saveVersion` (maximum 4096 characters) and never expands the observed set. Changed known identities, not age, yield HTTP 409 `StaleVersion`. Preserve `OutcomeUnknown` for unresolved dispatches. Refresh and wait for a new action in either case. No request IDs, durable receipts, replay or exactly-once guarantee. Legacy posts remain removable only.

### Deferred findings

**09: rejection totals are not exact.** With no intervening delete after the recovered prefix, a conflicting create can be compacted, reimported and then deleted. Staging before deletion counts both conflicting sequences; staging afterward can lose the first CID and count only the reimport. Preserve enough sequence evidence without deleted content and test both orders with a matching-CID control before relying on exact totals. The pilot's `rejected` signal is a snapshot of retained issues.

Other suggestions remain follow-ups:

- Clarify compatibility probe limits, schema fixtures, omitted viewer fields, version validation and publishing instructions (including the obsolete `requestId` comment). Check Go/Caddy path normalization parity for newline suffixes and Unicode case folding.
- Verify dedicated-key separation from `ENCRYPTION_KEY` and published development keys, configuration redaction, withdrawal-only warnings and startup database access. Review pending sign-ins, revocation after retirement and disabled-mode cleanup.
- Distinguish expected exclusions, cancellations and grant loss from broker or discovery outages. A delisted owner's request before the next poll can inflate outage counts. Improve safe diagnostics for deadlines, cleanup, archive admission and stream stops. Check retry timing after lock waits, rejection history growth, duplicate cursor anchors, hydration query plans and unnecessary sync warnings on quick repeat saves.
- Extend coverage for mixed grants and instance mode changes, malformed control files, stale retries, visibility changes during hydration, detached media, route wiring and batching, duplicate parameters and body limits, provisioning deadlines, provider error mapping, delayed delete confirmation and grant replacement. Check schema-only backup listings and compare complete private table inventories after restore.

### Blocked live checks and manual release gates

Use the [release matrix](SAVES_PILOT.md#manual-release-matrix) and record sanitized results. The following still require an approved environment, real clients or operator review:

- **01–03 · Compatibility and publication.** Verify disposable publication, independent JS validation, schema resolution, client OAuth upgrades, competing creates, exact-key reads/deletes, HTTPS callbacks, decoding, archive barriers, expiry and removal. Review `_lexicon.bookmark.feed.coves.social`, scripts and the [publishing runbook](LEXICON_PUBLISHING.md) before DNS or publication. Verify all five schemas and both viewer updates independently.
- **04–06 · Sign-in approval, withdrawal, discovery and web proxy.** Exercise actual Coves metadata and scopes, approval at ordinary web and mobile login, base-only sessions, denial, mismatched DID, callback replay, mixed sessions, expiry, logout during refresh, switching, rapid reconnect and stale cleanup. Verify existing and missing Spaces, later discovery after a remote first save, unsupported providers, direct and proxy redaction and cache isolation.
- **07–09 · Delegation, private delivery and recovery.** Use one DID on independent AppViews with separate grants, callback origins, archives and databases. B sees nothing before separate approval at sign-in. Verify simultaneous registration and renewal, cold import, offline catch-up and differing visibility. Log out of A while B continues, unsave on B and verify convergence after signing back in on A. Test missed removal, cooldown, scoped resets, deactivation/reactivation, grant loss, malformed events, mid-transaction interruption, double replay, archive replacement and restart revalidation.
- **10–11 · Saved and viewer state.** Check import, delayed and failed states, empty filters, equal timestamps, foreign cursors, legacy and edited items, unavailable targets and temporary hydration errors. Verify saved, unsaved and omitted state for two accounts on the same target across Saved, posts, feeds, actor lists, comments, threads, search and caches. Check anonymous and moderator isolation and absence of public repo, stream, log or notification signals.
- **12–13 · Writes and clients.** Save on web, Unsave on mobile and use a compatible direct writer with fresh immutable TIDs. Race first use and creates, duplicate taps, rapid reversal, partial deletes, timeouts and a lost delete acknowledgment on A followed by re-save on B. Verify A checks only original keys, the new save survives, stale or uncertain actions refresh without replay, and PDS and index converge. Clients still need account/origin isolation, late-response rejection, ordinary sign-in approval, reconnect, accessible actions, Saved navigation, filters, context links and consistent pending/error states across views.
- **07–09 and 14 · Isolation and retention block launch.** Verify loopback-only controls and metrics, secrets and only two public HTTPS callbacks. Fence old workers, callbacks, archives and delegations. Restore a pre-withdrawal backup twice with old tokens valid; prove no stale work, resurrection or cross-account loss. Measure live erasure within 24 hours and residual expiry within 30 days across credentials, compacted archives and ordinary, failed and offsite copies. Investigate combined retention of about 44 days. Vanilla can retain accepted notifications and known-Space metadata for disconnected owners who never return. Unknown or excessive retention keeps Saves off; do not promise these limits yet.
- **15 · Staging and controls.** Test the actual hosted PDS build and configuration, not the tag, through OAuth, Space creation/discovery, writes, registration, renewal and delivery. Upgrade only if necessary under separate [deployment review](PRODUCTION_DEPLOY.md) before AppView rollout; rehearse account regressions, backups and recovery. Check external providers separately. Rehearse `off` for isolation failure and `delayed` for sync trouble; preserve originals, logout and cleanup, and verify recovery before reopening. Confirm zero bookmark PDS reads on feeds and bounded queries at scale. Agree on normal load, sample size, alert thresholds and provider, retention and client sign-off owners. Measure ≥95% second-device visibility within five seconds over all confirmed synthetic changes, including misses. Live cursor lag and pending replay gap measure cursor distances, not elapsed time or readiness.

### Stage 16: Private Spaces end to end

**Local CI passed; launch remains blocked.** At `2056148d`, `make ci` passed 23,233 tests with zero failures or skips, including seven required private tests (six delivery-suite cases and one two-instance case). The disposable stack used real OAuth, local PLC and DNS/TLS, PDS 0.7.3, vanilla Jetstream Spaces `7916fc1dad44`, Coves and PostgreSQL. No hosted provider was verified.

- 16A Offer Saves at ordinary sign-in and verify independent PDS writes and deletes through the private checkpoint, Saved and viewer state, including paused delivery — `411e9cc627f263268ec9102dad3bee7c566a230e`
- 16B Check post and comment writes against the PDS and a second session, preserving duplicate dates and rejecting stale deletes after re-save — `f660e0d4945586e993a0c03ad2f16e0d7ac29f44`
- 16C Verify cold import, two owners on one target, anonymous isolation and absence from the public repository, stream and notifications — `ca2bab3ade8fde18acbe321931a9ae1544ade446`
- 16D Verify natural renewal, restart, offline changes and catch-up across logout and sign-in — `f13f3b3f79b517aef0e302d51060d162c1d98ba8`
- 16da Tie local retention to rolling ordinary authorization deadlines in migration 133 — `053546d4e0b073dac64bccb5da32aa96ff0587c3`
- 16db Verify real Space deletion, local erasure, recreation, fresh approval and isolated import after cooldown — `a1c567da2d3269e2d1545092d43b379f0108ecd5`
- 16E Verify one DID on two independent AppViews with separate grants, callbacks, daemons, archives and databases: no access on B before approval, B continues during A's logout, both converge after sign-in and deletion after renewal — `2056148dd22c4b3abd8b85bc4415867e1a9a62db`

**Current decisions supersede the pilot notes above.** Configured instances offer Saves by default to supported accounts, without a DID list, incremental prompt or manual Saves disconnect. Ordinary login remains available without Saves. An old unscoped login is not approval. Keep the `off` cutoff and `delayed` recovery controls; cutoff is not erasure.

Logout removes session credentials, not the instance's permission to retain its copies until the latest authorized ordinary session expiry. Only approval or successful ordinary renewal with current Saves permission and disclosure extends live coverage, not background sync or renewal in withdrawal-only mode. Lapse queues erasure with no extra 30 days. A rejected refresh does not establish revocation of every grant; no general provider-wide revocation signal was verified.

After withdrawal, keep that owner's old history fenced. Only two matching, complete scans of the current provider inventory under fresh authorization can repopulate that owner's index. Follow cursors through exhaustion. Archived changes trigger rechecks, not replay into that library. Neither cooldown nor import proves removal from the daemon. Do not rebuild the shared archive for this owner.

**Launch blockers.** The [manual gates](#blocked-live-checks-and-manual-release-gates) still apply, including hosted staging, publication, real clients and proxy, isolation, restore and retention. Vanilla can retain notifications and Space metadata. Measure credentials, archives and backup copies together; 24-hour live erasure and 30-day residual expiry are unverified targets, not promises.

**Deferred, not release evidence:**

- One 16B delivery run failed before Writes; both reruns passed. The cause is unknown. Capture sanitized sign-in and HTTP diagnostics on recurrence. Separately, tighten first-ready-page checks and consider bounded retries only for recovery's transient `503 TemporarilyUnavailable`.
- Long stable scans on slow providers can delay another owner. Repeated invalidations after provider failures may preserve retry priority. No completion bound is established. Check checkpoint expiry and retry ordering, align the 30-second test and guide with the 35-second fresh attempt, and distinguish readiness expiry from visibility. A pending provider scan can report the full cursor as replay gap.
- Follow up mobile request persistence before redirect, transient session lookup during scope conversion, page-boundary and backoff tests, and limiting the local bridge exception to B. Native Bash 3.2 was not tested. For long runs check daemon identity independently; the SDK observer can close after 12 minutes.
