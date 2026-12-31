# Publishing the social.coves.* Lexicons

The lexicons under `internal/atproto/lexicon/social/coves/` are published to the
AT Protocol network as `com.atproto.lexicon.schema` records, resolvable through
`_lexicon` DNS TXT records on `coves.social`. Once a schema is published, the
atproto evolution rules apply: additive changes only (new optional fields, new
`knownValues`). Anything breaking needs a new NSID.

The `com.atproto.*` files under `internal/atproto/lexicon/com/atproto/` let the
catalog resolve the upstream types Coves serves or references
(`com.atproto.moderation.createReport` for appeals, labels, strongRefs). They
are never published from here.

- `admin/defs.json`, `moderation/createReport.json`, `moderation/defs.json`,
  `repo/strongRef.json` and `server/defs.json` are byte-for-byte copies of the
  same paths under `lexicons/` in the indigo module pinned in `go.mod`. Update
  them only by copying the upstream files again.
- `label/defs.json` is a deliberate divergence: its `labelValue` `knownValues`
  are Coves' label vocabulary, not upstream's. It adds `!no-promote`,
  `dmca-violation`, `doxxing`, `nsfl` and `gore`, and drops upstream's
  `graphic-media` and `bot`. Never overwrite it with the upstream file; edit it
  by hand.

`tests/lexicon_publishing_runbook_test.go` pins the executable parts of this
file: the held-back list, that every `goat lex publish` operand is an explicit
`.json` file (never a directory, never a held-back file), that every
publishable schema appears in a publish command, and the moderation release
order (`moderation/defs.json`, then the comment and post `defs.json`, then the
moderation endpoints). It checks no other ordering.
Edit the commands with that test in mind.

## Design decisions

- Nested NSIDs are deliberate for the published content APIs. Operations live
  under their record noun (`community.post.create` under the `community.post`
  record) rather than Bluesky-style flat verbs (`createPost`). This is a legacy
  convention of the published APIs, not a reason to rename them. The extra DNS
  delegations it needs are handled by `scripts/publish-lexicon-dns.sh`.
- `moderation.*` uses verb-noun endpoint names (`removeContent`,
  `restoreContent`, `labelContent`, `retractContentLabel`, `listActions`,
  `listAdminActions`, `getSubjectState`) with shared types in
  `moderation.defs`, following the published Lexicon style guide. The
  verb-noun rule covers new moderation names only. Existing groups keep their
  nested convention.
- `moderation.defs#banView` is published as it stands. It is a generic
  `uri`/`cid`/`record`/`indexedAt` record view that nothing references since
  the unrouted `banUser`, `listBans` and `getBanStatus` were deleted
  (2026-11-16, replaced by `community.banAccount`, `unbanAccount` and
  `listBans`). Publishing `moderation.defs` publishes it unchanged, and it
  cannot be removed afterwards.
- Post search is `feed.searchPosts`, not `community.post.search` or
  `community.searchPosts`. `feed.*` is the read-many namespace (output
  `{feed, cursor}`, mirrors `app.bsky.feed.searchPosts`); `community.post.*`
  is single-post CRUD, and `community.search` returns communities.
  Comment search is `feed.searchComments` beside it; its output is
  `{comments, cursor}`, each `#commentResult` pairing the comment with its
  thread's root post, the shape `actor.getLikes#likedComment` uses.
- Embed `alt` text is optional, permanently. It matches live bridge content
  and clients.
- The bio is `description` everywhere: the profile record,
  `profileViewDetailed` and the `updateProfile` input (renamed from `bio` on 2026-10-17), matching
  `app.bsky.actor.profile`.
- The post body cap is 50,000 graphemes / 500,000 bytes, set on `postv2`
  before its first publish and raised on `post.create` / `post.update`
  (2026-09-07). It matches Lemmy's 50k post-body limit, the platform we bridge
  from. The old 10k cap was the comment tier and rejected live kagi-news
  digests. `MaxContentLength` in `internal/core/posts/service.go` and
  `MaxPostContentBytes` in `internal/atproto/jetstream/authorpost.go` mirror
  the byte cap.

New moderation-style schemas follow the same rules: `knownValues` rather than
closed enums, open unions, no property named `$type`, and no ref changed into a
union or required field made optional in place. Use a new endpoint or type for
those.

## Accepted evolution-rule exceptions

`goat lex breaking` flags these on every run. Each was accepted for one of
three reasons:

- The published schema described something the AppView never served or had
  already stopped accepting, so the local schema is the wire truth.
- The change loosens an application-identifier input: the new schema accepts a
  strict superset of what the previous `format` accepted, and a `maxLength`
  bound replaces the length limit the dropped `format` implied. The 2026-09-07
  `community` parameter entry and the 2026-10-13 `actor` parameter entry are
  this kind.

- The owner approved a hard switch of an input property, and every client
  that sends that input is Coves-controlled and switched in the same change.
  The 2026-10-17 `updateProfile` entry is this kind.

