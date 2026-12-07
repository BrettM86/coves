# PRD: Community moderators mark posts and comments NSFW

**Status:** Approved for planning, 2026-12-05. Bretton answered § 9 the same day. Draft 2 was revised after a `/second-opinion` review of draft 1 (§ 13). Built on `prd/prd_community_moderator_nsfw` (backend, chunks 01-05, 2026-12-06), not merged to main; see Implementation notes. This build covers the AppView and web; mobile and Tidepool are separate work (Q5, Q8).

**Scope:** Coves AppView (`coves`), web client (`coves-frontend`), mobile client (`coves-mobile`). Tidepool only as a consumer contract (§ 7).

**Related:** [Community moderators](PRD_COMMUNITY_MODERATORS.md) (its § 5, Q8, § 10 and § 12 deferred this work), [NSFW coverage and auto-labels](PRD_NSFW_AUTOLABEL.md), [Moderation](MODERATION.md), [Moderation labels](plans/MODERATION_LABELS.md), the approved [Moderation outcome notifications](PRD_MODERATION_NOTIFICATIONS.md) (branch `docs/prd-moderation-notifications`, `66a60f43`), [Hosted community federation support](PRD_HOSTED_COMMUNITY_FEDERATION_SUPPORT.md) and Tidepool's `docs/PRD_NATIVE_COMMUNITY_FEDERATION.md`. The moderators, NSFW and federation-support PRDs are untracked files in the main `~/Code/coves` checkout, not on `origin/main`.

## 1. What exists today

Audited 2026-12-05 against coves `origin/main` `ccef6a90`, coves-frontend `origin/main` `a456ac2f`, coves-mobile `prd/prd_mobile_community_moderators` `ce2f7c4` (MacBook worktree) and tidepool `origin/main` `5f81107`.

| Piece | Today |
|---|---|
| Mark or retract NSFW on a post or comment | Instance admins only. `labelContent` and `retractContentLabel` sit behind `RequireInstanceAdmin` (`internal/api/routes/moderation.go`). The label is the instance's, signed and published on the labeler stream. `SetLabelDecision` writes `scope_kind = 'instance'` only. |
| Community moderator actions | Remove and restore posts and comments, ban and unban, team management, report queue. No label action and no `label` token in `viewer.communityModeration` (`viewer_actions.go`). |
| Community-wide flag | The owner can set `nsfw` in the community's `contentWarnings` (web settings). Per NSFW PRD Q7 this does not blur the community's posts. It does stop the classifier from auto-labelling them. |
| Storage | `moderation_decisions` already allows `kind = 'label'` with `scope_kind = 'community'` and a `scope_community_did` (migration 050). Nothing writes such a row. |
| Served views | Post views (an inline subquery in `post_repo.go`) and comment views (`comment_repo.go` `ActiveLabelsByURIs`) build `moderation.contentLabels[].sources` from every active label decision, whatever its value, with `scope.kind` and `scope.communityDid`. A community-scope `nsfw` decision would be served with no change to these reads. |
| Web | Every sensitivity check (`isSensitivePost`: post and comment blur, notification rows, profile comments, RSS) treats any active `nsfw` content label as sensitive, whatever its source. `labelAttribution` already maps a `community` source to "Labeled by community moderators." The Appeal button is offered only for the `instance` origin. |
| Mobile | The MacBook's local `main` (`f42d68f`, not yet on `origin/main`) blurs posts and comments on any `nsfw` content label, shows "Labeled by the author.", "Labeled by Coves moderation." and "Labeled by community moderators." lines, each with a circled ! button that opens a sheet explaining the label, offers Appeal there for a Coves moderation label, and renders `contentLabeled` and `appealResolved` rows. It has no report queue. The moderators branch (`ce2f7c4`) predates that commit, and its PRD lists "no moderator NSFW marking" as a carried-over decision. |
| Appeals | `createReport` with `#reasonAppeal` accepts only an active instance `nsfw` label (`activeInstanceNSFWLabelTx`); a community-scope label is `NoActiveLabel`. Appeals are admin-only and excluded from community queues. Uniqueness is keyed on `target_uri` and `(target_uri, subject_cid)` only (migration 104). |
| Rate limits | Community actions have separate budgets: `RemovalLimits` (counts `remove` and `apply-removal`) and `BanLimits`. Nothing would count a label. |
| Notifications | `contentLabeled` fires only for automatic instance labels. Manual admin labels notify nobody. |
| Public modlog | `listActions` never returns `label` or `retract-label` (Q-LABEL-LOG, 2026-09-30); `listAdminActions` does. |
| Tidepool | Ignores instance `nsfw` labels (`materialize/label_withholds.go`); NSFW PRD R5 (label → Lemmy `sensitive`) is not built. Native-content `sensitive` comes only from the author's self-label (`apobject/object.go`). Tidepool does not consume the removal records Coves writes in hosted communities (MODERATION.md § Scope). |
| Lemmy | Only a post's creator can change its NSFW flag. Lemmy 0.19.20 refuses an `Update` of a `Page` whose actor is not the creator (`CreateOrUpdatePage::verify`, `verify_urls_match(actor, creator)`), and its API refuses a non-creator edit (`update_post`, `is_post_creator`). Lemmy moderators have no action to mark someone else's post NSFW. PieFed was not checked. |

So: **no, community moderators cannot mark posts NSFW today, on any client.** Owners can flag the whole community, which does not blur anything.

## 2. Goal

