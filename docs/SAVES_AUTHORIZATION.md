# Private saves at sign-in

Approving Saves in ordinary OAuth sign-in authorizes **this instance** to sync existing and future saves in the background and retain a private archive and database copy. Another instance needs separate approval. The provider and authorized apps can read the originals; they are not end-to-end encrypted. See [consent and retention](PRD_SAVES.md#consent-covers-both-coves-copies).

An authorized session uses Save or Saved immediately, without another prompt. A session signed in without the permission needs fresh sign-in and approval. Never queue or replay an action through login. During import show syncing, not an empty list.

## What is requested

Every supported account is eligible by default on a configured AppView. Enrollment requires a dedicated `SAVES_CREDENTIAL_KEY` (base64, 32 bytes, separate from `ENCRYPTION_KEY`, outside the database) and a verified local archive. A missing or unusable key disables enrollment. Dev loopback clients do not offer Saves. Set `SAVES_AUTHORIZATION_ENABLED=false` to disable at startup. The optional `SAVES_PILOT_FILE` controls the whole instance, never individual DIDs. See [emergency controls and launch gates](SAVES_PILOT.md).

Keep `SAVES_CONSENT_VERSION` (default `saves-consent-draft-1`) stable across restarts. Changing it invalidates pending offers and stops private access and sync under existing grants until users approve the new disclosure at sign-in. Ordinary sessions continue, but renewing them no longer extends the old grants’ retention deadlines.

For eligible web and S256 mobile sign-ins, the AppView requests the ordinary scopes plus this owner-only permission under the same OAuth client ID:

```
space:social.coves.feed.saves?authority=self&skey=self&action=read&action=create&action=delete&collection=social.coves.feed.bookmark&manage=create
```

The metadata declares the union. Other sign-ins use the base scopes. If the provider rejects the pushed authorization request with HTTP 400 `invalid_scope`, login retries once without Saves. Never substitute public records or a local-only library.

## Callback and permission

`/oauth/callback` accepts only pending ordinary login state. Web requires the original browser binding and successful login completion. Mobile activates only when the app redeems the ordinary one-time code at `/oauth/mobile/token` with the correct verifier. Token storage alone never enrolls anyone. There is no separate Saves callback, code or return action.

Enrollment requires the intended DID, origin, version, current enrollment generation, open enrollment and exact combined grant. The provider may reorder scope parameters or expand `authority=self` to the owner's DID. Missing, broader or foreign permissions do not authorize Saves. Reads and writes check the requesting session, not just its DID. Background sync can use another eligible grant for the owner; viewers cannot borrow it.

Migration 141 seals combined pending requests in `saves_login_requests` and one rotating credential family per session in `saves_login_sessions`. Ordinary rows hold references, not duplicate combined secrets. Both paths coordinate refresh on the same session. Loss of Saves scope retires private access without ending otherwise valid ordinary access. Ordinary dumps exclude all `saves_*` data. [Restore](PRODUCTION_BACKUPS.md) requires fresh sign-in, approval and import.

## Retention and logout

Responses including errors are `private, no-store`. Authenticate with the ordinary `coves_session` cookie or a sealed session bearer token.

- `GET /oauth/authorize?purpose=saves` returns `purpose`, `consent_version`, `instance`, `account` (verified handle or DID) and `retention_url`. It returns 404 when enrollment is off. This is not a grant check.
- `GET /oauth/authorize/retention` is the public draft retention page when configured. It describes residual copies, not a guaranteed erasure deadline.

There is no separate Saves disconnect. Ordinary `POST /oauth/logout` removes that session’s credentials and retires its grant, including when enrollment is off. It leaves other sessions and PDS originals intact. Sign in again with Saves permission before the deadline to resume the same enrollment.

For each account on this instance, keep the latest ordinary session expiry recorded at Saves activation or successful ordinary token refresh with Saves permission. Logout preserves that deadline. Private sync, validation, nonce updates, failed refreshes and sessions without permission cannot extend it. At expiry there is no grace period. The sweep or next sign-in retires the generation and queues local erasure. A new approval cannot restore the retired copy.

The AppView does not receive confirmation that the provider revoked all access. A rejected refresh affects the individual grant, not the whole enrollment. Neither provider revocation nor a refresh failure by itself queues erasure. Confirmed Space or account deletion triggers local cleanup.

Migration 142 backfills active grants from ordinary session expiry. For a retired grant or missing session there is no reliable deadline, so its coverage ends at migration. The migration reuses `expires_at` after redemption. Rollback leaves those values intact because older code ignores them; reapplying cannot recover coverage for logged-out sessions.

## Archive admission and withdrawal (launch blocked)

Migration 139 does not admit an archive. Even an empty database can have an old archive: cleanup and account deletion can remove all evidence of a previous enrollment. Never adopt the archive returned by status automatically. For isolated validation only, fence old workers, archives and delegations, start with empty private storage and a newly created, isolated archive, and independently verify its identity and provenance before provisioning the `(origin, archive_id, cursor=0)` row in `saves_stream_checkpoints`. Require fresh consent and import. If provenance is uncertain, leave the row absent and Saves off. Never reset a live checkpoint or swap archives in place.

Treat `saves_stream_fences` as private, linkable data even after account deletion. A fingerprint can be matched against a known origin and DID. It denies replay from withdrawn history; it grants no access. The row records the protected archive, first withdrawal time and observation time. Unknown archive means all possible histories; unknown withdrawal time means the original deadline cannot be established. Exclude this table, checkpoints, issues and all other `saves_*` data from backups.

**Do not launch.** Vanilla withdrawal can leave accepted notifications and known-Space metadata even when an owner never returns. Neither elapsed time, status, catalogue absence nor matching record inventories prove retirement. Unknown provenance and withdrawals at least 24 hours old trigger aggregate alerts even after local erasure. Investigate retained copies and credentials without logging owners or items. Measure actual removal against the proposed 24-hour live and 30-day residual limits. Unknown or excessive retention blocks launch; no exception is approved.

### Recovery in isolated validation

Recovery drains filtered sealed snapshots first. A quiet archive can have a committed event beyond the sealed window. If the snapshot cannot advance, resume the live stream from the staged cursor and observe global sequence through the exact target, at most 1,024 events per page. A peer event can establish progress but cannot populate this owner's records. Silence, overshoot, malformed or out-of-order frames, stream failure and archive changes never establish coverage. Partial results stay private. New events can wake waiting work; workers check due jobs every three seconds, retry waiting work after five seconds and preserve failure backoff.

1. **Release precondition:** verify historical backfill (not relay-only; status cannot distinguish them) and socket ownership. In the isolated namespace one vanilla `7916fc1dad44` process must serve the admitted archive and the private debug socket on separate ports of the same literal loopback address. `/metrics` carries no archive identity. No public debug routes, proxy, cache, shared collector, hot swaps or independent restarts. Never log, persist or export raw samples. With workers stopped, set `backfill_verified=true` only for the exact `(origin, archive_id)` in `saves_archive_admissions` after verifying both configuration and provenance. Configure `SAVES_SPACES_DEBUG_ADDR` as in `docker/jetstream-spaces/README.md`. Start the daemon before the AppView, in an earlier clock second. Fence workers and repeat verification before any restart or change. Every new archive defaults to unverified. If binding is uncertain, keep Saves off.
2. **Ordinary recovery.** After grant revalidation, the worker resumes fully drained private archive pages (up to 1,024 scoped frames), checks two authenticated key/CID inventories in batches of 64 pages, and verifies the exact authorized source and account stream. Provider records are evidence only on this path. Only then does it sample `jetstream_ingest_next_seq` (N) directly and require a later same-process `jetstream_ingest_readable_log_durable_seq` ≥ N and an unfiltered committed checkpoint ≥ N−1. The cut stays fixed within an attempt; retries sample anew. It rechecks source, archive, enrollment and scoped target before publishing. An initialized empty writer starts at N=1. Missing, stale or inconsistent samples, stalled durability and trailing crash-lease gaps mean wait, not permission to advance. Only a real subsequent event can move the checkpoint past a gap. Never skip a cursor or change readiness manually. A sync reset or reactivation hides results until recovery succeeds.
3. **Reauthorization after withdrawal.** Keep the history fence and shared archive. After broker cooldown, use only the new enrollment's grant for two complete provider scans. Require matching keys, CID-verified values, the exact personal Space and active owner session. Each 30-second attempt reads at most 64 inventory pages. Seal progress between attempts for the same enrollment, grant session, provider, archive and target. Incomplete scans cannot publish. Recheck the grant, enrollment, admitted archive and pending target transactionally. Publish valid records and report semantic rejections and key conflicts for the current snapshot only. Archived record events invalidate progress and request another scan; they cannot add or delete a save. A sync reset hides the affected library until verification. Quiet snapshots are due for refresh after one minute and expire after 150 seconds without verification. Confirmed deletion withdraws access even during cooldown. Neither elapsed time nor a successful import retires the fence or proves archive erasure.
4. For an independently required **offline replacement only**, stop all workers and block old callbacks, isolate all old delegations, and verify destruction of the prior archive and retained copies. Independently admit an empty, isolated replacement with a never-used ID. Only then may an authorized operator call `saves_replace_verified_archive(origin, expected_old_id, new_id)` in the isolated database. Public execution is revoked. The transaction checks the old identity, resets this origin's projection, jobs and cursor, and retires only attributable old-archive fences. Legacy or unknown history remains denied. Repeat step 1, restart and verify a fresh import. Do not use this operation to restore a dump or to unblock a single owner.