Do not add to this list without one of these justifications.

Accepted 2026-09-07:

- The `community` parameter on `community.get`, `getMembers`,
  `getSubscribers`, `subscribe`, `unsubscribe`, `post.create`,
  `feed.getCommunity` and `aggregator.listForCommunity` dropped
  `format: at-identifier` for a plain string so `name@origin` and bare names
  resolve. This loosens input only; old inputs stay valid. The same
  application-identifier exception applies to the `community` filter on
  `moderation.listActions` and `listAdminActions`.
- `embed.external#viewExternal.images[]` moved its ref from `images#image`
  (blob) to `images#viewImage` (URLs), which is what `projectExternal` serves.
  The published schema described a blob the AppView never served.
- The `content` cap on `post.create` / `post.update` rose from 10k to 50k
  graphemes (input loosening, see above).

Accepted 2026-09-21, output-loosening:

- `community.comment.defs#commentView.record` is no longer `required` and is
  declared `nullable`. The exception covers both changes. The published schema
  required a verbatim record, but the AppView has served author-deleted
  comments as a content-free placeholder with `record: null` since soft
  deletion shipped, and moderator removal reuses that placeholder. No reader
  that works today breaks, because the wire shape is unchanged. With the
  2026-11-15 `notificationView.rootPost` entry, these are the only exceptions
  that relax a required output field. No other nullability change and no
  ref-to-union change is authorized.

Accepted 2026-10-13, input-loosening:

- The `actor` parameter on `actor.getProfile`, `actor.getPosts` and
  `actor.getComments` dropped `format: at-identifier` for a plain string so a
  bridged user's `name@host` or `@name@host` address resolves alongside a
  handle or DID. This is the same application-identifier exception as the
  2026-09-07 `community` parameter entry: it loosens input only, so every
  input that validated before still validates. The parameter is bounded at
  `maxLength: 2048`, the longest DID `at-identifier` allowed and the limit
  `getPosts` and `getComments` already enforce in code.

Accepted 2026-10-17, owner-approved hard switch:

- The `updateProfile` input property `bio` was renamed to `description`, the
  name the profile record and `profileViewDetailed` already use. This is a
  real input break under the owner-approved hard-switch justification: the
  only clients of this input are the Coves web and mobile apps, and both
  switched in the same change. A request still sending `bio` is accepted and
  the field is ignored.

Accepted 2026-11-15, output-loosening (owner-approved):

- `notification.defs#notificationView` dropped `rootPost` from `required` so
  the `communityInvitation` reason, which has no post, can be served. `goat
  lex breaking` flags it as `[object-required]`. Every pre-existing reason
  still serves `rootPost`, and the web client skips rows with an unknown
  reason. Step 4b runs with `--update` for `notification/defs.json`.

## Published and held back

Published: `richtext.*`, `embed.*`, `actor.*` except
`actor/getViewerAuthority.json` (and `actor/getLikes.json`,
`actor/searchActors.json` and `actor/searchActorsTypeahead.json`, pending their
first publish), `actor/checkHandleAvailability.json`,
`actor/requestEmailVerification.json`, `actor/confirmEmailVerification.json`, `actor/getFirstSignIn.json`,
`actor/dismissFirstSignIn.json` and `actor/getSaved.json`, `feed.*` except the
four private saves files below, `aggregator.*`, and
`community.*` (including `post.*` and `comment.*`) except the held-back files
and the pending saves viewer fields below, and `notification/defs.json` with its five endpoint files (notifications
release, 2026-11-05). Once the moderation release runs, also the reviewed moderation package:
`moderation/defs.json` and the eleven endpoint files
`moderation/removeContent.json`, `moderation/restoreContent.json`,
`moderation/labelContent.json`, `moderation/retractContentLabel.json`,
`moderation/banAccount.json`, `moderation/unbanAccount.json`,
`moderation/removeCommunity.json`, `moderation/restoreCommunity.json`,
`moderation/listActions.json`, `moderation/listAdminActions.json`,
`moderation/getSubjectState.json`, plus `actor/getViewerAuthority.json`, which
tells clients whether the viewer is an instance admin and ships with them, and
the community ban record `moderation/ban.json`, which Coves moderators (through
`community.banAccount`) and Tidepool write to a community's repo and the
AppView indexes;
once the media release below runs, `media/uploadImage.json`; and, once the
community roster release below runs, the role record
`community/moderator.json`, `community/getModerators.json`,
`community/getActorRoles.json`, `moderation/getCommunityState.json` and the
two roster procedures `community/resignModerator.json` and
`community/removeModerator.json`, with the invitation schemas
`community/inviteModerator.json`, `community/offerOwnership.json`,
`community/acceptInvitation.json`, `community/declineInvitation.json`,
`community/listInvitations.json` and `community/listViewerInvitations.json`,
the post procedures `community/removePost.json` and
`community/restorePost.json`, and the comment procedures
`community/removeComment.json` and `community/restoreComment.json`, and the
ban procedures and query `community/banAccount.json`,
`community/unbanAccount.json` and `community/listBans.json`.