1. The owner and moderators of a community hosted on this instance can mark a post or comment in that community NSFW, and remove a mark any moderator of that community made.
2. Readers see the content blurred, with "Labeled by community moderators."
3. The mark sits alongside the author's self-label and the instance label without changing either.
4. The author is told and can contest it (Q2, Q3).

## 3. Non-goals

- Marking a whole community NSFW. The owner already can; making that flag blur posts is NSFW PRD Q7, unchanged.
- Labels other than `nsfw` (`spoiler`, `violence`, `porn`, …). The record allows other values later; this release indexes none of them (§ 4.3).
- Moderators retracting or overriding an instance label, or an author's self-label.
- Per-community labelers, or publishing community marks as signed atProto labels (§ 4.1).
- Moderating bridged communities from Coves.
- Changing what instance admins can do with instance authority.

## 4. Design

### 4.1 A record in the community's repo, not a label

The 2026-10-19 decision (MODERATION_LABELS.md § Community scope, PRD_COMMUNITY_MODERATORS.md Q1) is that community decisions are records in the community's repo, that labels never project community decisions, and that there are no per-community labelers. The moderators PRD noted that an NSFW mark is a classification rather than an admission decision, and named it the natural first use of its "option E", a label projection signed by the community DID. This PRD keeps records as the only mechanism and does **not** build the projection. The option letters below are this PRD's own.

| | Option | Verdict |
|---|---|---|
| **1** | **A `social.coves.community.contentLabel` record in the community repo, written by the community action pipeline, indexed into `moderation_decisions` with community scope** | **Recommended.** Keeps the 2026-10-19 rule. The community, not Coves, is the visible author of the decision, on the firehose and in a repo export. Reuses the pipeline, intents, versions, the held-record consumer pattern, and the served label shape. |
| 2 | Sign a label with the instance labeler key | Attributes the decision to Coves moderation, which would then answer for it in appeals and on every consumer that trusts the Coves labeler. Tidepool would get it for free once R5 is built, which is the one advantage. MODERATION_LABELS.md forbids packing a community into `val`. |
| 3 | Each community is a labeler | Rejected in the moderators PRD § 2 for its per-community key and PLC cost. |
| 4 | AppView-only decision rows, no record | Smallest build, but invisible to other AppViews and Tidepool, and unlike every other community decision. |
| 5 | Option 1 plus a later projection into labels signed by the community DID | The moderators PRD's option E. Would reverse MODERATION_LABELS.md's "labels never project community decisions" line. Not needed by any client. |

### 4.2 The record

`social.coves.community.contentLabel`, patterned on `community.removal`:

- In the community's repo. A post mark applies when the post is indexed in that community. A comment mark applies when the comment's parent chain reaches a post indexed in that community (the comment-removal rule, MODERATION.md § Community comment removals, not `root_uri`).
- `key: any`, deterministic: the unpadded lowercase base32 (RFC 4648 `a-z2-7`) encoding of the SHA-256 digest of the bytes of `<subject AT-URI>#<val>`, the encoding `posts.SubjectRkey` uses. Always 52 characters. The `#` appears only in the hash input, never in the key, since `#` is not a valid record-key character. One record per (subject, value) per community. Deleting the record retracts the mark.
- Fields: `subject` (`com.atproto.repo.strongRef`, required; the CID records the version the moderator saw, and the mark applies to the URI across later edits, as instance labels do), `val` (string, required, open `knownValues: ["nsfw"]`, `maxLength` 128), `createdAt` (required), `moderator` (DID, optional, as on the `community.removal` and `moderation.ban` records community actions write; never used for authorization or attribution).
- No `reason`. A mark is a classification. Admin labels take an optional public reason class; marks take none in this release, to keep the moderator UI to one tap.

### 4.3 Indexing

A new consumer handler and a records table, `community_content_label_records` (repo, rkey → subject URI, value, record CID), on the pattern of `community_comment_removals`:

- **Key check.** A record whose rkey is not derived from its `subject.uri` and `val` is rejected and not indexed. An update that changes `subject` or `val` under an existing rkey is rejected (the `CommunityCommentRemovalRejected` rule). Rewriting a record with only a new CID or `createdAt` changes no decision.
- **Values.** Only `val: nsfw` creates a decision. Any other value is stored in the records table with no decision, so the read paths, which serve every active label value, never see it. A later release can activate a value by back-filling from the table.
- **Lifecycle.** The same states as comment removals: **held** (subject not indexed, or indexed under another community), **applied** (a `moderation_decisions` row, `kind = 'label'`, `value = 'nsfw'`, `scope_kind = 'community'`, `scope_community_did`, `authority_did` = community DID), **demoted** when a comment moves to another community's thread, and **re-applied** when it comes back. Demote and re-apply are logged as system actions, as for removals. A post does not change community, so a post mark is held only until the post is indexed.
- **Deletes** resolve through the records table under the rev gate (`jetstream_record_revs`), as comment removals do.
- **Actorless actions.** A record with no matching local intent is logged with no actor. The `moderation_action_actor_present` CHECK (migration 090) allows that for inherited community removals only, so a migration adds `label` and `retract-label`.
- **Versions.** Each change to the effective decision (apply, retract, demote, re-apply) advances the subject's `community_subject_versions` row once. Holding or discarding a record advances nothing. `getCommunityState` adds the active community marks to the post and comment state.
- **Any community repo.** Records are indexed from any indexed community's repo, hosted here or not, as removals are. Only hosted communities' moderators can write them through Coves (§ 4.4) and handle their appeals (§ 4.7).
- **Erasure and community deletion.** The records table follows `community_post_removal_records`: erasing an author deletes the records on their subjects, and deleting a community deletes its records. `moderation_actions` and `moderation_decisions` are kept, as today.

