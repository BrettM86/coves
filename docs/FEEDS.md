# Feeds

## Surfaces

Every post list is a Postgres query in the AppView. Coves serves its own built-in feed generators through `getFeed` (below) and serves no `getFeedSkeleton`. `getTimeline`, `getDiscover` and `getCommunity` are aliases of `getFeed`: each maps its `sort` to a built-in and calls the same code as `getFeed`.

| Route | Auth | Scope | Served by |
| --- | --- | --- | --- |
| `/xrpc/social.coves.feed.getFeed` | `OptionalAuth` (scope `home` requires a viewer) | `home`, one community, or `all` | The requested built-in |
| `/xrpc/social.coves.feed.getTimeline` | `RequireAuth` | `home`: communities the viewer subscribes to | getFeed; `sort` `hot` (default), `new`, `top` |
| `/xrpc/social.coves.feed.getDiscover` | `OptionalAuth` | `all`: every community | getFeed; `sort` `hot` (default) is `discover-hot`, `new`, `top` |
| `/xrpc/social.coves.communityFeed.getCommunity` | `OptionalAuth` | `community`: one community | getFeed; `sort` `hot` (default), `new`, `top` |
| `/xrpc/social.coves.feed.searchPosts` | `OptionalAuth` | Every community, or one | Its own query |

On the `OptionalAuth` routes a signed-in viewer gets their own vote state and block filtering. An anonymous caller gets neither.