New query, published 2026-12-07 through step 2:
`community/getCreationAllowance.json`, which tells the signed-in viewer whether
they may create a community, and under the per-account limit how many creates
they have left in the rolling 7-day window and when the next one frees up.

Additive change, published 2026-12-06: `notification/defs.json` gained the
`communityReport` value in `#reason` `knownValues` and the optional
`notificationView.reportCount` (integer, minimum 1), the count of open reports
and undecided community appeals in the queue of the community a
`communityReport` names. It also gained the `contentLabeled`
and `appealResolved` values in `#reason` `knownValues` and the optional
`notificationView.appealOutcome` (string, `knownValues` `granted` and
`denied`), the outcome an `appealResolved` reports. All are additive, so step
4b's `--update` republish of `notification/defs.json` carries them. That
republish ran on 2026-12-06, together with the moderation notification reasons
and fields (`communityBanned`, `communityUnbanned`, `contentRemoved`,
`contentRestored`, `banReason`, `banExpiresAt`) and the updated
`community/removal.json` reason description.

Additive change, not yet published: `community/defs.json` gained the
`bridgedStats` object def and the optional `bridgedStats` property on
`communityView` and `communityViewDetailed`, the counts a community's home
instance reports through its trusted bridge's
`social.coves.community.bridgedStats` record. The change is pending, so
`community/defs.json` is left out of step 2's `--update` command and only
step 7 publishes it, once its publish is decided. Until then no other
`community/defs.json` change can be published. Step 2, including the
`community/search.json` republish below, runs without it.

Not yet published, pending operator review ([SAVES_COMPATIBILITY.md](SAVES_COMPATIBILITY.md)):
the five private saves files `feed/saves.json`, `feed/bookmark.json`,
`feed/bookmark/create.json`, `feed/bookmark/delete.json` and
`actor/getSaved.json`, and the additive viewer fields they bring:
`saveVersion` on `community/post/defs.json` `#viewerState`, and `saved` and
`saveVersion` on `community/comment/defs.json` `#commentViewerState`. Both
viewer fields reference `feed.bookmark#saveVersion`, so neither defs file may
be republished before step 8b. Only step 8 publishes any of them.

Additive change, not yet published: `community/search.json` gained the
optional `sort` parameter (`relevance`, the default, or `popular`). It needs
republishing.

Additive change, published: `community/removal.json`,
`moderation/ban.json` and `community/moderator.json` gained the optional
`moderator` (string, `format: did`), the account that made the decision.
Removal and ban records written through the community moderation procedures
carry it; instance-authority and automatic removal and ban writes leave it out.
Role records carry it on creation, invitation accepts, both records of an
ownership transfer and owner back-fill. `community/removal.json` was republished with
it on 2026-12-04. `moderation/ban.json` and `community/moderator.json` were
first published with it on 2026-12-06, in the moderation release (step 3) and
the community roster release (step 6), both of which have now run.

Held back, because the governance and tribunal design has not landed. Paths
are relative to `internal/atproto/lexicon/social/coves/`, and the test fails if
a publish command names any of them:

- `moderation/ruleProposal.json`
- `moderation/tribunalVote.json`
- `moderation/vote.json`
- `community/rules.json`

Also held back: the content classifier review, operations and metrics
endpoints, which only this instance's admins call
(`docs/PRD_CONTENT_CLASSIFICATION.md` R5, R6):

- `moderation/listClassificationResults.json`
- `moderation/recordClassificationVerdict.json`
- `moderation/getClassificationPrecision.json`
- `moderation/enqueueClassification.json`
- `moderation/getCommunityClassificationSummary.json`
- `moderation/getClassificationMetrics.json`

Also held back permanently, under the same test: `actor/checkHandleAvailability.json`, the
sign-up form's internal handle check between the AppView and a first-party
Coves client, which is never published.

Also held back, under the same test, until the sign-up release decides whether
to publish them: `actor/requestEmailVerification.json` and
`actor/confirmEmailVerification.json`, which send and check the Coves email
verification code of a signed-in account hosted on this instance's PDS.

Also held back, under the same test, until the sign-up release decides whether
to publish them: `actor/getFirstSignIn.json` and `actor/dismissFirstSignIn.json`,
which read and record the signed-in account's first-sign-in flow state.

Also held back: the nsfw label appeal queue endpoints, which only this
instance's admins call:

- `moderation/listAppeals.json`
- `moderation/denyAppeal.json`

Also held back, under the same test, until both clients ship community content
marks (`docs/PRD_COMMUNITY_MODERATOR_NSFW.md` § 7):

- `community/contentLabel.json`
- `community/labelContent.json`
- `community/retractContentLabel.json`
- `community/appealContentLabel.json`
- `community/denyAppeal.json`

