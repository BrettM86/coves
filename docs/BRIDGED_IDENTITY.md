# Bridged identity: handle refresh and origin fields

Tidepool, the ActivityPub bridge, renamed every bridged actor from `<user>.<instance-with-dashes>.tdpl.io` to `<user>.<instance host>.ap.tdpl.io` (for example `alice.lemmy.world.ap.tdpl.io`). The DID stays the same; the handle changes in PLC and Tidepool announces it with a firehose `#identity` event. The old scheme needed one DNS delegation per instance, could not be turned back into the fediverse address (`my-lemmy.org` and `my.lemmy.org` collided), and lost case and underscores. The design document lives in the Tidepool repository and is not public.

Coves needed five changes for this, and this doc covers them:

1. Store a fresh, verified handle on every identity event, for users and communities.
2. Serialize handle refreshes per DID, so that two feeds or the redriver cannot revert a handle.
3. A one-off sweep, `cmd/reconcile-handles`, to fix rows that missed their identity event.
4. Origin fields (`origin`, `originUsername`, `originUrl`, `originSoftware`) on bridged profiles, admitted only from a trusted bridge, and served on profile views, author views and notifications.
5. Resolving a bridged user by `name@host`.

Bridge trust for an actor (`BridgeTrust.TrustsActor`) requires both a PDS in `TRUSTED_BRIDGE_PDS_HOSTS` and a verified handle under that PDS host's registrable domain. The DID controller writes its own PDS endpoint, so a stored `pds_url` alone proves nothing. For people, post and comment ingestion also requires current joint verification (`account_identities.paired`). Unknown profile discovery uses fresh verification. Community origin and the [community moderation exemption](MODERATION.md#community-removal) retain their separate community checks. Notification fan-out still checks the PDS host only.

## Account cutover inventory

Planning base `cb095f4d`, compared with the paused enforcement checkout `d9d1f78d` (read only). This describes the inputs to the cutover, not guarantees of the old schema.

| Path | Writers and readers to carry forward |
| --- | --- |
| Account creation | `oauth/handlers.go` calls `IndexAuthenticatedUser` after callback; only authenticated reinstatement clears `deleted_accounts`. Ordinary signup calls gated `IndexUser`; aggregator registration proves its domain then calls `CreateUser`. Hosted signup calls `CreateAccountWithTerms` directly, upserting identity, account source and terms with applicable email verification. Later terms acceptance is not identity evidence. Session rows and the signup response are not proof of a current pair. |
| Discovery and maintenance | Jetstream post/comment authors use `IndexHydratedAuthor`; profile discovery and promotion use `IndexUser`. User identity events, dead-letter redrive and `cmd/reconcile-handles` share refresh, cache purge and session-handle maintenance. The sweep selects candidates by PDS, not proof of trust. Community refresh is separate. |
| SQL and erasure | `postgres/user_repo.go` inserts/promotes users, updates handle alone or verified identity, writes profiles and terms, and deletes users under the erasure guard. Web, XRPC and account deletion service paths converge on erasure. A marker can coexist with a row: exclude marked DIDs from live coverage and trust. Preserve DID primary key, unique non-null handle, nonempty PDS, handle and creation indexes (001), origin lookups (059), source (075), and search GIN/prefix indexes (124). |
| Profile state | `user_consumer.go` applies snapshots and deletes. Background backfill and `cmd/backfill-profiles` write through the repository; API saves including imports use `profile_write.go`. Neither `updated_at` nor the separate `user_repo_coves_profile_record.go` presence writes establish revision order. Only profile admission supplies origin, never the endpoint. |
| Projections | User and search SQL, author joins in posts/comments, notifications, moderation and aggregator views, address lookup, blob routing and backfill need local display or routing values. These are not joint verification. Notification fan-out uses a host-only check. Post/comment statistics and classification alerts using author handle and PDS need current paired trust; distinguish community PDS polling in `bridged_votes_repo.go` from actor admission. |
| Enforcement draft only | `postgres/server_identity.go` hydrates `server_ban_endpoints` with an `xmin` check; `jetstream/server_ban.go` selects the refresh path. Preview's users-first UNION and migration 126's `server_ban_reason` fallback can lose a move at promotion. Replace both with one DID owner for visibility, preview and participation (including votes, admissions and subscriptions). Replace delayed-origin ordering with shared profile progress, not another policy override. |

## Account owner cutover and rehearsal

