# PRD: Community moderators mark posts and comments NSFW

**Status:** Draft 1, 2026-12-05. Nothing is built. Open questions in § 9 need Bretton's answers before the build.

**Scope:** Coves AppView (`coves`), web client (`coves-frontend`), mobile client (`coves-mobile`). Tidepool only as a consumer contract (§ 7).

**Related:** [Community moderators](PRD_COMMUNITY_MODERATORS.md) (§ 2, Q8 and § 10 deferred this work), [NSFW coverage and auto-labels](PRD_NSFW_AUTOLABEL.md), [Moderation](MODERATION.md), [Moderation labels](plans/MODERATION_LABELS.md), the draft [Moderation outcome notifications](PRD_MODERATION_NOTIFICATIONS.md) on branch `docs/prd-moderation-notifications`, [Hosted community federation support](PRD_HOSTED_COMMUNITY_FEDERATION_SUPPORT.md) and Tidepool's `docs/PRD_NATIVE_COMMUNITY_FEDERATION.md`.

## 1. What exists today

Audited 2026-12-05 against coves `origin/main` `ccef6a90`, coves-frontend `origin/main` `a456ac2f`, coves-mobile `prd/prd_mobile_community_moderators` `ce2f7c4` (MacBook worktree) and tidepool `origin/main` `5f81107`.