Change held with them: `community/listReports.json` gained the optional
`entryType` (`knownValues` `report` and `appeal`) and `appeal`
(`#appealView`: `appealId`, `appellant`, optional `reason`, `createdAt`) on
`#reportQueueEntry`, and `reportCount`'s minimum fell from 1 to 0, so an
appeal entry validates. A client validating against the old minimum rejects
an appeal entry, so neither step 6's first publish of `listReports.json` nor
an `--update` of it runs before both clients ship community appeals.

Also held back, under the same test, until its publish is decided: the
community hosting record `community/hosting.json`, which the server writes into
its own repo, one per hosted community, keyed by the community DID
(`docs/PRD_COMMUNITY_HOSTING_RECORD.md`).

Also held back, under the same test, until its publish is decided: the
community bridged stats record `community/bridgedStats.json`, which a bridge writes into a
bridged community's repo, key `self` (Tidepool's `docs/PRD_COMMUNITY_STATS.md`,
not yet committed in Tidepool).

Hold back the instance admin schemas `moderation/previewServerBan.json`,
`moderation/banServer.json`, `moderation/unbanServer.json` and
`moderation/listServerBans.json` pending a separate publication decision.
The accompanying changes to `moderation/defs.json` and
`moderation/listAdminActions.json` also await an explicit update decision.

`goat lex publish` sweeps every schema in a directory operand, so the commands
below name files, never the `actor`, `moderation` or `community` directory.
`community/rules.json` shares the
published `community` authority, so only the explicit file list keeps it off
the network.

## Publishing identity and DNS delegation

The publisher is `did:web:coves.social` (handle `coves.social`) on
`https://pds.coves.me`. This is the server's own account: `SERVER_DID` and
`SERVER_HANDLE` in `.env.prod.example`. The schema records live in its
repo.

DNS delegation is one TXT record per unique NSID authority, each with content
`did=did:web:coves.social`:

| Record name | Status |
|---|---|
| `_lexicon.actor.coves.social` | live |
| `_lexicon.aggregator.coves.social` | live |
| `_lexicon.community.coves.social` | live |
| `_lexicon.comment.community.coves.social` | live |
| `_lexicon.post.community.coves.social` | live |
| `_lexicon.embed.coves.social` | live |
| `_lexicon.feed.coves.social` | live |
| `_lexicon.vote.feed.coves.social` | live |
| `_lexicon.richtext.coves.social` | live |
| `_lexicon.moderation.coves.social` | live (created 2026-12-06) |
| `_lexicon.notification.coves.social` | live (created 2026-11-05) |
| `_lexicon.media.coves.social` | created in the media release, step 5a |
| `_lexicon.bookmark.feed.coves.social` | not created; saves release, step 8a |

`scripts/publish-lexicon-dns.sh` creates or updates them through the
Cloudflare API and is idempotent. It needs `CF_API_TOKEN` (Zone:DNS:Edit on
`coves.social`) and `LEXICON_DID`, read from the environment or from the
gitignored `scripts/.env.lexicon`. Never put the token in the script.
`--include-moderation` adds `_lexicon.moderation`, and `--include-notification`
adds `_lexicon.notification`. `--include-media` adds `_lexicon.media`, and
`--include-bookmark` adds `_lexicon.bookmark.feed` for the two
`social.coves.feed.bookmark.*` procedures. `feed.saves`, `feed.bookmark` and
`actor.getSaved` use the live `feed` and `actor` authorities.

## Publish and update workflow

Step 0 runs on every publish. Steps 1 and 2 republish the live namespaces.
Step 3 is the moderation release, step 4 the notifications release, step 5 the media release and
step 6 the community roster release, each run once in the order given. Step 7 is the pending
`community/defs.json` update, run once after its publish is decided. Step 8 is the private
saves release, run once only after the operator review below. Step 9 verifies. Every
operand is an explicit file.