The community feed is served as `social.coves.communityFeed.getCommunity`, and no `communityFeed.*` lexicon exists. The frontend and mobile clients call the served name. The `feed/getCommunity.json` and `feed/getAll.json` lexicons were published with no route; both files are deleted and the published schemas are to be unpublished (see [Retired schemas](LEXICON_PUBLISHING.md#retired-schemas)). `social.coves.feed.getFeed` (below) replaces the post list endpoints. The old endpoints stay as aliases so released clients keep working, and are to be removed after the clients switch. Register every new endpoint under its lexicon id.

An alias accepts only `sort` `hot`, `new` or `top` (absent is `hot`); any other value is 400 `InvalidRequest`. `limit`, `timeframe`, `cursor` and `community` pass through, so validation, error codes, viewer state and moderation are getFeed's. Two old rules are kept: getTimeline answers 401 `AuthenticationRequired` without a signed-in viewer, and getCommunity validates `sort`, `limit` and `timeframe` before it resolves the community and applies no length cap to `community` (an unknown long identifier is 404 `CommunityNotFound`). Responses are getFeed's (`feed`, `cursor`, `reqId`).

## getFeed and feed generators

`social.coves.feed.getFeed` takes `scope`, an optional `feed` (a generator at-uri), and for scope `community` a `community` identifier. The built-in generators are `hot` (scopes `home` and `community`), `new` and `top` (scopes `home`, `community` and `all`), and `discover-hot` (scope `all` only). `hot` reproduces the old Timeline Hot and community Hot queries: the same ranking, candidate bound, blocks and visibility. `new` and `top` reproduce the old New and Top queries on Timeline and the community feed: the same order, blocks, visibility, and on `home` the level 1-2 frequency thresholds, with no candidate bound; on `all` they reproduce Discover New and Top, including Discover's blocks and its exclusion of instance-removed communities. `discover-hot` is Discover Hot: the same snapshot, ranking, diversity selection, hydration-race refill and `discover-hot-v1` cursor (carried inside the envelope), which getDiscover with sort `hot` or no sort also serves; its pages come back already hydrated, and its capacity refusals are 503 `DiscoverUnavailable` with `Retry-After: 30`. An omitted `feed` uses the instance default for the scope: `hot` for `home` and `community`, `discover-hot` for `all`. `hot` is not offered at scope `all`, and `discover-hot` is not offered at `home` or `community`; both return 400 `UnsupportedFeedScope`.

`timeframe` is validated for every feed, as the old feeds did: one of `hour`, `day`, `week`, `month`, `year`, `all`, anything else is 400 `InvalidRequest`. It defaults to `day`. `top` keeps only posts created within it (`all` keeps every post); `hot` and `new` ignore it. The cursor does not bind it, as the old Top cursors did not. Scope `thread` returns 400 `UnsupportedFeedScope`. An unregistered `feed` returns 400 `UnknownFeed`; scope `home` without a signed-in viewer returns 401.

Built-in generator at-uris are `at://<SERVER_DID>/social.coves.feed.generator/<rkey>`, built from the configured `SERVER_DID` without a PDS login. At startup the AppView logs into the server's own PDS account (`SERVER_HANDLE` / `SERVER_REPO_PASSWORD`, not the PDS admin) and writes each built-in `social.coves.feed.generator` record into that account's repo: a missing record is created, a changed one is rewritten with its original `createdAt`, an unchanged one is left alone. A missing credential, failed login or failed record write logs an ERROR and boot continues; getFeed serves regardless and the records sync on the next restart. This login replaced the earlier instance credential check, whose token nothing used.

Feed pickers use two public queries that take no auth. `social.coves.feed.describeFeedGenerator` returns `did` (the configured `SERVER_DID`) and `feeds`, the at-uris of the registered built-ins in registration order. `social.coves.feed.getFeedGenerators` takes up to 25 repeated `feeds` at-uris and returns a `generatorView` (`uri`, `did`, `displayName`, `description`, `kind`, `scopes`, `acceptsInteractions`, which is `true` for `hot`, `new`, `top` and `discover-hot` and `false` for the comment built-ins) for each registered one, in request order; unknown at-uris are omitted. A missing `feeds`, more than 25, or a value that is not an at-uri returns 400 `InvalidRequest`.

`social.coves.feed.sendInteractions` (POST, `RequireAuth`, body limit 1 MiB) takes a generator at-uri in `feed` and up to 100 `interactions`. A missing `feed` or one that is not an at-uri, a feed whose `acceptsInteractions` is `false`, a missing `interactions`, or more than 100 interactions returns 400 `InvalidRequest`; an unregistered feed returns 400 `UnknownFeed`. The response is `{}`. Only events `social.coves.feed.defs#interactionSeen` and `social.coves.feed.defs#clickthroughItem` are stored, and only when `item` is at most 512 bytes and is a post at-uri (`postv2` or legacy `post`) with a DID authority. Every other interaction is accepted and dropped. Stored items go into `feed_seen_posts` for the viewer, only for posts the AppView has indexed; a post already stored keeps its `first_seen_at`. The write takes the shared erasure lock and writes nothing for an erased account. Seen rows are never returned by any API, and no log line puts a post URI next to a viewer DID.

The getFeed cursor is described under [Cursors](#cursors).

### Cost (posts)

Measured 2026-11-19 by `TestFeedQueryCost_OldVersusRankAndHydrate` (`EXPLAIN (ANALYZE, BUFFERS)`, page size 15) on the PostgreSQL test database after `ANALYZE`, before the old queries were removed: 24,000 posts, 12,000 community admissions, 12 communities, 301 users, 608 subscriptions (the viewer at levels 1-5, 3, 3, 3, with one community block and one user block). "Old" is the previous single query, measured through its verbatim copy in the oracle (`internal/db/postgres/feed_oracle_test.go`) while the old code still existed; "rank" is the built-in generator's query and "hydrate" the read by URI of the rank query's first page.

| Surface | Query | Execution | Planning | Shared hit | Shared read | Rows |
| --- | --- | --- | --- | --- | --- | --- |
| Timeline hot | Old | 261.832 ms | 4.229 ms | 128,708 | 0 | 16 |
| | Rank | 192.693 ms | 2.952 ms | 118,569 | 0 | 16 |
| | Hydrate | 0.346 ms | 1.172 ms | 214 | 0 | 15 |
| Timeline new | Old | 11.513 ms | 2.692 ms | 9,336 | 0 | 16 |
| | Rank | 11.216 ms | 1.767 ms | 9,282 | 0 | 16 |
| | Hydrate | 0.317 ms | 1.244 ms | 207 | 0 | 15 |
| Community hot | Old | 35.336 ms | 1.184 ms | 27,626 | 0 | 16 |
| | Rank | 31.050 ms | 0.827 ms | 21,689 | 0 | 16 |
| | Hydrate | 0.374 ms | 0.693 ms | 252 | 0 | 15 |
| Community top (day) | Old | 0.961 ms | 1.032 ms | 901 | 0 | 16 |
| | Rank | 0.686 ms | 0.502 ms | 544 | 0 | 16 |
| | Hydrate | 0.372 ms | 0.650 ms | 259 | 0 | 15 |
| Discover new | Old | 0.211 ms | 1.024 ms | 148 | 0 | 16 |
| | Rank | 0.131 ms | 0.579 ms | 97 | 0 | 16 |
| | Hydrate | 0.287 ms | 0.987 ms | 163 | 0 | 15 |
| Discover top (day) | Old | 0.217 ms | 1.190 ms | 150 | 0 | 16 |
| | Rank | 0.131 ms | 0.651 ms | 99 | 0 | 16 |
| | Hydrate | 0.287 ms | 0.980 ms | 175 | 0 | 15 |

Rank plus hydrate executes faster than the old query on timeline hot (193.0 ms against 261.8 ms) and community hot (31.4 ms against 35.3 ms), and the same on timeline new (11.5 ms against 11.5 ms). On the cheap surfaces the second read adds 0.10-0.21 ms of execution (community top 0.10 ms, Discover new and top 0.21 and 0.20 ms) and, counting planning too, 0.22 ms on community top, 0.75 ms on Discover new and 0.64 ms on Discover top. The hydrate plan reads posts by primary key or a `uri` index (a bitmap AND with another index allowed), at most one row per page entry; the test fails otherwise. Discover Hot already ranked then hydrated and is not compared.

#### Production (2026-11-19)

Measured on production with `EXPLAIN (ANALYZE, BUFFERS)` inside `BEGIN TRANSACTION READ ONLY` (10 s statement timeout, rolled back), the same query text as the test with real parameters, warm cache (second of two runs; shared reads were 0): the viewer with the most subscriptions (15), the community with the most live posts (3,519), the `day` timeframe for top, page size 15. Production then held 51,098 posts, 38,996 admissions, 1,730 communities, 15,077 users and 74 subscriptions. The hydrate input was the URIs the matching rank query returned (10 on community top, where only 10 posts were from the last day). Rank + hydrate is the sum of the two queries; the extra round trip between them is not included.

| Surface | Old execution | Rank + hydrate execution | Old planning | Rank + hydrate planning | Old shared hit | Rank + hydrate shared hit |
| --- | --- | --- | --- | --- | --- | --- |
| Timeline hot | 1,054.637 ms | 985.848 ms (979.582 + 6.266) | 41.499 ms | 32.791 ms | 278,276 | 258,380 |
| Timeline new | 805.409 ms | 606.527 ms (604.308 + 2.219) | 12.674 ms | 12.455 ms | 340,085 | 261,591 |
| Timeline top (day) | 5.534 ms | 6.246 ms (4.048 + 2.198) | 11.887 ms | 12.453 ms | 1,796 | 1,841 |
| Community hot | 467.413 ms | 439.230 ms (436.359 + 2.871) | 4.820 ms | 6.214 ms | 103,652 | 90,012 |
| Community new | 13.796 ms | 15.514 ms (12.742 + 2.772) | 4.005 ms | 6.473 ms | 716 | 1,077 |
| Community top (day) | 0.965 ms | 2.404 ms (0.535 + 1.869) | 4.115 ms | 4.504 ms | 197 | 464 |
| Discover new | 13.712 ms | 15.223 ms (12.893 + 2.330) | 5.016 ms | 9.278 ms | 797 | 1,080 |
| Discover top (day) | 13.659 ms | 15.055 ms (13.002 + 2.053) | 5.072 ms | 9.115 ms | 911 | 1,198 |

On production the expensive surfaces got cheaper (timeline hot 69 ms, timeline new 199 ms, community hot 28 ms less execution) and the cheap ones cost 0.7-1.7 ms more, almost all of it the hydrate read (2-3 ms on production against 0.3 ms on the test database). Every hydrate plan read posts through `posts_uri_key`, alone or ANDed with `idx_posts_community_created`. Timeline hot and new take 0.6-1.1 s on production with either query; that cost is in the rank query and predates this change.

## Visibility

Every post read goes through `visiblePostsPredicate` in `internal/db/postgres/post_visibility.go`, bound by `visiblePostsJoin` in the feed queries and Discover Hot; only the Discover Hot baseline calls the predicate directly. The public sees accepted posts whose accepted CID matches the post's CID, and legacy posts with no admission row. The author also sees their own posts in other admission states. An active moderation removal hides a post from everyone. `post.get`'s moderated-post gate and notifications use `admittedPostsPredicate`, the admission half without removal hiding. A new read path, count or search must use this predicate rather than restate it, or pending and removed posts leak through that path while the feeds hide them. The admission rules are in [POSTS.md](POSTS.md).

Community `visibility` (public, unlisted, private) is not consulted on any read path. Posts in a private community appear in Discover, Timeline, the community feed and search for anyone. This is an open backlog issue.

## Blocks

`viewerBlockFilters` in `internal/db/postgres/viewer_block_filter.go` renders both block kinds. Each caller names its surface:

- `aggregateSurface` (Discover, Timeline, searchPosts without `community`): author blocks and community blocks apply.
- `explicitSurface` (the community feed, searchPosts with `community`): author blocks only.
- searchComments: blocks of the commenter and of the root post's author always apply; a block of the root post's community applies unless `community` is given. It is the one comment read that applies community blocks.

A community block is an aggregate-feed mute. This is a product decision that matches Reddit and Lemmy: the community's own feed, post permalinks and comment threads stay reachable. Comment queries filter author blocks with their own clauses on `commenter_did` and ignore community blocks. An authenticated `community.get` returns `viewer.blocked` so clients can draw the block toggle.

## Cursors

Every feed cursor is `base64(payload::hex(HMAC-SHA256(payload)))` keyed by `CURSOR_SECRET`. Production config refuses to start when `CURSOR_SECRET` is unset (it falls back to a public dev constant), a `CHANGE_ME` placeholder, or shorter than 16 characters. Rotating it invalidates every outstanding cursor on every feed and reshuffles the Discover hosted bonus. A tampered or malformed cursor returns 400 `InvalidCursor`.

The getFeed cursor is a signed envelope around the generator's own cursor, bound to the feed at-uri, scope, community DID and viewer DID; replaying it with any of those changed, or tampering with it, returns 400 `InvalidCursor`. Alias cursors are getFeed cursors: a getTimeline, getDiscover or getCommunity cursor pages the matching getFeed feed and scope, and a request for a different feed, scope, community or viewer, through any alias or getFeed, rejects it. Cursors issued before the old endpoints became aliases are not envelopes; each gets a one-time 400 `InvalidCursor` at deploy, with no compatibility shim, and clients restart from page one. Known limitation: the envelope stays within the lexicon's 500-character cursor bound only for post URIs up to about 200 characters. A longer post URI still pages, because the handler never rejects a server-signed cursor for its length, but that cursor exceeds the published bound.

Inside the envelope, the `hot` generator's cursor carries `created_at::uri::query_time`, not the rank. The next page recomputes the anchor post's rank from its current row at the pinned query time with the same SQL expression as the candidates, so float rounding is identical on both sides of the comparison and posts do not drift across pages as time passes.

## Hot rank

```text
(SIGN(score) * LN(ABS(score) + 1) + 1) / (GREATEST(age_hours, 0) + 2)^0.33
```

The age-decay exponent (`hotRankGravity` in SQL, `discoverHotGravity` in Discover) changed from 1.5 to 0.8 on 2026-11-06, with Discover algorithm version 3, to make the top of the feed less recency-heavy. In a production simulation the top 25 posts' median age went from about 1.6 hours to about 3 hours, and their median score from 10 to about 27. On 2026-12-17 the exponent changed from 0.8 to 0.33, with Discover algorithm version 5, because post volume grew from about 800 to about 2,000 posts a day after the lemmy.world bridge went live on 2026-11-21, and the logged-out first page's median age had drifted to 1.3 hours. A simulation on 72 hours of production posts at 0.33 gave a first-25 median age of about 3.9 hours, an oldest post of about 16 hours, and a median score of about 200 (from about 38). Version 5 changes only the exponent.

The numerator is log-damped because bridged and federated communities import vote counts in the hundreds: going from 0 to 10 votes counts as much as going from 10 to about 120, so votes alone cannot hold a post at the top indefinitely. At exponent 0.33 the decay is slow: a 782-vote post ranks about 2.61 at 24 hours and 2.11 at 48 hours, against 0.78 for a 0-vote post a few minutes old, and falls below that fresh post only after about 41 days. What keeps an old high-vote post off the first page in practice is competition from newer posts that also have votes, plus Discover's community adjustment and repetition penalty. Changing the exponent does not invalidate Timeline and community Hot cursors, which carry no version, so a viewer scrolling Hot during the deploy can see a post repeated or skipped once. The hosted bonus maximum of 3.0 was not re-measured at 0.33; it reaches less far than at 0.8, and the hosted floor (below) is what guarantees hosted posts a place. A zero-vote post keeps a numerator of 1. `SIGN`/`ABS` keep the expression defined for negative scores, since `LN` of a non-positive value errors in Postgres. `GREATEST(age, 0)` ranks a future-dated post as brand new instead of boosting it, and ingestion also clamps future `createdAt`.

`hotRankSQL` in `internal/db/postgres/feed_repo_base.go` is the only builder of this expression. The live `ORDER BY` and the cursor comparison both call it so they cannot drift. Timeline Hot and community Hot use it. Discover Hot ranks in Go and must equal this formula at neutral settings. Do not change the shared formula to tune Discover.

Timeline Hot and community Hot rank only the newest 5,000 visible posts in scope, and the feed ends after them. New, Top with timeframe `all`, and search reach older posts. Discover Hot has the same bound on its candidates. Posts the viewer cannot see or has blocked do not count toward the 5,000. Posts a signed-in viewer has already seen do count toward Discover Hot's 5,000 and are then removed from the snapshot. Timeline and community Hot recompute the bound on every page, ignoring the cursor, so posts added or removed during a scroll move it and the feed can end earlier or later. A page can come back empty after a cursor. Discover Hot fixes its candidates in the snapshot.

## Sorts and parameters

Feeds sort `hot` (default), `top` or `new`. `top` takes a timeframe of hour, day, week, month, year or all, and the feeds default it to day. `limit` is 1 to 50 with default 15. A limit above 50 is a 400, not a silent cap; zero, negative, non-numeric or absent becomes 15. `ORDER BY` clauses come only from the `feedSortClauses` whitelist, and ties break on `created_at DESC, uri DESC`.

The `community` parameter is a plain string, not `at-identifier`. It accepts a DID, a handle with or without the `c-` prefix, `name@origin`, `!name@origin`, or a bare local name, all resolved by `ResolveCommunityIdentifier` (see [COMMUNITIES.md](COMMUNITIES.md)). Dropping `at-identifier` was an accepted lexicon breaking change.

## Search

`social.coves.feed.searchPosts` lives under `feed.*` because that is the read-many namespace that returns `{feed, cursor}`, and it mirrors `app.bsky.feed.searchPosts`. `community.post.*` is single-post CRUD. The old `community.post.search` lexicon was deleted and unpublished in 2026 (see [LEXICON_PUBLISHING.md](LEXICON_PUBLISHING.md)). Results use the feed shape so clients reuse their feed parsers.

The index is `posts.search_vector`, a stored generated `tsvector` (title weight A, content weight B) with a partial GIN index, added in migration 044. A stored column was chosen over an expression index so the planner always uses the GIN index and ranking never re-tokenises bodies. Title and content are cut to 3,000 and 100,000 characters to stay under the 1 MiB `tsvector` limit, because federated records from the firehose never passed the local API's length caps. The text search config is `english` because posts store no `langs` column (only comments do), so per-language configs are not possible.

Queries go through `websearch_to_tsquery`, which never errors on user input and supports quoted phrases, `-negation` and `OR`. Relevance is `ts_rank_cd(..., 1)`, which divides by log length so long bodies do not dominate. A stopword-only query parses to an empty tsquery and a negation-only query (`-rust`, or `fox OR -red`) would match the whole corpus; SQL refuses both with `querytree(...) NOT IN ('', 'T')` and returns an empty feed.

Sorts are `relevance` (default), `new` and `top`; `hot` is rejected. `timeframe` defaults to all and applies only to `top`. `q` is trimmed and must be 1 to 500 bytes. A supplied `limit` that is non-numeric or below 1 is a 400, which is stricter than the feeds.

A search cursor is a signed `search::<scope hash>::<position>` envelope. The scope hash covers `q`, the resolved community DID, the sort, and the timeframe when the sort is `top`. Replaying a cursor with any of those changed returns `InvalidCursor`. A relevance position carries the `float4` rank, which round-trips exactly through text because lib/pq sets `extra_float_digits`, so the filter compares with `= $n::real`.

`social.coves.feed.searchComments` searches comments the same way and returns `{comments: [{comment, post}], cursor}`, each comment with its thread's root post. The index is `comments.search_vector` (`english`, content cut to 100,000 characters), migration 122, with a partial GIN index built concurrently in migration 123. `websearch_to_tsquery`, the `querytree` guard, `ts_rank_cd(..., 1)` and the `relevance`/`new`/`top` sorts match searchPosts; there is no `timeframe`. One query (`internal/db/postgres/comment_search_repo.go`) applies every rule before `LIMIT`, so hidden comments never shorten a page: the comment is not deleted, under no active removal and has no `hide_reason` (the commenter included), its commenter is not account-restricted for the viewer, it is served under its declared root, and its root post passes `visiblePostsJoin` for the viewer and is not deleted. The comment's community and the `community` filter are the root post's `community_did`. The cursor is signed and bound to `q`, the sort and the resolved community DID; it carries the full key tuple of the sort, and a relevance rank is compared as `::real`. A comment that becomes invisible between ranking and hydration is dropped from its page and the cursor still advances.

Search text is personal data, so the search endpoints are written to the access log by path alone, without their query string, and an unclassified search error is logged by its Go type, not its text.

## Rate limits

A global limiter allows 100 requests per minute per client IP on every route. Timeline, Discover and the community feed have no route limiter of their own. searchPosts adds a named `postSearch` limiter of 30 per minute per IP, registered in `internal/api/routes/communityFeed.go`. searchComments adds a named `commentSearch` limiter of 30 per minute per IP, registered in `internal/api/routes/comment_search.go`. sendInteractions adds a named `sendInteractions` limiter of 30 per minute per viewer DID, registered in `internal/api/routes/feed.go` after `RequireAuth`; the budget follows the DID across IPs. Discover Hot also has its own build budget, below.

## Discover Hot

Only the `discover-hot` built-in (getDiscover with sort `hot`, including the default sort) uses this ranking. Discover New and Top are the `new` and `top` built-ins at scope `all`. It exists because high-vote bridged communities took most of Discover: in a September 2026 sample two communities held 60% of the first 50 posts.

### Ranking

The ranking time `T` is captured with the snapshot. The baseline cohort is posts created in `[T - 14 days, T - 24 hours)` that are publicly visible and not deleted. Viewer blocks do not change it and zero-score posts count. Each post contributes `ln(1 + max(score, 0))`.

`G` is the median of per-community means over communities with at least five cohort posts. Each community counts once, so a prolific community cannot pull the reference toward itself. A community's smoothed baseline is `B_c = (sum_c + 20G) / (n_c + 20)`, and its adjustment is `clamp(sqrt(max(G, 1) / max(B_c, 1)), 0.5, 1)`. The adjustment applies only to positive scores: the numerator is `1 + adjustment * ln(1 + score)`. Zero gives 1 and a negative score gives `1 - ln(1 + |score|)`, as in the shared formula. No community gets a multiplier above 1. With no qualifying community, or for a community with no or all-zero history, the adjustment is 1.

The hosted bonus (algorithm version 2, approved 2026-09-18; version 3 changed the age-decay exponent to 0.8; version 4 added away credit and seen-post removal for signed-in viewers and the hosted floor, below; the current version is 5, which changed the age-decay exponent to 0.33) adds `3.0 * u` to the numerator of posts with score at least 0 in hosted communities. `u` is the first 8 bytes of `HMAC-SHA256(CURSOR_SECRET, "discover-hot-hosted-bonus\0" + URI)`, big-endian, shifted right 11 and divided by 2^53. Hosted posts sit at 0 or 1 votes while bridged posts import hundreds, so fresh hosted posts ranked below much older bridged ones. A flat boost was rejected because it would stack every fresh hosted post at the top. The bonus is keyed because authors choose their rkeys, and an unkeyed digest could be ground offline in about 1,000 tries for a near-maximum bonus. The label prefix separates it from cursor signatures, which use the same secret. It is deterministic, so snapshot rebuilds do not reshuffle the feed. "Hosted" means `pds_refresh_token_encrypted IS NOT NULL` (see [COMMUNITIES.md](COMMUNITIES.md)). The 3.0 maximum came from a production simulation where hosted posts reached about a fifth of the first 50 without lengthening the longest hosted run. That was measured under version 2 (exponent 1.5); a 2026-11-06 re-ranking of a production snapshot at 0.8 kept hosted posts at 7 to 8 of the first 50, about the same as at 1.5.

Away credit (version 4) applies only to signed-in viewers. At snapshot build, a post with score at least 0 has its age reduced by the part of its life `[created_at, T]` that overlaps the viewer's away window `[previous_session_end, session_start]` (see Viewer sessions), capped at 12 hours (`DiscoverHotAwayCreditCap`). The cap was 20 hours until 2026-11-30, when Bretton lowered it to 12 hours, before version 4 deployed, to make the change less drastic and tune from there. The effective age is `max(age - credit, 0)`, so the denominator is `(age_eff + 2)^0.33` and the rank stays finite. A first visit has a 12-hour away window ending now, so a post 5 hours old gets 5 hours of credit, not 12. Negative-score posts get no credit, so credit never pushes a downvoted post further down. Only the latest absence counts: a post missed in one absence and not reached in the next session decays normally from then on. The window is fixed for the whole session, so rebuilding a snapshot mid-session does not cancel a catch-up. With no credit (anonymous viewers, or a post outside the window) the rank is the uncredited Discover Hot rank, which still includes the community adjustment and hosted bonus.

Selection is sequential with a repetition penalty. The window is the last 20 emitted posts, not the HTTP page. A candidate's penalty is `1 + 0.5 * count` of its community in the window; a rank at or above 0 is divided by it and a negative rank multiplied, so repetition never helps a downvoted post. Ties break on `created_at DESC, uri DESC`. This is a soft penalty, not a quota, and a single community's supply still fills pages, apart from the hosted floor below.

A hosted floor (2026-11-30, `discoverHotHostedFloorInterval = 10`) guarantees at least one hosted post in every 10 emitted while some hosted community's stream head is eligible. When the previous 9 emitted posts hold no hosted post, the next pick is the eligible hosted stream head with the best penalized rank (same tie-break), even if non-hosted heads outrank it. Only stream heads are considered, so a downvoted hosted post at the head of its community's stream keeps the floor from that community until it is emitted; a score -1 post still has a positive rank and can sit ahead of older score 0 posts. Eligible means hosted with a score of at least 0, so a downvoted hosted post is never forced. Any hosted post emitted, forced or chosen naturally, resets the count, so two forced posts are never adjacent. The forced post enters the 20-post window like any other. The floor applies to anonymous and signed-in viewers alike, after seen removal and away credit. A second read-only export at 2026-11-30 22:57 UTC (223 hosted of 5,000 candidates, all aggregator posts) was re-ranked with this selector and a stand-in bonus key: at the then 20-hour cap it gave 5 hosted posts in the first 50 for a viewer away 20 hours (0 without the floor), for a zero-credit viewer who had already seen the top 300 of the same order (4 without it) and for the anonymous feed (2 without it), and 5 under each of 20 other keys. These differ from the 09:53 export below, where the seen viewer's seen set came from the version 3 order.

The rank is computed in Go (`internal/core/discover/hot_ranking.go`), stored as `double precision`, and reused verbatim on continuation. A nonfinite rank is an error. `discover_hot_rank_sql_equivalence_test.go` pins the Go rank to `hotRankSQL` within 1e-12 at neutral normalization with no bonus.

### Viewer sessions

`discover_hot_viewer_sessions` holds one row per signed-in viewer: `session_start`, `last_request_at` and `previous_session_end` (migration 102, `internal/db/postgres/discover_hot_session.go`). Every successful Discover Hot request from a signed-in viewer counts as activity: getFeed with `discover-hot`, getDiscover with sort `hot` or no sort, first pages and cursor pages alike. The row is written in the page transaction, so a request that fails (400 `InvalidCursor`, 503 `DiscoverUnavailable` or any other error) does not touch it. At request time `now`:

| State | Change |
| --- | --- |
| No row (a first visit, and every viewer when version 4 deployed) | `session_start = now`, `last_request_at = now`, `previous_session_end = now - 12 hours` (`DiscoverHotAwayCreditCap`) |
| `now - last_request_at` at most 30 minutes | `last_request_at = now`, at most once a minute |
| `now - last_request_at` over 30 minutes | `previous_session_end = last_request_at`, `session_start = now`, `last_request_at = now` |

A snapshot build reads the transition the request will make without writing it, ranks with that window, and the page transaction then commits that window. When an overlapping request by the same viewer has already committed a newer session, the stored row keeps the newer one. The writer takes the shared erasure lock and writes nothing for an erased account. Session rows do not expire.

### Snapshots and checkpoints

A keyset cursor would filter on the last post's rank, but diversity selection defers higher-ranked posts, and advancing that boundary would lose them. Discover Hot instead freezes candidate metadata and ranks in a Postgres snapshot (migration 048). Each page stores an immutable checkpoint of stream positions, the emitted-community window and the count of posts since the last hosted post (migration 103). Each snapshot candidate stores whether it is hosted and floor-eligible, frozen at build (migration 103). The cursor (`discover-hot-v1`, signed, at most 500 characters, bound to the viewer) names a snapshot and checkpoint. Snapshots and continuations are keyed by `discoverHotAlgorithmVersion`; bump it for any change to base-rank inputs or checkpoint semantics. The hosted floor (migration 103) changed checkpoint and candidate state without a bump because version 4 had not deployed; a version 4 snapshot written before migration 103 reads every candidate as not hosted, so the floor stays off for it until it expires.

Checkpoints were chosen over a precomputed diversified order because a post hidden before delivery must not influence the diversity of what follows. Every page re-checks current visibility, blocks and deletions, skips excluded candidates and refills. If a selected post fails hydration because it became ineligible, it is marked excluded and selection reruns from the input checkpoint. Identical checkpoints are deduplicated. A GET never advances shared state except the signed-in viewer's session row, and that row feeds only snapshot builds, never a page served from an existing checkpoint. Seen exclusion on a cursor page is bounded by the input checkpoint (below), so replaying a cursor returns the same page. A first page excludes every seen row, so a first-page retry can drop posts the viewer reported seen in between.

A request with no cursor reuses its scope's snapshot when it is under 30 seconds old. The scope is the anonymous public (shared) or one viewer DID, so author-only candidates never cross viewers. Reuse does not extend the snapshot's one-hour absolute lifetime.

### Seen posts

`feed_seen_posts` holds `(viewer_did, post_uri, first_seen_at)` for posts a signed-in viewer reported through sendInteractions (above). Rows expire 7 days after `first_seen_at`; an hourly job (`cmd/server/seen_posts_retention_job.go`) deletes them in batches of 10,000 until a batch comes back short. Account erasure (`postgresUserRepo.Delete`) deletes the viewer's seen rows and session row. When a post or its author is deleted, other viewers' seen rows for it stay until they expire; they hold no content. Seen data stays in the AppView: it is never written to a repo, never federated, and never returned by any API.

At snapshot build, the candidate query still takes the newest 5,000 visible posts, so seen posts count toward the 5,000. The posts the viewer had seen at build time are then dropped before the candidates are stored, so they take no stored-candidate capacity and never enter checkpoint state. When the unseen candidates run out, the feed ends normally. Every page also excludes seen posts in its exclusion pass. A first page excludes every seen row, including posts seen after a reused snapshot was built. A cursor page excludes only posts first seen before its input checkpoint was created (`first_seen_at < created_at`); posts seen after that do not change the page, so a retry returns the same posts even if the client reported some of them in between. Anonymous viewers have no seen rows.

### Version 4 simulation (2026-11-30)

These figures were measured at the original 20-hour cap and predate the hosted floor. See Ranking above for the floor's counts and [12-hour cap simulation](#12-hour-cap-simulation-2026-12-01) below for the current cap.

Method: one read-only production export at 2026-11-30 09:53 UTC, run inside `BEGIN TRANSACTION READ ONLY` with a 10-second statement timeout and rolled back. The export took the newest 5,000 visible candidates (anonymous viewer, so no blocks) and the baseline history. The rows were ranked locally with the branch's own `internal/core/discover` package (rank, community adjustment and diversity selection). The hosted bonus used a stand-in key, not `CURSOR_SECRET`, so which hosted post gets which bonus differs from production; the hosted counts were repeated under 20 other keys and with every hosted post at the 3.0 maximum. A seen viewer was simulated as having seen the top N of the version 3 order, with no away credit. The returning viewer was away 20 hours (`previous_session_end = T - 20 h`, `session_start = T`), the same window as a first visit had at the 20-hour cap. The live anonymous first page at the same time shared 48 of its 50 posts with the simulated version 3 first 50.

Candidates: the 5,000 cover 112.4 hours (4.7 days), so the bound is well above the 20-hour credit cap. 196 are hosted (median age 54 hours, median score 0) and 285 have a score below 0.

Hosted posts in the first 50:

| Order | Stand-in key | 20 other keys | Every bonus at 3.0 |
| --- | --- | --- | --- |
| Version 3 (anonymous) | 2 | 0 to 2 | 3 |
| Away 20 hours | 0 | 0 under every key | 0 |

The 7 to 8 hosted posts measured on 2026-11-06 (Ranking, above) no longer hold: the lemmy.world bridge shortened the candidate window from about 34 days to 4.7.

First 50 for each viewer (stand-in key):

| Viewer | Score min / median / max | Age hours min / median / max | Older than 20 hours | Hosted |
| --- | --- | --- | --- | --- |
| Version 3 (anonymous) | 0 / 24 / 186 | 1.6 / 4.2 / 9.1 | 0 | 2 |
| Away 20 hours | 62 / 163.5 / 876 | 4.8 / 17.1 / 20.0 | 1 | 0 |
| Seen top 100 | 0 / 46 / 562 | 2.1 / 11.0 / 19.0 | 0 | 1 |
| Seen top 300 | 0 / 52 / 772 | 4.3 / 17.8 / 34.7 | 13 | 1 |
| Seen top 1,000 | 0 / 35.5 / 1,104 | 4.7 / 41.4 / 70.4 | 40 | 2 |

The away-20-hours first 50 shares 4 posts with the version 3 first 50. Its median applied credit is 17.1 hours.

Tail: the last 50 unseen posts are the same for N = 100, 300 and 1,000. They come from the 285 posts with score below 0, which get no credit: scores -57 to -3 (median -9.5), ages 2.7 to 107.1 hours, 36 older than 20 hours. The last 50 unseen with score at least 0 are all score 0, aged 97 to 112 hours. No stale high-score post sits in the tail.

Credit applied for the away-20-hours viewer (all 5,000 candidates, median 20 hours):

| Credit | Candidates |
| --- | --- |
| 0 (score below 0) | 285 |
| 1 to 2 hours | 28 |
| 2 to 5 hours | 94 |
| 5 to 10 hours | 159 |
| 10 to 15 hours | 199 |
| 15 to 20 hours | 297 |
| 20 hours (cap) | 3,938 |

The full post lists and the export scripts are kept outside the repo, with the PRD loop's state, not here.

### 12-hour cap simulation (2026-12-01)

Bretton lowered the away-credit cap from 20 to 12 hours on 2026-11-30 to make the change less drastic. Method: a third read-only production export at 2026-12-01 04:55 UTC (same `BEGIN TRANSACTION READ ONLY`, 10-second statement timeout, rolled back; 5,000 candidates, 185 hosted), ranked locally with the branch's `internal/core/discover` package at the 12-hour cap, including the hosted floor, with a stand-in bonus key. The 20-hour row ranks the same export with the credit capped at 20 hours instead. Version 3 is today's production order: no credit, no floor. A viewer away 72 hours gets the same first 50 as one away exactly 12 (or 20) hours, because the cap binds.

| First 50 | Score min / median / max | Age hours min / median / max | Older than 12 hours | Older than 20 hours | Hosted | Shared with version 3 |
| --- | --- | --- | --- | --- | --- | --- |
| Version 3 (anonymous, today) | 0 / 19.5 / 399 | 0.3 / 1.8 / 6.0 | 0 | 0 | 1 | 50 |
| Version 4 anonymous (floor, no credit) | 0 / 16 / 399 | 0.3 / 1.7 / 14.9 | 1 | 0 | 5 | 46 |
| Away 12 hours or more, 12-hour cap | 0 / 109.5 / 421 | 1.7 / 9.3 / 14.9 | 5 | 0 | 5 | 11 |
| Away 20 hours or more, 20-hour cap | 0 / 190 / 887 | 3.8 / 14.0 / 20.3 | 38 | 1 | 5 | 6 |

Hosted posts in the first 50 were 5 under each of 20 other keys for both caps. The score minimum of 0 in the away rows is a hosted post placed by the floor. A viewer with seen posts but no away credit is not affected by the cap.

### Budgets

| Budget | Limit |
| --- | --- |
| Snapshot reuse per scope | 30 seconds |
| Snapshot lifetime | 1 hour, absolute |
| Candidates per snapshot | Newest 5,000 visible posts; beyond that, the feed ends normally |
| Stored candidates, all snapshots | 10,000,000 |
| Stored checkpoints | 20,000, each at most 64 KiB (database constraint) |
| Snapshot builds | 20 per minute globally, failed and cancelled builds included; one at a time under an advisory lock |
| Work deadline | 5 seconds, or the caller's earlier deadline |
| Cleanup | Every minute, 10,000 rows per batch |

The caps are enforced atomically in the database so several AppView processes share them.

### Errors

An expired, missing, malformed, tampered, wrong-viewer, wrong-sort or old-version cursor returns 400 `InvalidCursor`, and clients restart from page one. Bumping `discoverHotAlgorithmVersion` invalidates every outstanding cursor, and the old version's candidate rows keep counting against the stored-candidate cap for up to an hour.

A full stored-candidate or stored-checkpoint cap, a checkpoint over 64 KiB, an exhausted build budget or a missed deadline returns 503 `DiscoverUnavailable` with `Retry-After: 30`. The candidate bound is not a capacity refusal: posts past it are left out and the feed ends normally. A 503 never comes with a partial or empty page and never falls back to the legacy ranking. A continuation that fails this way does not advance its checkpoint. When the caller's own deadline expires, the error matches both `context.DeadlineExceeded` and `ErrDiscoverUnavailable`; a plain cancellation stays a cancellation. A pooled connection that held an advisory lock is discarded after an acquisition error, a cancellation or a failed unlock, so a lock can never leak back into the pool.

The frontend and mobile 1.4.0+11 restart from page one on `InvalidCursor` and honour `Retry-After`. Older mobile installs need a pull-to-refresh after a cursor expires.

### Known limitations

- A community with no mature baseline keeps its full raw engagement during its first day. Immature posts are deliberately not used as a provisional baseline.
- The baseline uses the current scores of mature posts, not their scores at 24 hours, because historical aggregate votes are not stored.
- Every post in a hosted community gets the bonus, aggregator posts included. Revisit this as native posting grows.
- The hosted floor counts aggregator posts as hosted. On 2026-11-30 every hosted candidate was an aggregator post (Kagi News RSS, Bluesky Topics, Reddit Highlights) with score 0, because no person posts in hosted communities, so the floor gives about one Discover slot in ten to score-0 aggregator posts. This was chosen deliberately (Bretton, 2026-11-30).
- On the day version 4 deployed every signed-in viewer had no session row, so each got a first-visit 12-hour catch-up. The version bump also invalidated every outstanding Discover Hot cursor once.
- Two overlapping requests by one viewer that straddle the 30-minute session gap can leave one snapshot ranked with the older away window until its next rebuild. The stored row always holds the newest transition.
- A deduplicated checkpoint keeps its original `created_at`. A page from a cursor that names it can serve a post the viewer first saw between that checkpoint's creation and the later identical page.
- A fast fling past a post can report it as seen and remove it although the viewer did not read it. Clients are to report a post only after half of its card has been on screen for one second, which limits this.
- sendInteractions calls share the global 100 per minute per IP budget with feed reads. A client sending one batch every 15 seconds makes 4 calls a minute.
- The first downvote on a zero-score hosted post removes the whole bonus, dropping the numerator from up to 4.0 to `1 - ln 2` (about 13x), against about 3.3x for a non-hosted post. One account can do this. A taper over the first few negative scores is the fallback if it is abused.

## Comments

`social.coves.community.comment.getComments` takes an optional `feed`, the at-uri of a comment generator. The built-ins are `comments-hot`, `comments-top` and `comments-new` (kind `comments`, scope `thread`). `sort` (`hot`, `top`, `new`) is a deprecated alias that maps to the matching built-in; `feed` wins when both are sent, and with neither the order is `comments-hot`. A `feed` that is not an at-uri is 400 `InvalidRequest`, an unregistered one 400 `UnknownFeed`, and a posts generator 400 `UnsupportedFeedScope`. `timeframe` is accepted only by `comments-top`; with any other feed it is 400 `InvalidRequest`. getFeed rejects the comment built-ins with `UnsupportedFeedScope`.

A comment generator orders the direct replies of one or more parents and returns URIs only; the AppView then reads those comments by URI and keeps the generator's order. The top level and a `parentRkey` subtree are one parent with a cursor and the request's limit and timeframe. Each nested level is one call with every parent at that depth, 5 replies per parent and no timeframe. The orders, filters and cursors are the ones the previous single queries used: hot ranked with the cursor's pinned `rankedAt` and live scores, author blocks applied when a viewer is signed in, deleted and removed comments kept as placeholders. The previous queries live on as test oracles in `internal/db/postgres/comment_oracle_test.go`, and the equivalence tests compare whole getComments trees and hot cursor drift against them.

### Cost

Measured 2026-11-19 by `TestCommentQueryCost_OldVersusRankAndHydrate` (`EXPLAIN (ANALYZE, BUFFERS)`) on the PostgreSQL test database after `ANALYZE`: 21,100 comments, a busy thread with 600 top-level comments and 500 replies plus 200 other threads, 401 users. "Old" is the previous single query (now the oracle); "rank" and "hydrate" are the generator query and the read by URI.

| Query | Execution | Planning | Shared hit | Shared read | Rows |
| --- | --- | --- | --- | --- | --- |
| Old, top-level hot page (limit 50) | 0.742 ms | 0.554 ms | 57 | 0 | 51 |
| Rank, top-level hot page | 0.369 ms | 0.077 ms | 46 | 0 | 51 |
| Hydrate, top-level hot page | 0.383 ms | 0.256 ms | 163 | 0 | 50 |
| Old, nested batch level (25 parents x 5) | 1.661 ms | 0.293 ms | 453 | 0 | 125 |
| Rank, nested batch level | 0.553 ms | 0.097 ms | 277 | 0 | 125 |
| Hydrate, nested batch level | 0.835 ms | 0.263 ms | 411 | 0 | 125 |

Rank plus hydrate costs about the same as the old query at the top level (0.75 ms against 0.74 ms execution, more buffer hits from the second read) and less at a nested level (1.39 ms against 1.66 ms). The hydrate plan reads comments by primary key or the unique `uri` index, at most one row per page entry; the test fails otherwise.

#### Production (2026-11-19)

Measured on production the same way as the posts (read-only transaction, warm cache, shared reads 0): the thread with the most comments (676 comments, 70 top-level), the viewer with the most subscriptions, hot. The nested batch is that thread's 25 top-level comments with the most replies, 5 per parent; they had 79 replies between them, so the level returned 79 rows rather than 125. Production then held 108,693 comments.

| Query | Old execution | Rank + hydrate execution | Old planning | Rank + hydrate planning | Old shared hit | Rank + hydrate shared hit | Rows |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Top-level hot page (limit 50) | 1.610 ms | 2.967 ms (0.256 + 2.711) | 1.746 ms | 1.821 ms | 528 | 647 | 50 |
| Nested batch level (25 parents x 5) | 2.330 ms | 4.519 ms (0.835 + 3.684) | 0.857 ms | 1.015 ms | 611 | 1,048 | 79 |

On production rank plus hydrate costs 1.4 ms more at the top level and 2.2 ms more at a nested level, the hydrate read by `comments_uri_key` being most of it.