The served shape does not change: an applied mark joins `contentLabels[].sources` with `scope.kind: community`. Removal still wins: a removed subject shows no content whatever its labels; marking restores nothing and restoring clears no mark. A mark never changes feed eligibility, search or ranking.

### 4.4 Actions and authorization

Two procedures on the community action pipeline (`moderation.CommunityActionService`, MODERATION.md § Community moderation: actions): validation, authorization before any other read, locks, idempotency key, `expectedVersion`, durable intent, `applyWrites` with `swapCommit`, and local completion before the response.

- `social.coves.community.labelContent`. Writes the record.
- `social.coves.community.retractContentLabel`. Deletes the record.

Inputs and outputs follow the existing community procedures (`removePost`, `removeComment`), not the instance ones: `subject` is the AT-URI, `expectedVersion` is the integer from `getCommunityState`, and the output is `{uri, version, actionId?, alreadyApplied}`. `labelContent` also takes `cid`, the version the moderator saw, and `labelValue`. `retractContentLabel` takes no `cid`: an author edit must not block clearing a mark.

Rules:

- The caller needs moderator authority in the subject's community under `communities.RoleAuthorizer`: owner, usable moderator, or an instance admin acting for the community (`adminActing` in the log). The community must be hosted here and not removed.
- Any moderator of the community may retract any mark there.
- `labelValue` is `nsfw` only (`UnsupportedLabel` otherwise).
- Label refusals: a subject not indexed or deleted by its author gets the community resolvers' existing `PostNotFound` / `CommentNotFound`; `cid` not the indexed CID, `ContentChanged`; a subject removed by the community or the instance, `SubjectRemoved` (new). `StateConflict` keeps its meaning of "refetch and retry".
- A post can be marked in the admission states where a moderator can remove it: accepted, pending and pending reacceptance. A rejected post or one with no admission row cannot.
- Retract is allowed on a removed or author-deleted subject, as the instance retract is, so a mark can always be cleared and an appeal granted. The resolvers filter deleted subjects before authorization today, so retract resolves the community from the mark's decision row instead. Retracting with no active mark returns `alreadyApplied`.
- Labelling a subject with an active mark returns `alreadyApplied`.
- The author's self-label and an instance label do not block the action.
- **Rate limits.** A new `LabelLimits` budget in `CommunityActionConfig`, per moderator and per community, counting `label` and `retract-label` actions and open label intents under the existing locking rules. Instance admins acting for a community are exempt, as for removals. Default values set in the plan from the removal budget.

### 4.5 What the viewer may do

`viewer.communityModeration` on post and comment views gains `label` (no active mark) or `retract-label` (a mark is active), the instance token names. `label` is offered only on live, visible subjects in a markable admission state; `retract-label` wherever a mark is active and the view carries the list. `CommunityPostViewerActions` and `CommunityCommentViewerActions` receive neither instance-removal state nor active-mark state today, so both are threaded in; without them `label` would be offered on instance-removed tombstones and placeholders. Instance admins hold community authority in every hosted community (`community_viewer.go`), so they get both lists on every post, as they do for remove today; the clients use the authority choice they already use for remove.

### 4.6 Interaction with the other label sources

| Sources active | Blur | "Labeled by…" lines | Who can clear what |
|---|---|---|---|
| Author self-label | yes | the author | author only |
| Community mark | yes | community moderators | community moderators, and admins acting for the community |
| Instance label (manual or automatic) | yes | Coves moderation | instance admins |
| Any combination | yes | one line per source, author first | each source independently |

- **Classifier (Q6).** Recommended: a community mark does not suppress the automatic instance label. A suppression would be final for that result and CID, so a mark applied before scoring and retracted after it would leave classifier-positive content with no label, the hole NSFW PRD Q2 closed for self-labels by re-scoring on removal. A retraction changes no CID, so nothing would re-score. The cost of not suppressing is a redundant instance label on content moderators already marked.
- **Instance admins** can still apply the instance label on top. Retracting either leaves the other.
- An instance appeal grant does not touch the community mark, and a community grant does not touch the instance label.

### 4.7 Appeals (Q2)

Recommended: the author contests a mark from the community attribution line, and the community's moderators decide.