```sh
export LEXICONS_DIR=internal/atproto/lexicon   # goat defaults to ./lexicons/

# 0. Gates. All must pass; review the lint/breaking/diff output by hand.
go run ./cmd/validate-lexicon                              # schemas + fixtures (also runs at T0)
go run ./cmd/validate-live -pds https://pds.coves.me       # live-record compatibility: no live record invalidated
#    For saves use a Space-aware goat (tested: v0.2.11). It accepts a
#    non-main Space, so check all seven step 8 files independently too.
go version -m "$(command -v goat)"
#    Before step 8, validate the saves contract with
#    @atproto/lex-document 0.2.3 installed in a scratch directory $LEXDOC
#    (npm install --ignore-scripts @atproto/lex-document@0.2.3). Each file
#    must print ok; any other output blocks publication.
LEXDOC="$LEXDOC" node --input-type=module -e '
  import fs from "node:fs"
  const {lexiconDocumentSchema} = await import(process.env.LEXDOC + "/node_modules/@atproto/lex-document/dist/index.js")
  for (const name of process.argv.slice(1)) {
    const path = `internal/atproto/lexicon/social/coves/${name}.json`
    lexiconDocumentSchema.parse(JSON.parse(fs.readFileSync(path, "utf8")))
    console.log("ok", path)
  }' feed/saves feed/bookmark feed/bookmark/create feed/bookmark/delete \
     actor/getSaved community/post/defs community/comment/defs
goat lex lint internal/atproto/lexicon/social/coves        # style (large-string warnings are intentional)
goat lex breaking internal/atproto/lexicon/social/coves    # evolution rules vs published state; only the accepted exceptions may appear
goat lex diff internal/atproto/lexicon/social/coves        # read every changed schema before --update

# 1. Log in as the publishing account (goat caches the session).
goat account login -u coves.social -p '<password>' --pds-host https://pds.coves.me

# 2. Already-published namespaces. `goat lex publish`:
#    - refuses NSIDs whose _lexicon DNS does not point at the logged-in account
#      (never pass --skip-dns-check)
#    - skips schemas identical to what is live; --update is required to
#      overwrite changed ones
#    actor/defs.json, community/comment/defs.json and community/post/defs.json
#    are not here: they reference moderation.defs (actor.defs#accountBanNotice
#    uses moderation.defs#reasonType) and move to step 3d. community/post/get.json
#    is deferred to step 3d too: its output union references post.defs#moderatedPost.
#    community/defs.json is not here while its bridgedStats change is pending;
#    step 7 publishes it.
goat lex publish --update \
  internal/atproto/lexicon/social/coves/richtext/facet.json \
  internal/atproto/lexicon/social/coves/embed/external.json \
  internal/atproto/lexicon/social/coves/embed/images.json \
  internal/atproto/lexicon/social/coves/embed/post.json \
  internal/atproto/lexicon/social/coves/embed/imagesWithAttachment.json \
  internal/atproto/lexicon/social/coves/embed/video.json \
  internal/atproto/lexicon/social/coves/actor/block.json \
  internal/atproto/lexicon/social/coves/actor/dismissBlueskyProfileImport.json \
  internal/atproto/lexicon/social/coves/actor/getBlueskyProfileImport.json \
  internal/atproto/lexicon/social/coves/actor/getComments.json \
  internal/atproto/lexicon/social/coves/actor/getLikes.json \
  internal/atproto/lexicon/social/coves/actor/getPosts.json \
  internal/atproto/lexicon/social/coves/actor/getProfile.json \
  internal/atproto/lexicon/social/coves/actor/importBlueskyProfile.json \
  internal/atproto/lexicon/social/coves/actor/profile.json \
  internal/atproto/lexicon/social/coves/actor/searchActors.json \
  internal/atproto/lexicon/social/coves/actor/searchActorsTypeahead.json \
  internal/atproto/lexicon/social/coves/actor/signup.json \
  internal/atproto/lexicon/social/coves/actor/updateProfile.json \
  internal/atproto/lexicon/social/coves/feed/defs.json \
  internal/atproto/lexicon/social/coves/feed/describeFeedGenerator.json \
  internal/atproto/lexicon/social/coves/feed/generator.json \
  internal/atproto/lexicon/social/coves/feed/getCommentSkeleton.json \
  internal/atproto/lexicon/social/coves/feed/getDiscover.json \
  internal/atproto/lexicon/social/coves/feed/getFeed.json \
  internal/atproto/lexicon/social/coves/feed/getFeedGenerators.json \
  internal/atproto/lexicon/social/coves/feed/getFeedSkeleton.json \
  internal/atproto/lexicon/social/coves/feed/getTimeline.json \
  internal/atproto/lexicon/social/coves/feed/searchComments.json \
  internal/atproto/lexicon/social/coves/feed/searchPosts.json \
  internal/atproto/lexicon/social/coves/feed/sendInteractions.json \
  internal/atproto/lexicon/social/coves/feed/vote.json \
  internal/atproto/lexicon/social/coves/feed/vote/create.json \
  internal/atproto/lexicon/social/coves/feed/vote/delete.json \
  internal/atproto/lexicon/social/coves/aggregator/authorization.json \
  internal/atproto/lexicon/social/coves/aggregator/createApiKey.json \
  internal/atproto/lexicon/social/coves/aggregator/defs.json \
  internal/atproto/lexicon/social/coves/aggregator/disable.json \
  internal/atproto/lexicon/social/coves/aggregator/enable.json \
  internal/atproto/lexicon/social/coves/aggregator/getApiKey.json \
  internal/atproto/lexicon/social/coves/aggregator/getAuthorizations.json \
  internal/atproto/lexicon/social/coves/aggregator/getServices.json \
  internal/atproto/lexicon/social/coves/aggregator/listForCommunity.json \
  internal/atproto/lexicon/social/coves/aggregator/register.json \
  internal/atproto/lexicon/social/coves/aggregator/revokeApiKey.json \
  internal/atproto/lexicon/social/coves/aggregator/service.json \
  internal/atproto/lexicon/social/coves/aggregator/updateConfig.json \
  internal/atproto/lexicon/social/coves/community/acceptance.json \
  internal/atproto/lexicon/social/coves/community/block.json \
  internal/atproto/lexicon/social/coves/community/comment.json \
  internal/atproto/lexicon/social/coves/community/comment/create.json \
  internal/atproto/lexicon/social/coves/community/comment/delete.json \
  internal/atproto/lexicon/social/coves/community/comment/getComments.json \
  internal/atproto/lexicon/social/coves/community/comment/update.json \
  internal/atproto/lexicon/social/coves/community/create.json \
  internal/atproto/lexicon/social/coves/community/get.json \
  internal/atproto/lexicon/social/coves/community/getBlockedCommunities.json \
  internal/atproto/lexicon/social/coves/community/getCreationAllowance.json \
  internal/atproto/lexicon/social/coves/community/getMembers.json \
  internal/atproto/lexicon/social/coves/community/getSubscribers.json \
  internal/atproto/lexicon/social/coves/community/list.json \
  internal/atproto/lexicon/social/coves/community/post.json \
  internal/atproto/lexicon/social/coves/community/post/create.json \
  internal/atproto/lexicon/social/coves/community/post/delete.json \
  internal/atproto/lexicon/social/coves/community/post/getStatus.json \
  internal/atproto/lexicon/social/coves/community/post/update.json \
  internal/atproto/lexicon/social/coves/community/postv2.json \
  internal/atproto/lexicon/social/coves/community/profile.json \
  internal/atproto/lexicon/social/coves/community/removal.json \
  internal/atproto/lexicon/social/coves/community/search.json \
  internal/atproto/lexicon/social/coves/community/subscribe.json \
  internal/atproto/lexicon/social/coves/community/subscription.json \
  internal/atproto/lexicon/social/coves/community/unsubscribe.json \
  internal/atproto/lexicon/social/coves/community/update.json \
  internal/atproto/lexicon/social/coves/community/wiki.json

# 3. Moderation release (once, after the release gates below pass). Order
#    matters: the content-view definitions reference moderation.defs, and the
#    endpoints reference both, so each publish must resolve before the next.
#    3a. DNS delegation for the new authority, then confirm resolution:
CF_API_TOKEN=... LEXICON_DID=did:web:coves.social ./scripts/publish-lexicon-dns.sh --include-moderation
goat lex check-dns internal/atproto/lexicon/social/coves/moderation/defs.json
#    3b. Shared definitions first (publishes #banView as it stands):
goat lex publish \
  internal/atproto/lexicon/social/coves/moderation/defs.json
#    3c. Dependency closure: every ref in moderation.defs must resolve over
#        DNS/PDS before anything that references it is published.
goat lex resolve social.coves.moderation.defs
#    3d. Definitions that reference moderation.defs: actor.defs (its
#        accountBanNotice uses moderation.defs#reasonType) and the content
#        views (the commentView.record exception is expected in
#        `goat lex breaking`), then community.post.get, whose output union
#        references post.defs#moderatedPost and so must follow post.defs.
#        Step 3 ran on 2026-12-06. While the saves viewer fields are pending,
#        the comment and post defs reference feed.bookmark#saveVersion: do not
#        rerun this defs publish. Step 8c republishes both defs only after
#        step 8's operator review and 8b. Rerunning 3d first would publish
#        saves fields before the review and before feed.bookmark resolves.
goat lex publish --update \
  internal/atproto/lexicon/social/coves/actor/defs.json \
  internal/atproto/lexicon/social/coves/community/comment/defs.json \
  internal/atproto/lexicon/social/coves/community/post/defs.json
goat lex resolve social.coves.actor.defs
goat lex resolve social.coves.community.comment.defs
goat lex resolve social.coves.community.post.defs
goat lex publish --update internal/atproto/lexicon/social/coves/community/post/get.json
goat lex resolve social.coves.community.post.get
#    3e. The ban record, the eleven reviewed endpoints and
#        actor.getViewerAuthority, last:
goat lex publish \
  internal/atproto/lexicon/social/coves/moderation/ban.json \
  internal/atproto/lexicon/social/coves/moderation/removeContent.json \
  internal/atproto/lexicon/social/coves/moderation/restoreContent.json \
  internal/atproto/lexicon/social/coves/moderation/labelContent.json \
  internal/atproto/lexicon/social/coves/moderation/retractContentLabel.json \
  internal/atproto/lexicon/social/coves/moderation/banAccount.json \
  internal/atproto/lexicon/social/coves/moderation/unbanAccount.json \
  internal/atproto/lexicon/social/coves/moderation/removeCommunity.json \
  internal/atproto/lexicon/social/coves/moderation/restoreCommunity.json \
  internal/atproto/lexicon/social/coves/moderation/listActions.json \
  internal/atproto/lexicon/social/coves/moderation/listAdminActions.json \
  internal/atproto/lexicon/social/coves/moderation/getSubjectState.json \
  internal/atproto/lexicon/social/coves/actor/getViewerAuthority.json

# 4. Notifications release (once). notification.defs references actor.defs
#    and community.post.defs, so it runs after step 3d; the endpoints
#    reference notification.defs, so defs go first.
#    4a. DNS delegation for the new authority, then confirm resolution:
CF_API_TOKEN=... LEXICON_DID=did:web:coves.social ./scripts/publish-lexicon-dns.sh --include-notification
goat lex check-dns internal/atproto/lexicon/social/coves/notification/defs.json
#    4b. Shared definitions, then the five endpoints:
goat lex publish \
  internal/atproto/lexicon/social/coves/notification/defs.json
goat lex resolve social.coves.notification.defs
goat lex publish \
  internal/atproto/lexicon/social/coves/notification/getUnreadCount.json \
  internal/atproto/lexicon/social/coves/notification/listNotifications.json \
  internal/atproto/lexicon/social/coves/notification/updateSeen.json \
  internal/atproto/lexicon/social/coves/notification/getPreferences.json \
  internal/atproto/lexicon/social/coves/notification/putPreferences.json

# 5. Media release (once). media.uploadImage references embed.images, which
#    step 2 publishes.
#    5a. DNS delegation for the new authority, then confirm resolution:
CF_API_TOKEN=... LEXICON_DID=did:web:coves.social ./scripts/publish-lexicon-dns.sh --include-media
goat lex check-dns internal/atproto/lexicon/social/coves/media/uploadImage.json
#    5b. The endpoint:
goat lex publish \
  internal/atproto/lexicon/social/coves/media/uploadImage.json
goat lex resolve social.coves.media.uploadImage

# 6. Community roster release (once). The two roster queries, the
#    community state query for owners, moderators and admins, the two
#    roster procedures (a moderator resigns; the owner or an admin removes a
#    moderator), and the invitation procedures and queries (invite a
#    moderator, offer ownership, accept, decline, and the community's and the
#    viewer's pending invitations), the post procedures (a moderator
#    removes a post from the community or restores it), and the comment
#    procedures (a moderator removes a comment or restores it), and the ban
#    procedures and query (a moderator bans or unbans an account, and lists
#    the community's bans), and the report queue query and procedure (a
#    moderator lists the community's reported posts and comments, and
#    dismisses an entry); and the community.moderator role record they read
#    and write (a record in the community's repo at the subject's derived key,
#    carrying `subject`, `role`, `createdAt` and the optional `moderator`).
#    moderation.getCommunityState needs the _lexicon.moderation DNS authority
#    from step 3a first, so run this step after step 3a. The invitation
#    schemas reference community.defs#invitationView, which is already live.
goat lex publish \
  internal/atproto/lexicon/social/coves/community/moderator.json \
  internal/atproto/lexicon/social/coves/community/getModerators.json \
  internal/atproto/lexicon/social/coves/community/getActorRoles.json \
  internal/atproto/lexicon/social/coves/moderation/getCommunityState.json \
  internal/atproto/lexicon/social/coves/community/resignModerator.json \
  internal/atproto/lexicon/social/coves/community/removeModerator.json \
  internal/atproto/lexicon/social/coves/community/inviteModerator.json \
  internal/atproto/lexicon/social/coves/community/offerOwnership.json \
  internal/atproto/lexicon/social/coves/community/acceptInvitation.json \
  internal/atproto/lexicon/social/coves/community/declineInvitation.json \
  internal/atproto/lexicon/social/coves/community/listInvitations.json \
  internal/atproto/lexicon/social/coves/community/listViewerInvitations.json \
  internal/atproto/lexicon/social/coves/community/removePost.json \
  internal/atproto/lexicon/social/coves/community/restorePost.json \
  internal/atproto/lexicon/social/coves/community/removeComment.json \
  internal/atproto/lexicon/social/coves/community/restoreComment.json \
  internal/atproto/lexicon/social/coves/community/banAccount.json \
  internal/atproto/lexicon/social/coves/community/unbanAccount.json \
  internal/atproto/lexicon/social/coves/community/listBans.json \
  internal/atproto/lexicon/social/coves/community/listReports.json \
  internal/atproto/lexicon/social/coves/community/dismissReports.json
goat lex resolve social.coves.community.getModerators
goat lex resolve social.coves.moderation.getCommunityState
goat lex resolve social.coves.community.removeModerator
goat lex resolve social.coves.community.acceptInvitation
goat lex resolve social.coves.community.listViewerInvitations
goat lex resolve social.coves.community.removePost
goat lex resolve social.coves.community.removeComment
goat lex resolve social.coves.community.banAccount

# 7. Community bridgedStats view update (once, after its publish is decided).
#    Carries the pending bridgedStats def and view properties in
#    community/defs.json; afterwards community/defs.json returns to step 2.
goat lex publish --update \
  internal/atproto/lexicon/social/coves/community/defs.json

# 8. Private saves release (once). Run only after an operator has reviewed the
#    _lexicon.bookmark.feed delegation, sandbox evidence, this step and
#    docs/SAVES_COMPATIBILITY.md. Publishing a schema does not make a PDS
#    enforce it; the AppView validates writes and imports itself.
#    8a. DNS delegation for the new authority, then confirm resolution:
CF_API_TOKEN=... LEXICON_DID=did:web:coves.social ./scripts/publish-lexicon-dns.sh --include-bookmark
goat lex check-dns internal/atproto/lexicon/social/coves/feed/bookmark/create.json
#    8b. The bookmark record and its shared scalar defs (subject, saveVersion,
#        requestId), which everything below references:
goat lex publish \
  internal/atproto/lexicon/social/coves/feed/bookmark.json
goat lex resolve social.coves.feed.bookmark
#    8c. The additive viewer fields (saved, saveVersion) in the content views:
goat lex publish --update \
  internal/atproto/lexicon/social/coves/community/comment/defs.json \
  internal/atproto/lexicon/social/coves/community/post/defs.json
goat lex resolve social.coves.community.comment.defs
goat lex resolve social.coves.community.post.defs
#    8d. The Space, the two procedures and the query, last:
goat lex publish \
  internal/atproto/lexicon/social/coves/feed/saves.json \
  internal/atproto/lexicon/social/coves/feed/bookmark/create.json \
  internal/atproto/lexicon/social/coves/feed/bookmark/delete.json \
  internal/atproto/lexicon/social/coves/actor/getSaved.json
goat lex resolve social.coves.feed.saves
goat lex resolve social.coves.feed.bookmark.create
goat lex resolve social.coves.feed.bookmark.delete
goat lex resolve social.coves.actor.getSaved

# 9. Verify resolution end-to-end, and unpublish anything retired.
goat lex check-dns internal/atproto/lexicon/social/coves
goat lex status internal/atproto/lexicon/social/coves
goat lex resolve social.coves.community.post
goat lex resolve social.coves.moderation.listActions
goat lex resolve social.coves.notification.listNotifications
```