Stop all old writers, including maintenance commands, before startup Goose runs. **Roll forward only** after cutover. An old binary can bypass the owner; never use `DATABASE_SCHEMA_ACCEPT_NEWER` to cross this boundary. Down migrations are for disposable predecessor fixtures only.

The additive migration copies one handle and full endpoint per live DID, never joint proof. The primary key enforces uniqueness. A full comparison inside the transaction rejects missing, extra, marked, divergent or paired rows. The startup test retained 5,002 live accounts plus a marked user, both markers, terms, sources, profile revision bounds and user indexes. Each deliberately distorted seed (omission, divergence, marked DID, invented proof) failed with P0001 and left the predecessor schema intact.

In a separate disposable testkit clone at version 125 with 50,000 synthetic users and no writers, `runMigrations` reported 148.41 ms for the migration. A second connection sampled `pg_locks` on `users`: 147.32 ms from first through last observed granted `AccessShareLock` (largest interval between positive samples 0.29 ms). This is a sampled lower bound, not startup latency or a production estimate. `EXPLAIN (ANALYZE, BUFFERS)` after `ANALYZE` showed single-row index scans, four shared-buffer hits each:

| Read | Before | After |
| --- | --- | --- |
| DID by exact handle | `idx_users_handle`, 0.009 ms | `idx_users_handle`, 0.009 ms |
| Handle and endpoint by DID, plus proof after cutover | `users_pkey`, 0.005 ms | `account_identities_pkey`, 0.008 ms |

Search, blob routing and display keep their projections. In the federated-community rehearsal, a migrated matching bridge candidate received zero of 17 asserted upvotes on both post and comment. It remained global-only for alerts, not a verified native author. Dry-run left proof and version untouched. Fresh reconciliation of the unchanged pair enabled 17 votes on subsequent records, still global-only. The independent native control retained native alert eligibility and zero bridge votes throughout. No dormant-account sweep is required. The age-based classification shortcut also requires proof; both it and statistics recheck positive provenance under the subject lock.

### Coordination

Event, redrive and sweep take the session refresh lock outermost. Interactive and discovery work never take it. `CaptureIdentity` records the DID, version and lifetime before uncached resolution and releases the SQL connection. No network operations run in a SQL transaction. The short write transaction takes the erasure guard (exclusive for deletion and authenticated reinstatement, shared otherwise), then the moderation subject lock, reads DID state, then writes the user projection and related effects. The slot for a canonical profile claim is after DID state and before user/blob effects. Skip unused locks; never recursively enter the owner.

The subject lock covers absent rows. A fresh pair advances the sequence version even for identical strings, without dating the profile. A changed handle alone invalidates proof. A losing discovery uses the winner; independent source, terms and verification effects can still commit within that lifetime. A losing refresh defers for redrive. Erasure removes evidence with the marker write; `account_reinstatements` records a new lifetime on authenticated marker removal so even a lookup started with no identity cannot cross a deletion and return. Neither table orders profile records.

### Discovery and participation handoff

Use the account service's `BeginDiscovery(ctx, did)` **before** the first uncached document or admission lookup. Defer the returned release function and carry the returned context through indexing, including `users.RequireAccountIdentity` for admission. On a first lookup, migration `127_account_discoveries.sql` provides a separate two-minute claim per caller. Cleanup releases only that claim, including after cancellation. New claims reap up to 32 expired leases across DIDs; expiry fences writes even before cleanup. A claim is not identity evidence. Erasure removes all claims and the identity with the marker, even without a user.

Read `account_identities` by DID, not a users-first fallback. `RecordEndpoint` accepts a validated `ResolveDeclaredIdentity` observation under the original snapshot, including after a handle collision rolls back. A successful write advances the version even for the same URL. A failed handle check can therefore return a retryable error **after** the endpoint committed. Re-read the winner, not the failed lookup's answer. Never retry a stale answer under a replacement snapshot.

- A nonempty `pds_url` supplies routing and exact normalized host evidence now. An empty `handle` means no verified handle. An identity without a user is refreshable, not a searchable account, terms acceptance or permission grant.
- `paired=false` means the last verified handle, if any, cannot prove bridge trust with this URL. A timeout preserves existing proof only if the fresh declaration and URL still agree. A changed or absent declaration, move, definitive invalid handle or collision breaks the pair. No valid document means no endpoint change.
- Participation should hydrate only relevant missing evidence through this owner. A known non-bridge host excludes ActivityPub matching. A potential bridge needs current paired trust and admitted origin; unresolved evidence alone neither counts nor hides an account. Do not treat an unverified nonmatch as clearance or discard established matches on a transient failure.