| Piece | Today |
|---|---|
| Mark or retract NSFW on a post or comment | Instance admins only. `labelContent` and `retractContentLabel` sit behind `RequireInstanceAdmin` (`internal/api/routes/moderation.go`). The label is the instance's, signed and published on the labeler stream. |
| Community moderator actions | Remove and restore posts and comments, ban and unban, team management, report queue. No label action and no `label` token in `viewer.communityModeration`. |
| Community-wide flag | The owner can set `nsfw` in the community's `contentWarnings` (web settings). Per NSFW PRD Q7 this does not blur the community's posts. It does stop the classifier from auto-labelling them. |
| Storage | `moderation_decisions` already allows `kind = 'label'` with `scope_kind = 'community'` and a `scope_community_did` (migration 050). Nothing writes such a row. |
| Served views | Post and comment views build `moderation.contentLabels[].sources` from every active label decision, with `scope.kind` and `scope.communityDid` (`post_repo.go`, `comment_repo.go` `ActiveLabelsByURIs`). A community-scope decision would be served with no read-side change. |
| Web | Every sensitivity check (`isSensitivePost`: post and comment blur, notification rows, profile comments, RSS) treats any active `nsfw` content label as sensitive, whatever its source. `labelAttribution` already maps a `community` source to "Labeled by community moderators." The Appeal button is offered only for the `instance` origin. |
| Mobile | `Post.isSensitive` blurs on any `nsfw` content label, whatever its source, so old installs would blur a community label. Mobile has no "Labeled by…" line yet (the NSFW PRD's chunk 7 mobile part is not built). The mobile moderators PRD lists "no moderator NSFW marking" as a carried-over decision. |
| Appeals | `createReport` with `#reasonAppeal` accepts only an active instance `nsfw` label; a community-scope label is `NoActiveLabel`. Appeals are admin-only and excluded from community queues. |
| Notifications | `contentLabeled` fires only for automatic instance labels. Manual admin labels notify nobody. |
| Public modlog | `listActions` never returns `label` or `retract-label` (Q-LABEL-LOG, 2026-09-30); `listAdminActions` does. |
| Tidepool | Ignores instance `nsfw` labels (`materialize/label_withholds.go`); NSFW PRD R5 (label → Lemmy `sensitive`) is not built. Native-content `sensitive` comes only from the author's self-label (`apobject/object.go`). |
| Lemmy and PieFed | Only a post's creator can change its NSFW flag. Lemmy 0.19.20 refuses an `Update` of a `Page` whose actor is not the creator (`create_or_update/post.rs` `verify_urls_match(actor, creator)`), and its API refuses a non-creator edit (`api_crud/src/post/update.rs:100`). Lemmy moderators have no "mark someone's post NSFW" action. |

So: **no, community moderators cannot mark posts NSFW today, on any client.** Owners can flag the whole community, which does not blur anything.

## 2. Goal

1. The owner and moderators of a community hosted on this instance can mark a post or comment in that community NSFW, and remove a mark they (or another moderator of the same community) made.
2. Readers see the content blurred, with "Labeled by community moderators."
3. The mark sits alongside the author's self-label and the instance label without changing either.
4. The author can find out and contest it (Q2, Q3).

## 3. Non-goals

- Marking a whole community NSFW. The owner already can; making that flag blur posts is NSFW PRD Q7, unchanged.
- Labels other than `nsfw` (`spoiler`, `violence`, `porn`, …). The record allows other values later.
- Moderators retracting or overriding an instance label, or an author's self-label.
- Per-community labelers, or publishing community marks as signed atProto labels (§ 4.1).
- Moderating bridged communities from Coves.
- Changing what instance admins can do with instance authority.

## 4. Design

### 4.1 A record in the community's repo, not a label

The 2026-10-19 decision (MODERATION_LABELS.md § Community scope, PRD_COMMUNITY_MODERATORS.md Q1) is that community decisions are records in the community's repo and that there are no per-community labelers. The moderators PRD noted that an NSFW mark is a classification rather than an admission decision, and named it the natural first use of "option E", a derived label projection. This PRD keeps records as the source of truth and does **not** build the projection:

| | Option | Verdict |
|---|---|---|
| **A** | **A `social.coves.community.contentLabel` record in the community repo, written by the moderator pipeline, indexed into `moderation_decisions` with community scope** | **Recommended.** Reuses the community action pipeline, intents, versions, the consumer pattern and the existing read side. Visible on the firehose to Tidepool and any other AppView. Survives a repo export. |
| B | Sign a label with the instance labeler key | Misattributes the decision to Coves moderation, which would then have to defend it in appeals and on every consumer that trusts Coves. MODERATION_LABELS.md forbids packing a community into `val`. |
| C | Each community is a labeler | Rejected in the moderators PRD § 2 for its per-community key and PLC cost. |
| D | AppView-only decision rows, no record | Smallest build, but invisible to Tidepool and other AppViews, and it contradicts how every other community decision works. |
| E | A plus a later projection into labels signed by the community DID | Remains an option, unchanged from the moderators PRD. Not needed for any client. |

### 4.2 The record

`social.coves.community.contentLabel`, patterned on `community.removal`:

- In the community's repo; applies only in the repo of the community the subject is indexed in (a comment's community is its root post's, as for comment removals).
- `key: any`, deterministic rkey: the base32 SHA-256 of the canonical subject AT-URI and the value (`<uri>#<val>`), so each (subject, value) has one record per community. Deleting the record retracts the mark. Rewriting it is a no-op unless the value set changes.
- Fields: `subject` (`com.atproto.repo.strongRef`, required; the CID is audit metadata, the mark applies to the URI across edits, like instance labels), `val` (string, required, open `knownValues: ["nsfw"]`, max 128 bytes), `createdAt` (required), `moderator` (DID, optional, as on `community.removal` and `moderation.ban` written by community actions; never used for authorization).
- No `reason`. An NSFW mark is a classification, and the instance label takes no public reason either. Moderators who want to explain use the removal flow or the modlog note (Q4).
- Unknown `val` values are indexed and ignored for display, so a later value does not need a consumer change to validate.

### 4.3 Indexing and enforcement

- A new consumer handler indexes the record into `moderation_decisions` (`kind = 'label'`, `value`, `scope_kind = 'community'`, `scope_community_did`, `authority_did` = community DID), with the same repo-authority check as bans and comment removals: the record counts only in the repo of the subject's community. A record for a subject not yet indexed is held, as comment removals are, and applies when the subject arrives.
- Deleting the record deactivates the decision. Each change advances the subject's `community_subject_versions` row once, so `getCommunityState` and `expectedVersion` work as for removals. `getCommunityState` adds the active community labels to the post and comment state.
- The served shape does not change: the decision joins `contentLabels[].sources` with `scope.kind: community`. Every client that blurs on an instance label blurs on this one.
- Removal still wins. A community-removed or instance-removed subject shows no content, whatever its labels; marking does not restore anything and restoring does not clear the mark.
- A mark never changes feed eligibility, search or ranking, the same as instance labels.

### 4.4 Actions and authorization

Two procedures, on the community action pipeline (`moderation.CommunityActionService`, MODERATION.md § Community moderation: actions), with its validation, authorization before any other read, locks, idempotency key, `expectedVersion`, durable intent, `applyWrites` with `swapCommit`, and local completion before the response:

- `social.coves.community.labelContent` (`subject` strongRef, `labelValue`, `idempotencyKey`, `expectedVersion`). Writes the record.
- `social.coves.community.retractContentLabel` (same inputs). Deletes the record.

Rules:

- Caller must hold moderator authority in the subject's community under `communities.RoleAuthorizer`: owner, usable moderator, or an instance admin acting for the community (`adminActing` in the log). The community must be hosted here and not removed.
- Any moderator of the community may retract any community mark there, as with removals.
- `labelValue` is `nsfw` only in this release (`UnsupportedLabel` otherwise).
- A subject its author deleted, or that is removed by the community or the instance, is refused (`StateConflict`): the mark would have no visible effect and the author cannot see it.
- Labelling a subject that already carries an active community `nsfw` mark returns the existing result (`unchanged`), as instance labels do.
- The author's self-label and an instance label do not block the action. The mark is independent: if the author later removes their self-label, the community mark keeps the content blurred.
- Rate limits: the existing per-moderator and per-community limits on community actions cover these.

### 4.5 What the viewer may do

`viewer.communityModeration` on post and comment views gains `label` (no active community `nsfw` mark) or `retract-label` (one is active), using the instance token names. Computed by `CommunityPostViewerActions` / `CommunityCommentViewerActions` for live, visible subjects only. An admin who also moderates sees both lists and chooses the authority with the existing `AuthorityChoiceModal` (web) and act-as choice (mobile).

### 4.6 Interaction with the other label sources

| Sources active | Blur | "Labeled by…" lines | Who can clear what |
|---|---|---|---|
| Author self-label | yes | the author | author only |
| Community mark | yes | community moderators | community moderators (and admins acting for the community) |
| Instance label (manual or automatic) | yes | Coves moderation | instance admins |
| Any combination | yes | one line per source, author first | each source independently |

- **Classifier.** `AlreadyMarkedNSFWSuppression` also skips the automatic label when an active community `nsfw` mark exists on the subject, matching the existing skip for a self-label or a community `nsfw` content warning (Q6). The skip is final for that result and CID, as today. A community retraction does not trigger a re-score and does not suppress a later one (`RetractedLabelSuppression` stays instance-only).
- **Instance admins.** An admin can still apply the instance label on top. Retracting the instance label leaves the community mark, and the reverse.
- **Appeal suppression.** An instance appeal grant does not touch the community mark.

### 4.7 Appeals (Q2)

Recommended: the author contests a community mark with the same Appeal button, and it goes to the community's moderators.

- The client calls a new Coves procedure, `social.coves.community.appealContentLabel` (`subject` strongRef, optional `reason`), from the community attribution line the author tapped. `createReport` stays the instance appeal path: its upstream lexicon has no field to say which of two active labels is appealed, and a subject can carry both. Third-party atProto clients reach only the instance path, which is acceptable because they cannot show a community mark's source either.
- A community appeal is an `admin_reports` row with reason `appeal`, a `community_did` and the appealed community action. It appears in the community's report queue as its own entry type (`appeal`), with the subject, the appellant's reason and the appellant shown (the author is not a confidential reporter). It does not alert Telegram.
- Grant: a moderator retracts the mark (`retractContentLabel`), which resolves the open appeal as `granted` in the same transaction, as the instance path does. Deny: `social.coves.community.denyAppeal`, mirroring `moderation.denyAppeal`. One open appeal per subject and one per (URI, CID) ever, as today.
- Instance admins see community appeals in `listAppeals` too and can act for the community. A rogue moderator team is still handled the way the moderators PRD § 6 says: an admin acts for the community or removes it.
- Smaller alternative: no appeal in this release. The "Learn more" dialog for a community mark says to contact the community's moderators and links to the community page. Saves roughly the chunk 4 work (§ 10).

### 4.8 Modlog (Q4)

Instance label entries are withheld from the public `listActions` (Q-LABEL-LOG) because the blur is the public signal and a public list of labelled content is a directory of NSFW material. The same reasoning applies to community marks.

Recommended:

- Every community `label` and `retract-label` is logged as a community-scope action with its actor, like other community actions, with the label value.
- The public `listActions` keeps excluding them.
- The community's owner, moderators and instance admins see them when they call `listActions` with `community=` for a community where they hold moderator authority. This is the first authenticated widening of the public log; the alternative is a separate `social.coves.community.listModActions`. The plan picks whichever keeps `NewActionView`'s allowlist rule intact.
- Smaller alternative: list them publicly in the community modlog (one predicate change), accepting the directory effect.

A record written outside Coves (another host, a manual repo write) is logged with no actor, as other community records are.

### 4.9 Notifications (Q3)

Fits the one-mapping design in the draft moderation outcome notifications PRD (§ 5.1 there):

| scope | subject | action | reason |
|---|---|---|---|
| community | post/comment | `label`, `nsfw` | `contentLabeled` with `labelScope: community` and `community` |
| community | post/comment | `retract-label` | none (Q3) |

- The row names the community, not the moderator (that PRD's Q3).
- Same effect rules as that PRD § 4.1: no row for a superseded, held or echoed change, for an inherited record older than the freshness window, or when the moderator is the author.
- `contentLabeled` gains a `labelScope` field (`instance` or `community`); the existing automatic rows are `instance`. Clients word the row from it and offer Appeal when Q2 is yes.
- If this PRD is built before the notifications PRD, the call goes through today's `writeModerationNotificationTx` directly and moves onto `notifyModerationOutcomeTx` when that lands. Recommended order: notifications first (§ 10).

Manual instance labels still notify nobody. That is an existing inconsistency, recorded in § 12, not changed here.

### 4.10 Federation (Q5)

- **Tidepool reads the record, not a label.** Community records already travel on the firehose Tidepool consumes for hosted communities. Once NSFW PRD R5 (instance label → Lemmy `sensitive`) is built, the same delivery covers a community mark: on a mark on **Coves-authored** content that Tidepool delivered, it sends an `Update` of the `Page` or `Note` from the author's persona with `sensitive: true`; on retraction, an `Update` whose `sensitive` comes from the author's self-label and any other active mark it honours.
- **Content authored on Lemmy or PieFed** cannot be marked there by anyone but its creator (§ 1). A Coves mark on such content stays local: Coves readers see it blurred, the copy on its home instance is not. This matches what a Lemmy moderator can do, which is nothing.
- **Bridged communities** cannot be marked (not hosted, § 4.4). Their Lemmy moderators have no equivalent action to bridge.
- **Moderator identity.** The record's `moderator` field is never sent to Lemmy; `Update` is the author's activity.
- Recommended: no Tidepool work in this PRD. Add community marks to R5's scope when R5 is built, and record the contract in Tidepool's native community federation PRD. Until then, marks are local to Coves, the same as instance labels are today.

## 5. Web

On `main` (the moderator tools are merged at `a456ac2f`):

- Post menu (`PostActionsMenu.svelte`) and comment menu (`CommentActions.svelte`): "Mark NSFW" and "Remove NSFW label" from `viewer.communityModeration`, under the community moderation group, with the existing authority choice for an admin who also moderates. Reuse the instance label call sites, switching the procedure by authority.
- Attribution line: already renders "Labeled by community moderators." No change unless Q2 adds Appeal for the community origin (`LabelAttribution.svelte` `canAppeal`), which then calls the community appeal procedure.
- Report queue (Q2): render the `appeal` entry type with Grant (retract) and Deny.
- Notification row (Q3): `ModerationOutcomeRow.svelte` words a community `contentLabeled` as "Moderators of c/name marked your post NSFW."
- Strings in `en.json`.

## 6. Mobile

On `prd/prd_mobile_community_moderators` after its current chunks:

- Post and comment menus: Mark NSFW / Remove NSFW label from `communityModeration`, with the act-as choice.
- Attribution line: mobile has none today. The smallest step that makes a community mark explainable is the NSFW PRD's chunk 7 mobile part (author, instance and community lines). Recommended to build it here, since without it a mobile reader sees a blur with no source.
- Appeal (Q2), report-queue appeal entries (Q2) and the notification row (Q3, through the moderation outcome row the notifications PRD adds).
- Old installs keep working: they blur on any `nsfw` content label and ignore the new tokens.

## 7. Contracts other work depends on

- **Tidepool:** `social.coves.community.contentLabel` records in hosted communities' repos, rkey and fields as § 4.2; `val` open set; delete means retract. Only `nsfw` affects `sensitive`.
- **Other AppViews:** they index the record from the firehose under their own trust in the community's repo, as for removals.
- **Lexicon publishing:** the record and the two procedures (four with Q2) go on the held-back list until both clients are released, then publish per LEXICON_PUBLISHING.md. `moderation/defs.json` gains no field. `notification/defs.json` gains `labelScope` (Q3).

## 8. Security and abuse

- Authorization reads only the indexed roster of a hosted community; the subject's community comes from indexed content, never the request.
- A compromised moderator account can mark many posts; the effect is a blur that readers can click through, it is logged, every mark is retractable, and the per-moderator rate limit bounds it.
- A mark is visible on the community repo, so it is public in the protocol sense regardless of Q4. Q4 only decides whether Coves lists it.
- Hostile records from another host: the consumer bounds `val` and ignores unknown values; the record carries no free text.
- Erasure: not audited for this draft. The mark's decision row and its record in the community repo follow whatever erasure does today for community removal decisions and records on an erased author's content; the plan reads that path and states it before chunk 1.

## 9. Open questions for Bretton

- **Q1. Mechanism.** Record in the community repo (§ 4.1 option A)? Recommended: yes. It is the only option that keeps the 2026-10-19 "community decisions are records" rule, reaches Tidepool, and needs no read-side change.
- **Q2. Appeals.** Who handles an appeal of a moderator's mark? Recommended: the community's own moderators, through their report queue, with admins able to act for the community (§ 4.7). Smaller alternative: no appeal in this release, and the "Learn more" dialog points the author at the community's moderators.
- **Q3. Notify the author?** Recommended: yes on a mark (`contentLabeled`, community scope, naming the community); no on a retraction, matching today's instance behaviour where retraction notifies only through an appeal outcome.
- **Q4. Modlog.** Recommended: logged, visible to the community's moderators and admins, withheld from the public log like instance labels. Smaller alternative: public in the community modlog.
- **Q5. Federation.** Recommended: no Tidepool work now; community marks join NSFW PRD R5 when it is built, and reach Lemmy only for Coves-authored content.
- **Q6. Classifier.** Should an active community mark stop the automatic instance label, as a self-label or the community's `nsfw` warning does? Recommended: yes. The label would be redundant, and an instance label the author then has to appeal to Coves admins is worse than the one already there.
- **Q7. Comments too?** Recommended: yes, posts and comments together. Instance labels already cover both, and a comment image is the exposure the NSFW PRD called the largest.
- **Q8. Build order.** Recommended: finish the moderation outcome notifications PRD first (so § 4.9 is one mapping row), then this backend, then web on main, then mobile on its moderators branch.

## 10. Chunks

1. Backend: `community.contentLabel` lexicon, consumer and indexing into `moderation_decisions`, held records, subject versions, `getCommunityState` label state, erasure behaviour.
2. Backend: `community.labelContent` and `community.retractContentLabel` on the community action pipeline, viewer tokens, modlog entries and visibility (Q4), classifier suppression (Q6).
3. Backend: notification mapping row and `labelScope` (Q3).
4. Backend: community appeals (Q2): procedure, queue entry, grant on retract, deny.
5. Web: menus, appeal and queue entry, notification row.
6. Mobile: menus, attribution line, appeal and queue entry, notification row.
7. Live QA on the local stack with a real moderator and real author accounts: mark, blur on web (Firefox) and the emulator, retract, appeal and both resolutions, firehose copy and replay, a record written directly to a community repo, a removed and a deleted subject refused, admin acting for the community.

Chunks 1-2 alone deliver the capability with the existing attribution line on web.

## 11. Testing

Real infrastructure only, per TEST_ARCHITECTURE.md.

- T2: real moderator, owner, admin and author accounts through `testkit`; each procedure writes or deletes the record on the community's PDS; views show the community source before the response returns; the firehose copy changes nothing; a replay changes nothing.
- Authorization: non-moderator, removed moderator (right after removal), moderator of another community, instance-banned moderator, bridged or non-hosted community, removed community: all refused.
- Independence: self-label, community mark and instance label in every apply and retract order; removal hides all; restore leaves marks.
- Consumer: record before its subject is held and applies; record in the wrong community's repo is ignored; unknown `val` indexed and not served as `nsfw`; delete retracts.
- Classifier: an active community mark skips the automatic label (`auto_label_skipped_already_marked`); a community retraction does not suppress a later automatic label.
- Clients: browser tests for the menus and attribution; mobile widget tests; live run per chunk 7.

## 12. Recorded, not in scope

- **Manual instance labels notify nobody.** Only automatic ones do. Making admin labels notify is one mapping row in the notifications PRD; raised here because a community mark would otherwise be the only manual label that notifies.
- **Option E label projection** of community marks, for third-party labeler-aware apps. Unchanged from the moderators PRD.
- **Community `nsfw` warning blurring its posts** (NSFW PRD Q7). Moderators marking posts one by one is partly a workaround for it.