Record updates use the same `goat lex publish --update`: records are keyed by
NSID and overwritten in place. Run `goat lex breaking` and `goat lex diff`
first, always. Anything `breaking` flags that is not in the accepted
exceptions needs a new NSID, not an `--update`.

## Retired schemas

The unrouted community ban schemas `moderation/banUser.json`,
`moderation/getBanStatus.json`, `moderation/listBans.json` and
`moderation/unbanUser.json` were deleted on 2026-11-16, replaced by
`community/banAccount.json`, `community/unbanAccount.json` and
`community/listBans.json` (a ban's state is in `moderation.getCommunityState`
and the `community.get` viewer state). They were never published; the test
still refuses them in a publish command.

`goat lex publish` writes only what it is given, so a schema whose file was
deleted stays live until it is explicitly removed with
`goat lex unpublish <nsid>`. A 2026-07 directory sweep published three schemas
that should not be live: `social.coves.community.post.search` (never served,
replaced by `feed.searchPosts`), the held-back `community.rules`, and the
pre-redesign `community.moderator`. All three were unpublished; as of
2026-10-06 none of them resolved. `community.rules` and `post.search` must stay
unpublished; if `goat lex resolve` ever succeeds for one of them, unpublish it
again. The redesigned `community.moderator` role record is published in
step 6.