## Identity events

`#identity` events are no longer trusted as delivered. The user consumer (`internal/atproto/jetstream/user_consumer.go`) and the community consumer (`community_consumer.go`) both:

- Check local state first. The user consumer recognizes accepted identities and live discovery claims, not profile tombstones alone. Community events still check `communities`. Unknown DIDs cost no resolver call. The user consumer skips rows with an erasure marker and propagates marker read errors. A known live DID is refreshed on every identity event, including events with no handle.
- Ignore the event's handle. Inside the refresh lock, purge the cached DID and check the timeout debounce. Read the stored handle before resolution for users and after resolution for communities. Use the uncached resolver under the 5-second `identityResolveTimeout` and check `identity.VerifiedHandle`. Purge the former handle before writing a rename, so a failed purge is retried on redrive instead of being lost.
- Return `ErrUnresolvedReference` for resolution or purge failures, so the event is redriven.

The community path also validates the new handle (`communities.ValidateHandle`, permanent on failure) and re-runs `verifyHostedByClaim` against the stored `hosted_by_did`. A mismatch is `ErrPermanentEvent` and keeps the old handle. A fetch failure is `ErrUnresolvedReference`. A unique-handle conflict (`ErrHandleTaken`) is `ErrUnresolvedReference`. Users go through `RefreshVerifiedIdentity`, which writes the verified handle and the resolution's PDS URL together (`UpdateVerifiedIdentity`) whenever either differs from the stored row, also when the handle is unchanged; a resolution with no PDS URL updates only a changed handle (`UpdateHandle`). The old handle's cache row is purged only when the handle changes. Users also get their OAuth session handles updated on a handle change.

Timeout debounce: a refresh whose resolve hit the deadline records the DID for `IDENTITY_NEGATIVE_CACHE_TTL` (4096 entries at most). Within that window the next identity event still purges the cached DID but skips handle verification and defers without spending a redrive attempt. Account refresh always reads the uncached document with its own five-second budget, even during backoff. Fast failures are not recorded.

## Per-DID refresh lock

`NewPostgresIdentityRefreshLock` (`identity_refresh_lock.go`) takes a session-scoped `pg_advisory_lock` on a dedicated connection. The key is the first 8 bytes of `sha256("coves/identity-refresh/" + did)`, so it works across every feed's consumer, the redriver and the separate sweep process.

- Pool: `openIdentityRefreshLockDatabase` in `cmd/server/database.go`, capped at 8 connections and separate from the application pool. Lock waiters must never share a capped pool with the writes that release them, or the pool deadlocks. The sweep opens its own lock pool sized to `-concurrency`.
- Timeouts: each acquire sets `lock_timeout` to `IdentityRefreshLockWaitTimeout` (25 seconds: the resolve timeout, plus the 15-second well-known verification timeout, plus 5 seconds) and `statement_timeout` to 5 seconds more, so contention always surfaces as SQLSTATE 55P03. A same-DID contender can stall its serial lane for up to 25 seconds.
- A busy lock returns `jetstream.ErrIdentityRefreshBusy`, wrapped in `ErrUnresolvedReference` as a deferred redrive (no in-line retry, no redrive attempt spent). The sweep reports it as `lock-busy`.
- A nil lock (nil database or a wait of zero or less) makes `RefreshIdentityHandle` fail closed before any purge. The callback runs synchronously and is not re-entrant.

## Reconciliation sweep

`cmd/reconcile-handles` selects every user and community row whose `pds_url` is a trusted bridge host (`-trusted-hosts`, replacing `TRUSTED_BRIDGE_PDS_HOSTS`), resolves each DID fresh, and writes changes through the same locked refresh as the consumers, using the exported entry points `(*UserEventConsumer).RefreshUserHandle` and `(*CommunityEventConsumer).RefreshCommunityHandle`. `-dry-run` resolves and verifies only. `-clear-identity-cache` empties `identity_cache` first and cannot be combined with `-dry-run`. Exit status 0 means every bridged row matches its verified handle. The runbook, with the production invocation, reason codes and re-run rules, is "Bridged handle reconciliation" in `docs/PRODUCTION_DEPLOY.md`.

## Origin fields on profiles

