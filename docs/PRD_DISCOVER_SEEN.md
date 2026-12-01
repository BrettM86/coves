# PRD: Discover Hot with seen posts and away credit

Status: draft for Bretton, revised 2026-11-29 after a /second-opinion mini review. Decisions 1-8 settled; Bretton approved the build on 2026-11-29 in the project thread on 2026-11-29; open points are listed at the end. Design discussion: Claude Doc "Discover ranking with seen posts: design" (https://claude.ai/artifact/NxpzbztmPvpM6DSQfzjSFo). Code references are to backend main `06edfd7`. This is phase 4 of `PRD_FEED_GENERATORS.md`, changed in one way: it alters `discover-hot` in place instead of adding a new built-in.

## Summary

Discover Hot shows every viewer the same order. A viewer who opens the app once a day never sees yesterday's big posts, because decay has already pushed them below fresh small ones. A viewer who scrolls all day gets the same top posts on every refresh.

Two rules fix this for signed-in viewers on Discover Hot only:

1. **Seen posts are removed.** A post the viewer has seen does not come back in Discover Hot.
2. **Time away does not count against a post.** The hours a viewer was absent, up to 12 (20 before 2026-11-30), are subtracted from a post's age before decay.

A viewer who is always around gets today's ranking minus what they have seen. A viewer returning after a day gets the best posts they missed first.

Seen data does not exist yet. The lexicon defines it (`sendInteractions`, `interactionSeen`) but nothing serves, stores or reports it. This PRD builds collection and the ranking change.

## Out of scope

- Anonymous Discover, Discover New and Top, Home, community feeds, comments, search. Their order does not change.
- The shared hot formula (`hotRankSQL`), the community adjustment, the hosted bonus, the repetition penalty, the snapshot and checkpoint design.
- Forwarding interactions to third-party generators (phase 5).

## Lexicon

No breaking change. `sendInteractions` is already published (`docs/LEXICON_PUBLISHING.md:289`), `feed` is required, every field on an interaction is optional, and the output is `{}`.

Two additive changes, republished per `docs/LEXICON_PUBLISHING.md`:

- The `sendInteractions` description drops "not served until a later phase".
- `sendInteractions` gains an `errors` array declaring `UnknownFeed`, as `getFeed` does.

The 100-item cap stays a runtime check. Adding `maxLength` to the published array would fail the breaking-change check.

## Seen collection (backend)

### Endpoint

Serve `social.coves.feed.sendInteractions`, registered under its lexicon id, `RequireAuth`, body limit `reqbody.LimitLarge` (100 items with 2,000-byte `feedContext` exceed `LimitMedium`).

| Input | Response |
| --- | --- |
| `feed` missing or not an at-uri | 400 `InvalidRequest` |
| `feed` not a registered generator | 400 `UnknownFeed` |
| `feed` registered with `acceptsInteractions` false | 400 `InvalidRequest` |
| More than 100 interactions | 400 `InvalidRequest` |
| `interactions: []` | 200 `{}` |

Per interaction:

- It is stored as seen only when `event` is exactly `social.coves.feed.defs#interactionSeen` or `social.coves.feed.defs#clickthroughItem`. Short names do not match.
- `item` must be at most 512 bytes, with a DID authority and a post collection (`posts.IsPostCollection`: postv2 and legacy `post`).
- Anything else is accepted and dropped.
- Storage is `INSERT ... SELECT ... FROM posts WHERE uri = ANY($1) ON CONFLICT DO NOTHING`, so only posts the AppView has indexed are stored. This bounds storage per viewer to real posts.

Rate limit: a new DID-keyed limiter of 30 calls per minute per viewer, on top of the global per-IP limiter. Named limiters key on IP today (`ratelimit.go:79`), so this is new middleware, and the route classifier in `routes/registration_test.go` needs the new route.

### Generator records

`acceptsInteractions` becomes true on the post built-ins: `discover-hot`, `hot`, `new`, `top`. It stays false on the comment built-ins. `EnsureBuiltinRecords` already rewrites records that differ. Tests that pin the old value and change deliberately: `registry_test.go:187`, `generators_test.go:182`, and `docs/FEEDS.md:29`.

### Storage

Table `feed_seen_posts`: `(viewer_did, post_uri, first_seen_at)`, primary key `(viewer_did, post_uri)`, index on `first_seen_at`.

- Rows expire 7 days after `first_seen_at`. Removal only matters inside the newest-5,000 window, which is about a day, so longer history buys nothing. The sweep runs hourly in batches of 10,000, in the style of the notification retention job.
- Seen and session writers take `pg_advisory_xact_lock_shared(ErasureLockKeySQL)` like other per-user writers, so a write racing an account erasure cannot recreate rows after it.
- `postgresUserRepo.Delete` (`user_repo.go:467`) deletes the viewer's seen rows and session row.
- When a post or its author is deleted, other viewers' seen rows for it stay until they expire. They hold no content and expire within 7 days.
- Seen data stays in the AppView. It is never written to a repo, never federated, never returned by any API. Logs never put a post URI next to a viewer DID.

## Seen reporting (clients)

Web and mobile, signed-in viewers only, on Discover, Home and community post feeds.

- Clients learn the built-in at-uris from `describeFeedGenerator` and `getFeedGenerators`, never by building them from a hardcoded DID (local dev uses a different `SERVER_DID`). Mapping: Discover hot is `discover-hot`; Discover new and top are `new` and `top`; Home and community hot, new and top are `hot`, `new` and `top`.
- A post counts as seen when at least half of its card has been on screen for one second.
- Events are deduplicated per session and batched. A batch is sent every 15 seconds or at 20 items, whichever comes first, and when the app or tab goes to the background. Each carries the feed's at-uri, the response's `reqId`, and the item's `feedContext` when present.
- Opening a post from a feed sends `clickthroughItem`.
- Posts opened from search, notifications or a direct link are not reported, because `sendInteractions` requires a `feed`.
- A failed send is dropped. Reporting never blocks or surfaces an error in the UI.
- Reporting is optional for a client. A client that never reports gets away credit and no removal.

## Ranking (backend)

All changes are in the Discover Hot path for a signed-in viewer. `discoverHotAlgorithmVersion` becomes 4; `discover_hot_algorithm_version_test.go:37` changes with it.

### Seen removal

- The candidate query still takes the newest 5,000 visible posts. Seen posts count toward the 5,000. The posts the viewer had seen at build time are then dropped before `copyDiscoverHotCandidates`, so they take no stored-candidate capacity and never enter checkpoint state.
- The floor is that point in time: the oldest of the 5,000 candidates. When the unseen ones run out, the feed ends normally and clients show their existing end-of-feed state. No tighter floor is added until the simulation shows the tail is a problem.
- The per-page exclusion pass (`markExcludedDiscoverHotCandidates`) also excludes posts the viewer saw after the build but **before the input checkpoint was created** (`first_seen_at < checkpoint.created_at`). Posts seen after that do not change the page. This keeps "a GET never advances shared state, so replays return the same page" (`docs/FEEDS.md:156`): a retry returns the same posts even if the client reported some of them as seen in between. A test proves this.
- `docs/FEEDS.md:112` is updated: blocked and invisible posts do not count toward the 5,000, seen posts do.

### Viewer sessions

Table `discover_hot_viewer_sessions`: `(viewer_did, session_start, last_request_at, previous_session_end)`, one row per viewer.

Every valid Discover Hot request from a signed-in viewer counts as activity: getFeed with `discover-hot`, getDiscover with sort `hot` or no sort, first pages and cursor pages alike. A request that fails (400 `InvalidCursor`, 503 `DiscoverUnavailable`, any other error) does not touch the row.

At request time `now`, in one atomic `INSERT ... ON CONFLICT ... DO UPDATE`:

| State | Change |
| --- | --- |
| No row (first visit, and every viewer at deploy) | Insert `session_start = now`, `last_request_at = now`, `previous_session_end = now - 12 h` (20 h before 2026-11-30) |
| `now - last_request_at <= 30 min` | `last_request_at = now`, at most once a minute |
| `now - last_request_at > 30 min` | `previous_session_end = last_request_at`, `session_start = now`, `last_request_at = now` |

This row is the one piece of state a Discover GET advances. It feeds only snapshot builds, never a page served from an existing checkpoint, so cursor replays are unaffected.

### Away credit

At snapshot build, for a candidate with score at least 0:

```text
away     = [previous_session_end, session_start]
credit   = min(12 h, length of the overlap of [created_at, T] with away)
age_eff  = max(age - credit, 0)
rank     = (1 + adjustment * ln(1 + score) + hosted_bonus) / (age_eff + 2)^0.8
```

- `T` is the snapshot's ranking time. Credit depends only on the session row, which is fixed for the whole session, so rebuilding a snapshot mid-session does not cancel a catch-up.
- A first visit uses the same formula with a 12-hour away window, so a post 5 hours old gets 5 hours of credit, not 12.
- `age_eff` is clamped at 0 before the power, so the rank stays finite.
- Negative-score posts get no credit, so credit never pushes a downvoted post further down.
- Only the latest absence counts. A post missed in one absence and not reached in the next session decays normally from then on.
- With zero credit and no seen rows the rank equals version 3 exactly; a test pins this, alongside the existing SQL equivalence test.

## Simulation gate

After chunk 5, on the integration branch and before anything merges to main, run a read-only re-ranking of a production snapshot with the version 4 code (read-only transaction, statement timeout, as for the 2026-11-06 gravity change). Production has no seen rows, so seen sets are simulated as "the top N of the version 3 order". Record in `docs/FEEDS.md`:

- How many hours the 5,000 candidates cover.
- The first 50 posts for a viewer away 20 hours, and for a viewer who has seen the top 100, 300 and 1,000.
- Hosted posts in the first 50 for the returning viewer (7 to 8 today).
- The scores and ages of the last 50 unseen posts for those viewers, to judge whether a tighter floor is needed.

This is a stop: Bretton approves the 20-hour away-credit cap from these numbers before the merge.

## Chunks

| # | Chunk | Repo |
| --- | --- | --- |
| 1 | Seen table, index, retention sweep, account-deletion cleanup, erasure lock | Backend |
| 2 | `sendInteractions` endpoint, DID limiter, generator records, lexicon `errors` and description | Backend |
| 3 | Viewer session table and transitions, away credit in the snapshot build, version 4 | Backend |
| 4 | Seen removal before candidate storage, checkpoint-bounded per-page exclusion, replay test | Backend |
| 5 | Version 4 docs in `docs/FEEDS.md` | Backend |
| — | Simulation gate (stop for Bretton) | — |
| 6 | Impression reporting | Web |
| 7 | Impression reporting | Mobile |

Backend deploys before the clients. Chunks 3 and 4 are safe to deploy before any client reports: with no seen rows only away credit applies. The privacy policy line must be live before chunk 2 deploys. Full `/second-opinion` review before merge and before deploy.

## Risks

- Away credit lifts old high-vote posts, which are mostly bridged. The simulation checks the hosted share.
- If 5,000 candidates cover much less than the 12-hour cap, the catch-up is shorter than the cap and the bound needs raising, with its snapshot build cost.
- On deploy day every signed-in viewer is a first visit and gets a 12-hour catch-up.
- Version 4 invalidates outstanding Discover Hot cursors once; clients restart from page one.
- Released mobile builds report nothing until a store release.
- This starts storing per-viewer viewing history for 7 days.
- Over-reporting (a fast fling past a post) removes posts the viewer did not really read. The one-second rule limits it.
- Report batches share the global 100 per minute per IP budget with feed reads. At one batch per 15 seconds that is 4 calls a minute per client.

## Decisions (Bretton, 2026-11-29)

1. Seen means client-reported impressions, not server-served pages.
2. Seen posts are removed from Discover Hot, not demoted.
3. Away credit is capped at 20 hours, to be tuned. Bretton lowered the cap to 12 hours on 2026-11-30, before deploy, to make the change less drastic and tune from there.
4. Seen is collected on Discover, Home and community feeds; reporting stays optional in the lexicon and for clients.
5. Discover Hot changes in place.
6. The floor is the existing 5,000-candidate bound; no tighter floor for now.
7. The reporting rate limit is keyed per viewer DID, on top of the global per-IP limiter.
8. Other viewers' seen rows for a deleted post or author expire on their own; no scrub at deletion.

## Open points

- Privacy policy wording.
- Whether "20 hours" was meant as the away-credit cap (assumed here).

## Implementation notes

Built by /prd-loop on `prd/prd_discover_seen`, five chunks squashed in order:

- 01 Seen table, retention, erasure — 32689d99
- 02 sendInteractions endpoint, DID limiter, generator records, lexicon — 54d13846
- 03 Viewer sessions, away credit, version 4 — a472aa16
- 04 Seen removal and checkpoint-bounded exclusion — 8d09fedd
- 05 Version 4 docs — d7638828

### Deviations and choices against the PRD text

- A request with no `interactions` field returns 400 `InvalidRequest`. The lexicon marks the field required; the PRD's table did not list this case.
- A first page has no input checkpoint, including one served from a snapshot reused within 30 seconds, so it excludes every seen row at request time. Only cursor pages use the `first_seen_at < checkpoint.created_at` bound. A first-page retry can therefore drop posts reported seen in between.
- The seen and session writers use the existing `erasureGateTx`: the shared `ErasureLockKeySQL` lock under READ COMMITTED, then the `deleted_accounts` check. The shared lock alone does not stop a waiting writer from recreating rows after an erasure commits.
- Deleting the session row on account erasure landed in chunk 3, not chunk 1, because the table did not exist before it. The PRD's `user_repo.go:467` reference is the erasure-lock line inside `Delete`, which starts at line 441.
- The session upsert runs in the page transaction, so a failed request leaves the row untouched. The build runs on its own connection and ranks with the projected post-transition window. The build request's page commits the window the build ranked with, but never moves the stored session window backwards. Accepted residual: two overlapping requests from one viewer that straddle the 30-minute boundary can leave one snapshot ranked with the older window until its next rebuild. The stored row always holds the newest transition.
- Checkpoint dedup keeps a checkpoint's original `created_at`, so a page from a deduplicated cursor can serve a post seen between that checkpoint's first creation and the later identical first page. Accepted by review.
- Session rows never expire; only account erasure deletes them (one row per viewer). The PRD set no expiry.
- The DID-keyed limiter's 429 log carries no identity. IP-keyed limiters log the IP once.
- The route classifier test now gives each synthetic client a distinct DID.
- Migrations 101 and 102 collide with unmerged `prd/prd_mini` (101, 102) and `prd/prd_signup` (101 to 103). Whichever merges second renumbers.

### Open deferred findings

- `first_seen_at = now()` is transaction start. A seen transaction that starts before a checkpoint and commits between a cursor read and its replay can drop one already-reported post from the replay (a window of milliseconds). `clock_timestamp()` would narrow it, not close it.
- `awayCredit` (`internal/core/discover/hot_ranking.go:138`) returns 0 only when both window ends are zero; with `&&` instead of `||`, a window with only `End` set would credit every post. No current code path builds such a window.
- The DID-keyed limiter falls back to IP keying at 30 per minute when no DID is present. Unreachable behind RequireAuth today.
- sendInteractions has no handler test for the empty-record-key filter, dedup, or the all-dropped case; the e2e test checks `200 {}` but not that a `feed_seen_posts` row exists.
- Viewer-session tests seed rows with Postgres `now()` but posts with Go `time.Now()`; more than about 5 minutes of host/database clock skew (Docker Desktop on the Mac) breaks them.
- No test catches a future refresh of `created_at` on checkpoint dedup; the retention boundary test does not bracket 7 days from below (no row at 168 h - 1 min); no test proves the retention sweep's `SKIP LOCKED`.

### Pre-merge review (2026-11-30)

A full /second-opinion of the branch against main found no Critical findings and two Important ones, both fixed in 627887f8. First, the erasure gate on the non-build session writer (cursor pages and reused snapshots) had no test; the erased-viewer test now covers both paths. Second, sendInteractions answered a client cancel or deadline with a 500 and an ERROR log; it now answers 400 `RequestCanceled` or 504 `Timeout`, logs at Debug, and has writer-error handler tests. The same commit wrapped the session writers' erasure-gate errors, corrected the session file's header comment, removed the test-only snapshot wrapper, and fixed the "served in a feed" comments. A codex re-review was clean.

Unapproved scope proposals: an erasure lock-wait race test for the session writer; snapshot durability after a failed page.

### Simulation result for the decision

The PRD's "7 to 8 hosted in the first 50 today" no longer holds. The candidate window is now about 4.7 days after the lemmy.world bridge, and version 3 gives 0 to 2 hosted posts in the first 50. The 20-hour returning viewer's first 50 has 0 hosted posts under every stand-in key and at the 3.0 maximum. Details are in [FEEDS.md](FEEDS.md#version-4-simulation-2026-11-30). Bretton kept the away-credit cap at 20 hours on 2026-11-30, then later that day lowered it to 12 hours to make the change less drastic (algorithm version stays 4, never deployed); the 12-hour simulation is in [FEEDS.md](FEEDS.md#12-hour-cap-simulation-2026-12-01). Hosted-community visibility for returning viewers (0 of the first 50 in the simulation) was addressed by the hosted floor (below).

### Hosted floor (2026-11-30)

Bretton chose a hosted floor over a larger hosted bonus or an undecayed bonus: at least 1 hosted post in every 10 emitted, aggregator posts included. A larger bonus was erratic in the simulation (6.0 gave a 20-hour returning viewer 10 hosted posts but a viewer who had seen the top 300 only 1, and 5 to 13 across bonus keys); the floor gave 5 of the first 50 for each viewer measured (away 20 hours, seen top 300, anonymous) under each of 20 keys. The floor looks only at each community's stream head, so a downvoted hosted head keeps its community out of the floor until it is emitted; looking past it would need per-post checkpoint state and was not built. Details are in [FEEDS.md](FEEDS.md#ranking). The count of posts since the last hosted post is checkpoint state and hosted-ness is frozen in the snapshot (migration 103). The algorithm version stays 4: version 4 had merged but never deployed, so no version 4 snapshot or cursor exists in production.

### Publishing and privacy

- The lexicon edits (sendInteractions errors and description) were published on 2026-11-30.
- Privacy policy wording must be live before chunk 2 deploys.

Migration numbers at merge (2026-11-30): origin/main's highest migration was still 100, so this branch keeps 101 (`feed_seen_posts`) and 102 (`discover_hot_viewer_sessions`). The unmerged `prd/prd_mini` (101, 102) and `prd/prd_signup` (101-103) branches renumber past 102 when they merge.