- **Request.** A new Coves procedure, `social.coves.community.appealContentLabel` (`subject` strongRef, optional `reason`, the same bounds as instance appeals). `createReport` stays the instance appeal path: its upstream lexicon has no field to say which of two active labels is appealed. Third-party atProto clients reach only the instance path, which is acceptable because they cannot show a mark's source either.
- **What can be appealed.** An applied mark in a community hosted here and not removed. A mark from another host's community is refused (`NotAppealable`, new); the "Learn more" dialog for it names the community and says it is moderated on its home instance.
- **Storage.** An `admin_reports` row with reason `appeal`, a new nullable `community_did` column, and `appealed_action_id` naming the community label action. Both appeal unique indexes and the `CreateAppeal` open-appeal check widen to include `community_did` (NULL meaning instance), so an author can appeal the instance label and the community mark independently, in either order. A migration does this.
- **Queue.** A community appeal is listed by `listReports` as its own entry type (`appeal`) with the subject, the appellant and their reason (the author is not a confidential reporter), separate from the subject's report group; the cursor key gains the entry type so one subject can carry both. Appeals stay out of the shared report predicate (`communityReportSQL`), so `dismissReports` and resolution by removal never touch them and they resolve only by grant or deny. A new appeal notifies the community's moderators through the existing `communityReport` batch. No Telegram alert. A community removal of the subject leaves the appeal open, hidden while removed like other reports (`communityVisibleReportSQL`). `listAppeals` and `moderation.denyAppeal` stay instance-only; `denyAppeal` refuses a community appeal with `AppealNotFound`. Admins act through the community queue, where they already hold authority.
- **Grant.** The open community appeal resolves `granted` in whatever transaction deactivates its mark: a local retract completion, sweep or intent reconciliation, or a firehose delete of the record, including one made outside Coves. The resolver is the action's actor, or NULL when there is none.
- **Deny.** `social.coves.community.denyAppeal` (`appealId`, `idempotencyKey`), mirroring `moderation.denyAppeal`. One open appeal per (subject, authority) and one per (subject, CID, authority) ever.
- **Smaller alternative:** no appeal in this release. The "Learn more" dialog for a mark gains a line saying to contact the community's moderators and a link to the community page. This drops chunk 4 and the appeal parts of chunks 5 and 6.

### 4.8 Modlog (Q4)

Instance label entries are withheld from the public `listActions` (Q-LABEL-LOG) because the blur on the post is the public signal. A community mark differs: its record is already public in the community's repo and on the firehose, and Bretton decided in the moderators PRD's Q3 that the community modlog names each moderator.

Recommended: community-scope `label` and `retract-label` entries (and system demote and re-apply entries) appear in the public `listActions`, named and filtered like other community entries. The exclusion stays for instance-scope label actions: the change is from "exclude `label` and `retract-label`" to "exclude them when `scope_kind = 'instance'`", and the `action` filter accepts them only with a `community` filter. A community that also carries instance label history shows only its own entries.

Alternative: withhold them publicly and add a moderator-only query, `social.coves.community.listModActions`. Larger: a new authenticated query with its own cursor.

A record written outside Coves is logged with no actor, as other community records are.

### 4.9 Notifications (Q3)

Fits the approved moderation outcome notifications PRD's one mapping (its § 5.1) and its naming rule (its § 4.5):

| scope | subject | action | reason |
|---|---|---|---|
| community | post/comment | `label`, `nsfw` | `contentLabeled`, `labelScope: community` |
| community | post/comment | `retract-label` | none |
| community | post/comment | community appeal granted or denied | `appealResolved`, `labelScope: community` |

- `contentLabeled` and `appealResolved` gain `labelScope` (`instance` or `community`) and, for community rows, `community`. Existing rows are `instance`.
- A community row names the moderator when the action has an actor (`moderatorDid` in `moderation_detail`), and only the community for an actorless inherited record, exactly as that PRD's § 4.5 does for removals and bans.
- The recipient is the indexed author (`posts.author_did`, `comments.commenter_did`), not the subject URI's repo DID, which for a legacy v1 post is the community.
- Its effect rules apply (its § 4.1): a held mark notifies once when it applies, not when it is held; no row for a superseded change, a demote or re-apply, an inherited record outside the freshness window, or a moderator marking their own content.
- Build after that PRD's backend chunks (Q8), so this is three mapping rows and their call sites.

Manual instance labels still notify nobody (§ 12).

### 4.10 Federation (Q5)

- **Tidepool needs a new consumer.** It does not read records Coves writes in hosted communities today. Delivering marks to Lemmy means subscribing to `social.coves.community.contentLabel` and reading it for hosted communities.
- **Coves-authored content.** Once R5 (instance label → Lemmy `sensitive`) is built, the same delivery can cover a mark: an `Update` of the `Page` or `Note` from the author's persona with `sensitive: true`, and on retraction an `Update` whose `sensitive` comes from the self-label and any other active mark.
- **Content authored on Lemmy** cannot be marked there by anyone but its creator (§ 1). A Coves mark on it stays local: Coves readers see a blur, the home instance does not. Lemmy moderators have no equivalent action.
- **Bridged communities** cannot be marked through Coves (§ 4.4).
- The record's `moderator` field is never sent to Lemmy.
- Decided (Q5): no Tidepool work in this build; it is done independently against the contract in § 7. Until then, marks are local to Coves servers, as instance labels are today.

## 5. Web

On `main` (moderator tools merged at `a456ac2f`):

- Post menu (`PostActionsMenu.svelte`) and comment menu (`CommentActions.svelte`): "Mark NSFW" and "Remove NSFW label" from `viewer.communityModeration`, with the authority choice used for remove. Reuse the instance label call sites, switching the procedure by authority.
- Attribution line: already renders "Labeled by community moderators." Its "Learn more" dialog needs community copy either way (the current appeal strings say "Coves moderators"): Appeal when Q2 is yes, or the contact line and community link of the smaller alternative. A mark from another host's community gets the "moderated on its home instance" copy.
- Report queue (Q2): render the `appeal` entry type with Grant (retract) and Deny.
- Notification rows (Q3): `ModerationOutcomeRow.svelte` words community `contentLabeled` and `appealResolved` rows, naming the moderator when present.
- Modlog (Q4): community label entries.
- Strings in `en.json`.

## 6. Mobile (separate work, Q8)

On `prd/prd_mobile_community_moderators` after its current chunks:

- Post and comment menus: Mark NSFW / Remove NSFW label from `communityModeration`, with the act-as choice.
- Appeal (Q2), report-queue appeal entries (Q2), notification rows (Q3, through the outcome row the notifications PRD adds) and modlog entries (Q4).
- The "Labeled by community moderators." line and its ! sheet already exist (§ 1). The sheet needs community copy and, with Q2, the Appeal button for a community mark. Bretton noted on 2026-12-05 that the ! button may not be an obvious entry point; that is for the mobile work to weigh.
- Old installs keep working: they blur on any `nsfw` content label and ignore the new tokens.

## 7. Contracts and lexicons

- **Tidepool:** `social.coves.community.contentLabel` records in hosted communities' repos, rkey and fields as § 4.2, `val` an open set, delete means retract, only `nsfw` affects `sensitive`. Needs the new consumer in § 4.10.
- **Other AppViews** index the record from the firehose under their own trust in the community's repo, as for removals.
- **Lexicon changes**, held back until both clients ship, then published per LEXICON_PUBLISHING.md:
  - new: `community/contentLabel.json` (record), `community/labelContent.json`, `community/retractContentLabel.json`; with Q2, `community/appealContentLabel.json` and `community/denyAppeal.json`;
  - `moderation/getCommunityState.json`: label state in the post and comment output;
  - `communityModeration` `knownValues` (`label`, `retract-label`) in `community/post/defs.json` and `community/comment/defs.json`;
  - with Q2, `community/listReports.json`: the `appeal` entry type and its fields;
  - with Q3, `notification/defs.json`: `labelScope` on `contentLabeled` and `appealResolved`;
  - with Q4, `moderation/listActions.json`: the description of which label actions are listed. The query stays unauthenticated and the same for every caller, as its contract requires.

## 8. Security and abuse

- Authorization reads only the indexed roster of a hosted community; the subject's community comes from indexed content, never the request.
- A compromised moderator account can mark many posts. The effect is a blur readers can click through, it is logged, every mark can be retracted, and `LabelLimits` bounds it.
- A mark is public in the protocol sense: its record is in the community's repo.
- Hostile records from another host: the key check rejects mismatched records, unknown values create no decision, and the record carries no free text.

## 9. Decisions

Decided by Bretton on 2026-12-05. Each line keeps the question and the option chosen.


- **Q1. Mechanism.** A record in the community repo (§ 4.1 option 1)? Decided as recommended: yes. It keeps the 2026-10-19 "community decisions are records" rule and shows the community, not Coves, as the decision's author to every consumer.
- **Q2. Appeals.** Who handles an appeal of a moderator's mark? Decided as recommended: the community's own moderators, through their report queue, with admins acting through the same queue (§ 4.7). Smaller alternative: no appeal in this release; "Learn more" points the author at the community's moderators.
- **Q3. Notify the author?** Decided as recommended: yes on a mark and on a community appeal outcome, naming the moderator per the notifications PRD's § 4.5; no on a retraction, matching the instance behaviour. Notifying on a retraction is filed as a follow-up in the central backlog (§ 12).
- **Q4. Modlog.** Decided as recommended: community marks in the public community modlog, instance labels still withheld (§ 4.8). Alternative: a moderator-only query.
- **Q5. Federation.** Decided: no Tidepool work in this build. The Tidepool work (§ 4.10) is done independently, on its own schedule; marks reach Lemmy only for Coves-authored content.
- **Q6. Classifier.** Should an active community mark stop the automatic instance label? Decided as recommended: no (§ 4.6): suppression opens a mark-then-retract hole and needs a re-score hook to close it. The cost is a redundant second label.
- **Q7. Comments too?** Decided as recommended: yes, posts and comments together. Instance labels already cover both, and comment images are where Lemmy content most often arrives flagged.
- **Q8. Build order.** Decided: the notifications PRD's backend first, then this backend, then web on `main`. Mobile is separate work, like Tidepool, and is not part of this build.
- **Q9. Mobile "Labeled by…" line.** Not needed: draft 2 asked this from a stale branch. Mobile already has the line and its ! sheet (§ 1).

## 10. Chunks

1. Backend: `community.contentLabel` lexicon, records table, consumer with key check, hold, apply, demote and re-apply, versions, `getCommunityState` label state, erasure and community deletion.
2. Backend: `labelContent` and `retractContentLabel` on the pipeline, `LabelLimits`, viewer tokens, modlog listing (Q4).
3. Backend: notification mapping rows and `labelScope` (Q3).
4. Backend: community appeals (Q2): migration, procedure, queue entry, grant on deactivation, deny, appeal notifications.
5. Web: menus, "Learn more" copy, appeal and queue entry, notification rows, modlog entries.
6. Mobile, separate work (Q8): menus, sheet copy and Appeal for a community mark, notification rows, modlog entries.
7. Live QA on the local stack with real moderator, owner, admin and author accounts: mark, blur on web (Firefox) and the emulator, retract, appeal and both resolutions, firehose copy and replay, a record written directly to a community repo (valid, mismatched key, unknown value), a removed and a deleted subject, a comment moved between communities, admin acting for the community.

This build is chunks 1-5 and 7 (web only in 7). Chunks 1, 2 and 5 deliver marking on web. Chunks 1-2 alone make marks visible to every reader but leave marking API-only.

## 11. Testing

Real infrastructure only, per TEST_ARCHITECTURE.md.