Columns: `users.origin`, `origin_username`, `origin_url`, `origin_software` (migration 057) and `communities.origin_url`, `origin_software` (migration 058; community `origin` already existed). A cleared column holds `''` and an untouched one is `NULL`, so filter with `COALESCE(column, '') <> ''`, never `IS NOT NULL`.

Admission (`resolveFreshUserProfileIdentity`, `resolveFreshCommunityIdentity`) requires all of the following for the event being processed. A stored `pds_url` or an `identity_cache` row never admits the fields, because a cache row lives 24 hours and can still name the bridge after a repo moves.

1. The DID document, read uncached, names a PDS in `TRUSTED_BRIDGE_PDS_HOSTS`.
2. The declared handle's registrable domain (eTLD+1) equals the trusted PDS host's registrable domain. For Tidepool that means handles under `tdpl.io`. This rule was decided on 2026-10-12. Without it, an account could point its PLC PDS at the bridge host during consumer lag and be admitted.
3. A fresh uncached resolution verifies the handle both ways, names the same DID, and still names a trusted PDS whose registrable domain matches the verified handle's.

For a complete replacement, definitive admission failure clears a known user or community's origin fields and applies the rest of the edit. An unknown user's rejected profile event is dropped without creating a row. A transient resolution failure or an unverified handle on a record that asserts the fields returns `ErrUnresolvedReference` without applying the profile, so Tidepool's one-time profile rewrite survives by redrive. Community admission logs one line per event when an asserted field is not stored or a stored one is cleared (DID and reason only).

Sanitizing (`user_profile_origin.go`): `origin` is normalized as a domain and kept only together with a non-empty `originUsername` of at most 256 bytes. `originUrl` must be `https`, have a host equal to `origin`, pass atproto `uri` syntax and carry no userinfo. `originSoftware` is trimmed and lowercased, then must be 1 to 64 bytes. All lexicon `maxLength` limits count UTF-8 bytes, because indigo compares `len(value)`.

### Delayed profiles

Backfill initializes text and images, not origin. A fresh bridge check establishes who can assert origin, not which profile is current. When ordering is uncertain, Coves checks `social.coves.actor.profile/self` on the current PDS with a bounded `com.atproto.repo.getRecord` request. A matching CID and record allow full projection, but identical content can recur. The response supplies no repo revision and does not retire the unversioned guard.

If only the sanitized origin fields match, fresh admission can recover that nonempty origin without replacing text or blobs. `profile_progress.origin_rev` records the partial delivery revision and blocks older events. It does not date text or replace a delete bound. An independently ordered full delivery can finish the same revision. A newer authoritative replacement without origin or a confirmed deletion clears the origin. Missing or conflicting evidence and timeouts do not clear a proven origin. Treat uncertain origin as unresolved, not evidence of a different host.

### API saves and incomplete origin evidence

To change only the description, send `{"description":"New bio"}` to `social.coves.actor.updateProfile` while signed in. Coves reads `social.coves.actor.profile/self` from the PDS and preserves omitted fields, so the saved record and `getProfile` keep the existing `displayName`. If you call `com.atproto.repo.putRecord` directly, include every field you want to keep. A replacement containing only the new description removes the name from the PDS, and `getProfile` no longer shows it once the AppView indexes that replacement.

Edits and Bluesky imports capture the account version, lifetime and profile progress before `putRecord`. The swap CID protects the remote edit. The local projection checks the original snapshot, application generation and accepted endpoint under the same locks as feed delivery. A failed check or local rollback leaves the successful PDS response intact. Confirmation uses the configured PDS client outside SQL; a session endpoint cannot move an account.

- A revisioned save claims the canonical `self` gate and writes text, image references and application metadata together. A `profile_progress` row with `live_after_delete=false` and no `completed_rev` is **not a delete or a completed profile**. The same revision can still finish origin admission or clearing through Jetstream. A completed feed copy arriving first wins.
- Without a revision, only an exact current-record check permits projection. `profile_applications.source='revisionless'` keeps `ProfileProgress.Guarded()` true even if a previous gate and completion still agree. A confirmation can update fields but cannot date them. `origin_rev` alone never proves full completion.

Downstream preview, visibility and participation must read account pairing, admitted origin, gate, progress and application together for each eligible DID. Apply a known PDS match immediately; a known non-bridge endpoint rules out ActivityPub matching. For a currently paired trusted bridge, retain established origin matches for counting, hiding and refusal while completion is pending. An older nonmatch, including empty origin, cannot authorize affected participation: defer until current origin is verified or an unguarded full application completes the bound. Missing evidence alone never counts or hides an account. Do not infer clearance from an old `completed_rev`, a copied origin in the API payload or a matching CID.