`social.coves.feed.getAll` and `social.coves.feed.getCommunity` were published
with no route and their files are deleted; `social.coves.feed.getFeed`
replaces them. Both are to unpublish after merge with
`goat lex unpublish <nsid>`.

## Release gates the build does not run

`make ci` proves the schemas load, every fragment resolves locally, and the
fixtures behave. These gates are operator- or client-owned. They must pass
before the moderation release and before the admin workflow is enabled:

1. `goat lex lint` / `goat lex breaking` / `goat lex diff` review of the whole
   `social/coves` tree, by hand, with only the accepted exceptions appearing
   in `breaking`.
2. DNS delegation of `_lexicon.moderation.coves.social` and
   `goat lex check-dns` before step 3b.
3. Dependency closure resolution through DNS/PDS after each publish in step 3
   (`goat lex resolve` on `moderation.defs`, then on `comment.defs` and
   `post.defs`, then on each endpoint). A reference that does not resolve on
   the network blocks the next publish.
4. Live-record compatibility check (`cmd/validate-live` against an explicitly
   selected real PDS; never a public identity or PDS dependency in the
   hermetic stack).
5. Older-decoder gate for `community.post.get` in the client repos
   (`coves-frontend`, `coves-mobile`). Supported web and mobile builds must
   decode a 25-URI response containing normal posts plus an unknown union
   variant, render `deletionReason: moderator`, tolerate the optional
   `moderation` object, and handle thread `NotFound` without a crash loop.
   Until this passes, leave `MODERATION_ADMINS` empty so no admin action can
   create a removal: `community.post.get` serves `#moderatedPost` for every
   instance removal and has no `#notFoundPost` fallback switch. Never
   substitute the community-only `#removedPost`.

[MODERATION.md](MODERATION.md) cites release gate 5 by number, so keep the
numbering.