- T2: real accounts through `testkit`; each procedure writes or deletes the record on the community's PDS; views show the community source before the response returns; the firehose copy and a replay change nothing.
- Authorization: non-moderator, removed moderator (right after removal), moderator of another community, instance-banned moderator, bridged or non-hosted community, removed community: all refused.
- Refusals: deleted, unindexed, stale-CID and removed subjects return the § 4.4 codes; retract succeeds on removed and deleted subjects.
- Rate limits: repeated marks exhaust `LabelLimits`; an admin acting for the community is exempt.
- Independence: self-label, mark and instance label in every apply and retract order; removal hides all; restore leaves marks.
- Consumer: held then applied; wrong-community record held; comment moved away (demoted) and back (re-applied); mismatched key and subject change rejected; unknown value stored with no decision and not served; delete retracts through the records table.
- Classifier: a mark does not stop the automatic label (Q6 as recommended).
- Appeals (Q2): instance and community appeals on one subject in both orders, each resolved independently; grant through local retract, sweep and an outside delete each resolve the appeal; non-hosted mark refused.
- Clients: browser tests for menus, attribution and dialog copy; mobile widget tests; live run per chunk 7.

## 12. Recorded, not in scope

- **Manual instance labels notify nobody.** Only automatic ones do. Making admin labels notify is one mapping row in the notifications PRD; raised because community marks would otherwise be the only manual label that notifies.
- **Option 5 label projection** of community marks for third-party labeler-aware apps, unchanged from the moderators PRD.
- **Notifying the author when a mark is retracted** (Q3). Filed in the central backlog on 2026-12-05.
- **Appeals from an author on another Coves server.** `appealContentLabel` takes Coves sessions on the hosting server only. Accepting service auth, as `createReport` does, would let another server's author appeal to the host.
- **A community `nsfw` warning blurring its posts** (NSFW PRD Q7). Until it changes, marking posts one by one is how moderators blur an NSFW community's posts.

## 13. Review record

Draft 1 was reviewed on 2026-12-05 by `/second-opinion` (Claude code-reviewer and comment-analyzer, Codex gpt-6.1-sol, Antigravity gemini-4-neon-high). Draft 2 fixes:

- appeal uniqueness keyed by authority, so instance and community appeals do not block each other (all reviewers);
- a `LabelLimits` budget; draft 1 wrongly said existing limits covered labels;
- the rkey: specified encoding, key check, no subject or value change under a key, deletes through a records table;
- unknown values create no decision, since the read paths serve every active value;
- comment marks follow the full comment-removal lifecycle, with the parent-chain community rule;
- retract allowed on removed and deleted subjects; inputs, outputs and refusal codes aligned with the existing community procedures; markable admission states stated; viewer token inputs and the actorless-action CHECK migration named;
- community appeals kept out of the shared report predicate, with their own queue entry and cursor key; notification recipients read from the index;
- appeals resolved on any deactivation path, restricted to hosted communities, with the schema change stated; admin deny path chosen;
- notifications name the moderator, following the now-approved notifications PRD; appeal outcomes included;
- Q4 and Q6 recommendations changed (public community entries; no classifier suppression) after reviewers showed the draft 1 versions leaked instance label history or opened a mark-then-retract hole;
- Tidepool needs a new consumer; draft 1 said it already read these records;
- the mobile attribution line raised as Q9 instead of added silently; the lexicon list completed; claims about instance reasons, Q1's rationale and chunk delivery corrected.

## Implementation notes

Built by `/prd-loop` on `prd/prd_community_moderator_nsfw` (backend only), 2026-12-05 to 2026-12-06. Not merged to main, not deployed.

### Landed chunks

- 01 Content label records: lexicon, records table, consumer, post and comment mark lifecycle — 0e7f4182
- 02 `community.labelContent` / `retractContentLabel` on the action pipeline, with `LabelLimits` — db95302c
- Merge of origin/main (moderation outcome notifications) — 2fbf1062
- 03 Viewer `label`/`retract-label` tokens and community marks in the public modlog — 2648ac25
- 04 Community appeals: request, queue entry, grant on deactivation including demote, deny — 40d30d93
- 05 Notifications: community `contentLabeled`, community `appealResolved`, `labelScope`, new-appeal `communityReport` groups — ef3847f8

### Deploy and configuration

- **DEPLOY GATE.** This AppView serves `appeal` entries in community `listReports`. The current web queue (`CommunityReportQueue.svelte`) keys entries by subject, so it would show an appeal as a "0 reports" row whose Dismiss can dismiss real reports. A web client that keys entries by entry type and subject, and renders or skips `appeal` entries, must ship before this AppView deploys. Bretton to confirm.
- `LabelLimits` defaults (PRD § 4.4 left them to the plan): 60 marks and retractions per moderator per hour and 300 per community per hour, copied from the removal budget. Configured by `COMMUNITY_LABELS_PER_MODERATOR_PER_HOUR` and `COMMUNITY_LABELS_PER_COMMUNITY_PER_HOUR`. `RecentCommunityLabels` counts only marks made through Coves: local, non-admin-acting `label`/`retract-label` actions plus open non-admin content label intents. Records written outside Coves and the system demote/re-apply of a moved comment's mark do not count. Instance admins acting for a community (`RoleAuthorizer`, `admin_acting`) are exempt. Bretton can change the numbers and the counting choice at review.
- Migrations: 118 `community_content_label_records` (records table with `record_created_at`; relaxes `moderation_action_actor_present` for actorless inherited community label/retract-label; its Down refuses while rows or such actions exist) and 119 `community_label_appeals`. Chunk 05 added no migration. Every `MigrateDownOne` test chain steps 119 → 114 through each migration.
- Lexicons are held back from publishing (`heldBackPaths` in `tests/lexicon_publishing_runbook_test.go`, `docs/LEXICON_PUBLISHING.md`): `community/contentLabel.json`, `community/labelContent.json`, `community/retractContentLabel.json`, `community/appealContentLabel.json`, `community/denyAppeal.json`, and the `appeal` entry change to `community/listReports.json`. Bretton publishes per `docs/LEXICON_PUBLISHING.md` after the web client ships.