## Origin fields on views

- `actor.defs#profileViewDetailed` (`getProfile`) and `actor.defs#profileView` (notification reply authors and `recentUpvoters`) carry all four fields.
- `community.defs#communityView` and `#communityViewDetailed` (`community.get`, `list`, `search`) carry `originUrl` and `originSoftware` next to the existing `origin`.
- `community.post.defs#authorView` carries `origin`, `originUsername` and `originSoftware` on posts and comments. Posts have no software field of their own; the author's profile supplies it. Every post-view query selects these three columns through `postViewSelectColumns`; a new post-view query must do the same or the scan misaligns. Deleted-comment placeholders carry only the DID and `handle.invalid`.

No field marks an account as bridged; a client can only tell from the presence of `origin`. This was left out on purpose.

## Resolving `name@host`

`users.Service.ResolveActorIdentifierToDID` accepts a DID, a handle, `name@host` or `@name@host`, splitting at the last `@` and keeping the name's case. A name over 256 bytes, with invalid UTF-8 or with control characters is a 400 before any query. The repository lookup `GetDIDByOriginUsername` tries an exact match on (`origin_username`, `origin`) first, then a unique case-insensitive match. Two case-insensitive matches return `users.ErrAmbiguousUser`, which `xrpc/mapper.go` maps to 409 `AmbiguousActor`, mirroring `AmbiguousCommunity`. This way, shared links (exact addresses) always resolve, typed or lowercased addresses resolve in the common case, and no account becomes unreachable. Migration 059 adds non-unique exact and `lower()` indexes; the pair is copied from the bridge and is not unique. `actor.getProfile`, `getPosts` and `getComments` share `resolveActorDID`; an outage is a logged 500, never a 404.

There is no fallback that builds `<label>.<host>.ap.tdpl.io` from the address. Until Tidepool writes the origin fields, `name@host` returns 404 for every bridged user.

## People search

`social.coves.actor.searchActors` (paged, `limit` 1–50, default 25) and `searchActorsTypeahead` (no cursor, `limit` 1–100, default 10) search only this AppView's `users` table. Nothing on the search path resolves handles, queries PLC or calls another service. Both routes use `OptionalAuth` and have per-client limiters, `actorSearch` at 30 a minute and `actorSearchTypeahead` at 60 a minute.

- Normalization (`users.NormalizeActorSearchQuery`, applied once in the service): trim, remove bidi control characters, trim again, drop one leading `@`, lower-case. An empty result is 400 `InvalidRequest`. The repository matches the normalized query as given.
- Matching: an account matches when its handle, display name or `origin_username` starts with the query. A query of 3 or more runes also matches as a substring of the handle's first label (the part before the first dot), `display_name` or `origin_username`, so a fragment of a bridge host's domain does not match every bridged handle. A query of 1 or 2 runes matches by prefix only. A `name@host` query also matches a bridged account whose `origin_username` is `name` and whose `origin` starts with `host`, both compared case-insensitively. `%`, `_` and `\` are matched literally.
- Ranking: tier 1 is an exact match: the full handle, the handle's first label, `origin_username` or `name@host`. Tier 2 is a prefix match and tier 3 a substring match. Within a tier, native accounts (no `origin`: NULL or empty) come before bridged ones, then results sort by the highest trigram similarity of the three fields, then by handle and DID in byte order. The `searchActors` cursor is signed with the cursor secret. It carries that whole key and is bound to the normalized query. A cursor used with another query is 400 `InvalidCursor`.
- Exclusions, applied before ranking and `LIMIT`: accounts under an in-force instance ban or an `account_status_restrictions` row, except when the account is the viewer; DIDs with a `deleted_accounts` row; DIDs with a `communities` row, whether active, removed or unhosted. Bridged accounts, aggregators and every `index_source` are included, and blocks in either direction hide nobody.
- Results are `actor.defs#profileView`: `did`, `handle`, `displayName`, `avatar` (the `avatar_small` image URL), the four origin fields, and `aggregator`.
- Storage: migration 124 adds trigram GIN indexes on the handle's first label (`idx_users_handle_first_label_trgm`, on `split_part(handle, '.', 1)`), `display_name` and `origin_username`, which serve the substring tier. It also adds `lower(column) text_pattern_ops` btrees on the same three columns, which serve the prefix and exact matches.

## Lexicon changes

All schema changes are additive and optional, except one. The `actor` parameter on `actor.getProfile`, `getPosts` and `getComments` dropped `format: at-identifier` for a plain string with `maxLength: 2048`. This is an input-loosening exception recorded under "Accepted evolution-rule exceptions" in `docs/LEXICON_PUBLISHING.md`. No lexicon file was added. None of these changes is published yet; publishing follows `docs/LEXICON_PUBLISHING.md`.

## Rollout with Tidepool

- The identity-event refresh and the per-DID lock must be deployed before Tidepool renames anything.
- After Tidepool's rename job finishes, run the sweep with `-clear-identity-cache`, then re-run it until it exits 0. That exit is the Coves half of the gate before the old handles' TLS and DNS are removed.
- Coves must serve the origin lexicon fields before Tidepool writes them. Tidepool re-syncs its vendored lexicons from Coves main (`scripts/sync-lexicons.sh` in Tidepool) after this work merges, and then rewrites every bridged profile once.
- Tidepool must emit bridged handles under the bridge PDS's registrable domain, an `originUrl` that passes the rules above, and byte-counted `originUsername` and `originSoftware` values, or Coves drops the fields.

### Historical Tidepool drift

1. Compare the current source `self` record for the DID with Coves' indexed origin fields, account pairing and delivery progress. Check whether an event was emitted and whether it is pending redrive. Rewinding a cursor cannot recover an event the feed never delivered.
2. Obtain explicit operator approval **before either production action**, specific to its scope. Tidepool's `POST /admin/users/refresh-profile` walks **all live bridged users** and rechecks consent. An unchanged record may produce no event. Do not automatically escalate from refresh to reemit.
3. For an unchanged source, assess `POST /admin/reemit` separately. It deletes and recreates records **across the approved repo**, not just the profile. A failed recreate can permanently delete a record (`RECORD DROPPED`); retrying cannot restore it. Stop and escalate for manual recovery.
4. Before submitting a reemit, verify the JSON body is exactly `{"did":"<approved DID>"}` with the nonempty `did` value matching the approved DID and a known positive `Content-Length` equal to the body length in bytes. **An empty body, `{}`, or a missing or empty `did` selects every active repo.** Never use chunked transfer: Tidepool only decodes the selector when the content length is positive, so an unknown length also defaults to every active repo.
5. Even on HTTP 200, check that `repos` is 1, `failed` is 0 and `result` contains only the approved DID. Inspect that entry for errors and skipped records. Verify the resulting event, indexed sanitized origin and downstream policy decision. An accepted request alone proves none of these. Record any remaining discrepancy: preview and visibility may miss matches and affected participation may remain deferred until a new event or repair.

This procedure is for Tidepool only. Never infer origin from a native handle or require an independent PDS to run Tidepool tooling. Other trusted bridges need their own repair procedures.

## Known open items

- Origin fields are cleared only by a profile event. An identity event that moves a DID off the bridge, or removing a host from `TRUSTED_BRIDGE_PDS_HOSTS`, leaves stored values in place, and they keep showing on views and notifications until the next profile event.
- `originUsername` is stored as written apart from the length and empty checks. Bidirectional-override, zero-width and other control characters are not stripped, which allows display spoofing.
- `AmbiguousActor` is not declared in any lexicon `errors` list, and `getPosts` and `getComments` declare `NotFound` but return `ActorNotFound` (pre-existing).
- OAuth session sync is best effort after the refresh lock is released. Its single statement locks the matching `account_identities` row `FOR SHARE` before updating sessions, so delayed updates cannot reverse a newer rename. A row deleted between the first lookup and the in-lock re-read is treated as transient and redriven. The new handle's own cache row is not purged on refresh.
- Sweep: a cached `hostedBy` fetch failure reports `hostedby-pending` for the rest of the run, so re-run the sweep. A community row that carries sealed PDS credentials reports `error`, because the tool decrypts with a throwaway key.
- Discovering an unknown user whose DID is an untrusted `did:web` can stall the serial user lane for up to 5 seconds.
- Not built here: Caddyfile cleanup of the per-instance handle certificates (a production step after the gate), frontend and mobile display of `@name@host`, the community handle fallbacks in those clients, and community `name` truncation at 63 characters.