### Design facts

- Record key: unpadded lowercase base32 (RFC 4648 `a-z2-7`) of SHA-256 over `<subject AT-URI>#<val>`, 52 characters, the `posts.SubjectRkey` encoding.
- Marks are written and reconciled only through `internal/db/postgres/community_content_label_repo.go`. Lock order: advisory `community-content-label-subject:<uri>`, then the records row `FOR UPDATE`; `RecordContentLabel` reconciles in its transaction and again after commit. No rev column; the rev gate is `jetstream_record_revs` keyed by record AT-URI.
- `record_created_at` is stored on every records row, held or applied, so freshness for notifications is judged by the record's own `createdAt`.
- Only `nsfw` creates a decision. Instance-scope reads (instance viewer tokens, instance retract, `activeInstanceNSFWLabelTx`, the label export, `activeLabels`) filter `scope_kind = 'instance'` and ignore community marks; post and comment views serve every active label decision.
- Comment marks reuse `threadRootCommunity` and the removal reconcile lock order. An applied mark whose comment moves to another community is demoted, so at most one community mark is active per subject, in the community the subject is shown in.
- A retract acts in the community its mark's decision resolved to (`LabelDecisionCommunity`). Viewer tokens read active marks through `active_community_mark_reader.go` (`scope_kind = 'community'`); placeholder views get no `label` token.
- Label intents take the subject author's erasure gate (URI authority, or `posts.author_did` for a legacy `social.coves.community.post`); an erased author's label completes with no action.
- Procedure errors: `UnsupportedLabel` 400, `ContentChanged` 409, `SubjectRemoved` 409, `RateLimitExceeded` 429, `PostNotFound`/`CommentNotFound` for rejected or unindexed subjects. Output `{uri, version, actionId?, alreadyApplied}`.
- Public `listActions` label/retract-label entries never carry `contentSnapshot`; label and retract-label are accepted only with a community filter.
- Notifications go to the indexed author (`posts.author_did`, `comments.commenter_did`) through `notifyModerationOutcomeTx` / `writeModerationNotificationTx` (erasure gate and moderator nameability).
- `getCommunityState` serves only hosted communities; a live or T2 test needs `community.create` plus `hostedCommunitySession`.

### Live checks

All five chunks `live: passed` on the hermetic CI stack (`.ci-out/live` throwaway tests): 01 record written to a community repo (valid, mismatched key, `spoiler`) and its delete, comment mark, comment moved away and back; 02 mark/retract by a moderator and by an admin acting, refusals; 03 tokens before and after, including on a removed marked post and a deleted marked comment, `listActions`; 04 appeal, deny, grant by retract; 05 the author's notifications for a mark and an appeal outcome, the moderators' `communityReport` group for an appeal. Web (PRD chunk 5), mobile (chunk 6), Tidepool, lexicon publishing and live QA (chunk 7) are separate work.

### Pre-existing gaps to file in the backlog

- `community_post_removal_records` erasure sweep misses records on an erased author's legacy posts (the label records sweep was fixed in chunk 01).
- Comment-removal completion lacks the author erasure gate.
- An erased author's label record stays on the community PDS (no repo delete is queued).
- Instance `DenyOpenAppeal` writes `resolved_by` without the moderator erasure gate.
- Removal T0 recovery fixtures depend on literal undecodable CID strings.
- For an account with no seen time, only the newest notification row reads as unread (surfaced in chunk 05's live check).

### Deferred review suggestions (round 1)

Chunk 01:
- Reconcile outcome reporting misreports Demoted-then-Held and the crash-repair replay (log only); give "already applied, unchanged" its own outcome.
- `Discarded` covers stale delete, unknown delete and real held withdrawal; report the withdrawal separately.
- Community deletion does not coordinate with record indexing; a late create can leave an orphan row.
- A subject URI with a handle authority parses; require a DID authority.
- Non-`nsfw` values up to 128 bytes are persisted from any community with no cap.
- Each post upsert runs a second unbounded recursive thread CTE beside the removal one.
- The repo type doc overstates the subject lock (descendants rely on the post-commit reconcile).
- Migration 118 comment describes intent matching the chunk does not have; reference should read 087-090.
- `getCommunityState.json` `labels` is always served but not `required`.
- `inTransaction` and the per-key loop return errors without context.
- `"%w: …: %v"` hides the cause; use two `%w`.
- `"held"`, `"applied"`, `'nsfw'` literals should be constants.
- `ApplyHeldForPost`/`ApplyHeldForComment` share one body and also demote; the name is inaccurate.
- The keyed-field-change `Rejected` branch is unreachable through the consumer and untested; prefer an exported sentinel.
- An empty rev bypasses the rev gate on direct calls.
- `applyContentLabel` takes over an existing community nsfw decision unconditionally.
- Test gaps: re-apply `reverses_action_id`, deleting a demoted record, B17 apply order, DID-prefix erasure match.
- Doc nits in `RecordContentLabel`/`DeleteContentLabel` docs, MODERATION.md migration order and `origin` wording, `community_repo.go` list.
- Style: undocumented outcome constants, 9-parameter insert, `_ = rows.Close()`, empty `ErrNoRows` case, reused `removalKey` type.

Chunk 02:
- A mark still held at completion logs the actor's `label` with no decision; a later re-apply logs a second inherited `label`.
- "Index behind repo" `StateConflict` is not logged.
- Retract pre-read checks record presence but not that the record CID matches the indexed CID.
- A same-key retry of an unexpired label intent rewrites without re-checking the subject.
- `writeOutcomeUnknown` can leave a label intent open indefinitely; comment removal has an expiry fallback.
- Shared write/reconcile error texts still say "role records".
- `InvalidRequest` message names removal fields, not `cid`/`labelValue`.
- `retractContentLabel.json` output and `StateConflict` descriptions copied from labelContent.
- MODERATION.md wording on actorless inherited actions, the intro list, and bare procedure names.
- Comment accuracy in the resolver, `RecentCommunityLabels`, `RecordContentLabel`/`DeleteContentLabel` godocs, `contentLabelActor`.
- Version compared before the not-found rule gives `StateConflict` instead of `CommentNotFound` in a race.
- Returned outcome says Applied/Retracted/Discarded when no index change happened (logging only).
- A decode error on an open intent's body aborts indexing of the firehose record.
- `openContentLabelIntent` concatenates an `ops` SQL fragment (literals only today).
- `admin_acting` is set by a second UPDATE; the returned `Action` has `AdminActing == false`.
- Intent dispatch derives from target collection parsing in two packages; decide by `intent.Action`.
- Test gaps: retract-label limits, `NOT admin_acting` exclusion, "index behind repo", negative firehose match, empty `cid`.
- Go nits: `CheckCommunityRetractLabel` always nil, compound boolean, `"delete"` literal, unwrapped `chainErr`, typed strings.

Chunk 03:
- Write down the one-active-community-mark invariant next to `ActiveCommunityMarks` and in MODERATION.md.
- `getLikes` makes two mark batch reads; sharing one reader is optional.
- `markActive` reads an unregistered subject as unmarked; fail closed instead.
- No test asserts a viewer without authority makes no mark read.
- Moderated tombstone branch derives `RemovedByInstance` instead of passing `true`.
- Stale or loose comments (tombstone doc, "per request", instance-scope wording, "B6:" prefix, MODERATION.md:172).
- Error wrap stutters in `community_viewer.go`; `ActiveCommunityMarks` declared on two interfaces.
- `addPageSubjects` dedupe is O(n²); use a set.
- `context.Canceled` mark read failures are logged at ERROR.

Chunk 04:
- Grant runs even when the deactivation UPDATE matched no row, and `applyContentLabel`'s upsert does not refuse an active decision (not reachable; stronger fix needs approval).
- `appealContentLabel` has no per-DID rate limiter.
- `LEXICON_PUBLISHING.md` step 6 still publishes `listReports.json` unconditionally; reason wording should name the deploy-order risk.
- No lexicon test fixtures for `appealContentLabel` or `denyAppeal`.
- The service reads the appeal before authorizing, leaking appeal ID existence (403 vs 400).
- An `appeal` entry with a nil `Appeal` is sent as a `report` with count 0.
- `ErrCommunityAuthorityUnavailable` 503 cause is not logged; a cancelled request becomes 503.
- Intake accepts an appeal on a subject the queue already hides, blocking re-appeal.
- `activeCommunityNSFWMarkTx` picks the lowest community DID if two marks are active.
- `grantOpenCommunityAppealsTx` takes the intent time as `now`, so `resolved_at` can precede a later appeal.
- Deny reads `time.Now()` directly; `CreatedAt` is always overwritten by `RETURNING`.
- A NUL byte in `reason` or `idempotencyKey` returns 500, not 400.
- A subject listed as both report and appeal duplicates hydration URIs.
- `appealContentLabel.json` lists `AuthRequired` but not `AuthenticationRequired`.
- Stale text in MODERATION.md appeals and queue bullets and in `CommunityQueueEntry`, `CreateCommunityAppeal`, `DenyCommunityAppealRequest` comments.
- Instance grant does not filter `community_did IS NULL` (safe because action IDs are disjoint).

Chunk 05:
- `contentLabelSubjectCommunity` reads `commenter_did` in a second statement; a concurrent erasure fails the reconcile instead of reading unresolved.
- An appeal on a hidden subject still bumps the moderators' group.
- `reportCount` counts the recipient's own appeal while the alive predicate excludes it.
- Stale or incomplete comments and docs (reason texts, field comments, NOTIFICATIONS.md gate list and appealResolved bullet, `labelScope` description, design choice 2 undocumented).
- Document that re-application after a moved-subject grant does not notify.
- The "community, else instance" rule appears in four places; `isLabelOutcomeReason`/`isLabelOutcome` duplicate.
- `writeModerationNotificationTx` does not validate `LabelScope`.
- `inheritedChangeStale` (pre-existing) treats a future-dated record `createdAt` as fresh; clamp to index time.
- Go style nits (parameter counts, undocumented `LabelScope*` constants, `_ = rows.Close()`, literals, combined error check, long doc lines).
- Test nits: "held 6 days, applied 2 days later" row not literal, no community row without a moderator in `TestLabelScopeRead_ServedFields`, unreachable T0 "superseded" case.
