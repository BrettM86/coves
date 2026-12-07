# PRD: Moderation outcome notifications

Status: approved 2026-12-06. Bretton answered § 9: Q3 yes (name the moderator), the rest as recommended. This build covers backend and web; mobile is a separate thread.

## 1. Problem

A user is not told when a community bans them or when a community moderator removes their post or comment. They find out by trying to post, or by opening the post and seeing the "removed by the community" notice (web chunk 04 of `prd/prd_web_community_moderators`). The ban's free-text reason is stored but shown nowhere.

Two moderation outcome reasons already exist, `contentLabeled` and `appealResolved` (migration 107, [NOTIFICATIONS.md § Moderation outcomes](NOTIFICATIONS.md#moderation-outcomes)). They share one writer, `writeModerationNotificationTx` in `internal/db/postgres/moderation_outcome_notification.go`, which applies the erasure gate, the recipient rules and `(reason, event_id)` dedup. Each caller decides on its own whether to call it:

- `contentLabeled`: the shared label mutation (`label.go`) when the label is automatic.
- `appealResolved` `granted`: `retractContentLabel`, one row per appeal it resolves.
- `appealResolved` `denied`: `DenyOpenAppeal` in `admin_report_repo.go`.

Every ban, unban, removal and restore is logged in `moderation_actions`, from five insert functions: `InsertAction` (instance actions), `insertCommunityPostAction`, `insertCommentRemovalAction`, `insertCommunityBanAction` and `insertCommunityRoleAction`. The log alone cannot drive notifications, because it also holds rows that are not news to the affected user:

- superseded commits that `completeBanIntent` and `applyLocalCommentRemoval` log without changing current state;
- comment removals logged while held, then logged again when applied;
- actorless `subject-moved` retract/apply pairs when a comment moves between communities;
- the community-scope echo of an instance comment removal, which the outbox writes as a community removal record and the consumer indexes back as an inherited `apply-removal`;
- first-time indexing or a cursor rewind of a community repo, which logs every historic ban and removal with `created_at = now()`.

And the action row does not carry what the user needs to see: ban actions store a fixed `moderator-discretion` reason, removal actions store a mapped reason token, and the free text exists only in the record the caller is applying.

## 2. Goal

1. Tell an account when a community bans it, changes its ban's reason or expiry, or unbans it, with the community, the moderator's reason and the expiry.
2. Tell an author when a community moderator removes their post or comment, or lifts that removal, with the reason code and the moderator's reason.
3. All moderation outcome notifications, the two existing ones and the four new ones, go through one mapping and one writer. A new outcome is one mapping case plus one call site.
4. Show the rows on web. Mobile follows in a separate piece of work against the same contract.

## 3. Non-goals

- Push or email delivery.
- Telling a reporter their report was acted on.
- Appeals of community bans or removals.
- A notification when a timed ban lapses on its own (no action is logged).
- A notification when an edited post fails automatic re-acceptance (`AcceptanceEngine.remove`). That removal is the system's, logs no action, and is out of scope.
- Role notifications ("you were made a moderator", "you were removed as moderator"). Recorded as a possible follow-up, not built.
- Moving `communityInvitation` or `communityReport` onto the new mapping. They are not outcomes of an action on the recipient, and they keep their own writers.
- A general reason registry. `IsModerationOutcome` is extended to the six reasons and stays the one check that list, preferences and visibility use.

## 4. New reasons

Shared by all six moderation outcome reasons: no `record`; no `author` except the acting moderator on the four new reasons (§ 4.5); `event_id` is the action's `moderation_actions.id` (or the appeal ID for `appealResolved`); written in the transaction that applies the outcome; not turnable off with `putPreferences`; gated by the existing moderation recipient rules (no `users` row, erased, aggregator, trusted-bridge PDS, restricted by this instance).

| Reason | Fires on | Recipient | `subject` | Extra view fields |
|---|---|---|---|---|
| `communityBanned` | a community ban created, or its reason or expiry changed | the banned account | none on the wire (stored as `at://<community DID>`) | `community`, `banReason`, `banExpiresAt` |
| `communityUnbanned` | a community unban | the unbanned account | none on the wire (stored as `at://<community DID>`) | `community` |
| `contentRemoved` | a community removal of a post or comment; an instance removal if Q1 is yes | the author | the post or comment, `rootPost` for a comment | `community`, `removalScope` (`community` or `instance`), `removalCode`, `removalReason` |
| `contentRestored` | that removal lifted | the author | as above | `community`, `removalScope` |

### 4.1 When an action notifies

Only an effective change to the user's current state notifies. The caller that applies the change decides this, because only it knows; the mapping receives the result as a fact.

- **Current, not superseded.** A ban or removal commit that `completeBanIntent` or the comment completion logs as superseded writes nothing.
- **Applied, not held.** A comment removal notifies when it takes effect, not when it is logged as held. Its later application (`reconcileTx`) writes the one row.
- **Not a system move.** `subject-moved` actions write nothing.
- **Not an echo.** A community comment removal whose record this instance's outbox wrote for an instance removal writes nothing; the instance action is the one outcome (Q1 decides whether that notifies). This is the comment equivalent of the post path's existing `instanceOutboxWroteRemoval` check.
- **Content changes only.** A firehose re-index of a ban with the same reason and expiry but a new CID does not notify again. A ban update notifies only when reason or expiry differ.
- **Fresh.** An inherited ban or removal notifies only when its record's `createdAt` is within the 7-day freshness window of index time and after `notification_activation`, matching [NOTIFICATIONS.md § Time gates](NOTIFICATIONS.md#time-gates). A ban whose `expiresAt` has already passed writes nothing.
- **Not self.** No row when the acting moderator is the recipient. A restore first logged actorless by the firehose and attributed later (`attributeCommunityPostAction`, `attributeOrInsertRetraction`) deletes its row at attribution time if the attributed actor is the recipient.
- **Inherited actions notify** otherwise. A ban or removal made from another app reaches the user the same way.

### 4.2 Snapshot

`banReason`, `banExpiresAt`, `removalCode` and `removalReason` are copied into the row from the record the caller is applying, never re-read from the index (the index may already hold a later change). Free text is cut to the lexicon's limits, both `maxGraphemes` and the UTF-8 byte `maxLength`, and NUL bytes are stripped first (as the post removal path already does), so a hostile firehose record cannot fail the ban or removal transaction. An instance action's admin-only `private_note` never goes into a notification; `removalReason` comes only from the community record's `reason` or an instance action's public `reason`. A later unban or edit does not rewrite an earlier row.

Ban and removal records are public records on the community's PDS, so the reason is not secret. What the notification adds is delivery: it puts the reason in front of the one user it is about.

### 4.3 Visibility of the author's own removed content

Today a removed reference carries no title or excerpt, even to its author, and a post removed before it was ever public reads hidden, which hides the whole row and lets retention delete it after 7 days ([NOTIFICATIONS.md § Deleted and removed content](NOTIFICATIONS.md#deleted-and-removed-content)).

For `contentRemoved` and `contentRestored` only, the subject is visible to its recipient, who is the author, whatever its public state:

- the shared visibility predicate (`notificationVisibility`, used by list and unread count) and the retention sweep's "hidden reference" test exempt these two reasons' subject when the recipient authored it;
- hydration loads the subject with the recipient as viewer, the existing self-view pattern;
- the subject carries its `status` and its title or excerpt.

Exceptions, which keep the current rules:

- an author delete wins: the subject reads `deleted`, no text;
- **withheld content.** While the subject has any active removal coded doxing or illegal content (community codes `doxing` / `illegal-content`, instance reasons `#reasonDoxing` / `#reasonIllegalContent`), every row about it, from any reason and any earlier event, carries no title, excerpt, thumbnail, thumbnail alt text or `removalReason`. The check is live, so a later withheld removal also strips an earlier ordinary row. This keeps the notification from re-displaying content removed for being harmful;
- a comment whose root post has an active instance removal reads the root's status, as today.
- **instance removals.** Instance-removed content is hidden from everyone, its author included ([MODERATION.md](MODERATION.md), `postNotHiddenSQL`). The exemption does not override that: while the subject has an active instance removal, an instance-scope row (Q1) and any community-scope row about it show the status and no title or excerpt.

### 4.4 Restore wording

Community and instance removals are independent: lifting one leaves the other in force. So a restore row says the community (or the admins) lifted its removal, not that the content is back. The row's `subject.status` shows whether it is visible now.

### 4.5 Naming the moderator (Q3)

A community-scope row names the moderator who acted, when this instance knows who that was: the action's `actor_did`, set for local actions and for firehose actions attributed to a local intent. An inherited action with no actor names only the community. The record's own `moderator` field is not trusted for this, since consumers do not verify it today. An instance-scope row (Q1) says "Coves admins" and never names the admin.

The moderator is stored as `moderatorDid` in `moderation_detail`, not in `actor_did`, so that:

- the block rules, which hide a row when either party blocks the other, do not hide a ban or removal from the person it is about;
- the moderator's account erasure does not delete the recipient's row. Erasure instead removes `moderatorDid` from the affected rows' `moderation_detail` in the same transaction that deletes their notifications, and the row then reads "a moderator of c/name".

The view serves the moderator as `moderator` (a profile view, hydrated in the page batch). A moderator with no `users` row at read time is omitted.

## 5. Architecture

### 5.1 One mapping

A pure function in `internal/core/notifications`:

```go
// ModerationOutcomeFor returns the outcome notification an applied
// moderation change produces, or false.
func ModerationOutcomeFor(change ModerationChange) (ModerationOutcome, bool)
```

`ModerationChange` is what the caller knows at apply time: the action ID, scope, subject kind and URI, action, automatic-label flag, actor DID, the effect facts from § 4.1 (current, applied, subject-moved, outbox echo, content changed, record `createdAt`), and the snapshot fields from § 4.2. The author is the subject URI's repo DID, except for a legacy `social.coves.community.post`, whose URI is the community's repo; there the caller passes the `posts.author_did` it already holds (as the label path does today), without taking new locks.

| scope | subject | action | reason |
|---|---|---|---|
| instance | post/comment | `label`, automatic, `nsfw` | `contentLabeled` |
| community | account | `remove` | `communityBanned` |
| community | account | `restore` | `communityUnbanned` |
| community | post | `remove` / `restore` | `contentRemoved` / `contentRestored` |
| community | comment | `apply-removal` / `retract-removal` | `contentRemoved` / `contentRestored` |
| instance | post/comment | `remove` / `restore` | `contentRemoved` / `contentRestored` (Q1) |
| anything else (roles, instance community removals, account bans, admin labels) | | | none |

`appealResolved` keeps its explicit intent (a denial logs no action) and goes through the same writer.

### 5.2 One writer, called after each apply

The five inserts stay as they are; they have different columns and side effects. After each insert whose change is effective, the caller calls one function:

```go
notifyModerationOutcomeTx(ctx, tx, gates, change)
```

It runs `ModerationOutcomeFor`, then the existing `writeModerationNotificationTx` logic (erasure gate, recipient rules, `(reason, event_id)` dedup, `clock_timestamp()` sort). The label path's direct call is replaced by it, so `contentLabeled` and the new reasons share one path.

`gates` holds the instance authority DID and the bridge-host checker, which today only `ModerationRepository` and the admin report repo carry. The build wires them, as required constructor arguments with no empty default, into `CommunityActionTransaction`, `CommunityBanRepository`, the comment removal repo, the admission repo and the firehose completion paths (`completeBanIntentFromEvent` builds a bare transaction today). An empty value would silently turn off the bridge and restriction gates.

### 5.3 Locks

All five sites run at READ COMMITTED, and the writer only tries the shared erasure lock, so it cannot block on erasure. Fact gathering must not add locks: snapshot fields come from the record in hand, the author from the URI, and freshness from the record's `createdAt`. The build must not call `ReadIndexedPost` or `ReadIndexedComment` (which take `FOR SHARE`) from these paths, since erasure locks content before deleting removal rows.

### 5.4 Storage

Migration 115 (check against open backend branches first):

- `notifications.moderation_detail jsonb NULL` for the snapshot fields.
- Update every constraint migration 107 added: `notifications_reason_check` (four new reasons), `notifications_check` (row shapes: no record or actor for all six), `notifications_root_post_present` (ban rows have none), `notifications_event_id_present` (all six), and `notifications_subject_cid_present` (content reasons carry the subject CID at the time of the action; ban rows on `at://<community DID>` have none).
- The existing unique index on `(reason, event_id)` covers dedup.

### 5.5 Lexicon

- `social.coves.notification.defs`: the four reasons join `knownValues`; `notificationView` gains `banReason`, `banExpiresAt`, `removalScope`, `removalCode`, `removalReason`, `moderator`; widen the descriptions of `community` (now also on these reasons) and of `preview` / `excerpt` (present to the author on a removal row despite a status). `TestNotificationListLexicon_Contract` covers field names.
- `social.coves.community.removal`: its `reason` description says comment reasons are not shown. Coves now stores and shows them to the author, so update the text.
- Removal codes from other hosts are free-form. Clients show a generic label for an unknown code.
- Release per [LEXICON_PUBLISHING.md](LEXICON_PUBLISHING.md).

## 6. Web

Built on frontend main, which now holds both the moderator tools (merged a456ac2f) and the NSFW notification rows (`ModerationOutcomeRow.svelte`, 2afc255e).

- `rows.ts` parses the four new reasons into the same moderation-outcome family as `contentLabeled` and `appealResolved`, and `ModerationOutcomeRow.svelte` renders all six from one sentence table:
  - "c/name banned you until Jan 5." or "c/name banned you.", then the reason quoted.
  - "c/name unbanned you."
  - "@mod of c/name removed your post "Title".", or "A moderator of c/name …" when no moderator is named, then the code label and reason. Bans and lifts name the moderator the same way.
  - "c/name lifted its removal of your post "Title"."
  - Instance rows say "Coves admins" in place of the community (Q1).
- A ban row links to the community; a removal row links to the content, where chunk 04's notice already shows.
- Strings in `en.json`.

## 7. Mobile

Out of this build (Bretton 2026-12-06); recorded for the follow-up. Mobile parses only `postReply`, `commentReply`, `mention` and `upvote` (`lib/models/notification.dart`) and drops the rest, including the NSFW rows. Add one moderation-outcome model and row widget for all six reasons, with web's sentence table. Invitations and report groups stay unrendered (Q6).

## 8. Testing

- Unit: the mapping table, including every "writes nothing" case in § 4.1.
- Integration, per call site: the row is written in the apply transaction and fails with it; a replay writes nothing; superseded, held, subject-moved, outbox-echo, stale inherited, expired, CID-only re-index and self cases write nothing; a held comment removal that later applies writes one row; firehose-first self-restore deletes its row at attribution; missing gates fail construction.
- Characterization first: pin today's `contentLabeled` and `appealResolved` rows before the label path moves to the shared call.
- Read side: list and unread count agree; a removed never-public post's row is listed to its author and survives the retention sweep; withheld codes strip text from every row about the subject, including an earlier one; an author delete wins.
- Web: `rows.test.ts` parse cases and a browser test per sentence. Mobile: model and widget tests.
- Live: on the local stack, ban, change, unban a real local account; remove and restore its post and comment from the web mod tools; see each row on web (Firefox) and the emulator.

## 9. Open questions for Bretton

- **Q1. Instance admin removals.** Tell the author when a Coves admin removes or restores their content? Recommended: yes, `removalScope: instance`, shown as "Coves admins". Instance account bans stay out (the account is locked out).
- **Q2. Show the moderator's free-text reason?** Recommended: yes, ban reasons and removal reasons (posts and comments). This means updating the removal lexicon's "not shown for comments" text.
- **Q3. Name the moderator?** **Decided: yes** (§ 4.5).
- **Q4. Notify on unban and on a lifted removal?** Recommended: yes, with the "lifted its removal" wording.
- **Q5. Withheld content.** Recommended: while a doxing or illegal-content removal is active, rows about that content show the code only, no text, including older rows.
- **Q6. Mobile scope.** Recommended: mobile renders all six moderation outcome reasons (gaining the NSFW ones it never had), not invitations or report groups.
- **Q7. Build order.** Recommended: backend branch off coves main first, then web on the moderators integration branch, then mobile.

## 10. Chunks

1. Backend: characterization tests for `contentLabeled` and `appealResolved`; `ModerationOutcomeFor`, `notifyModerationOutcomeTx` and gate wiring; move the label path onto it with no behavior change.
2. Backend: migration 115, the four reasons, the § 4.1 effect facts at each call site, snapshot fields, lexicon.
3. Backend: read side, the author visibility exemption, withheld stripping, retention.
4. Web: the six-reason row family, on frontend main.
5. Live QA across the stack, full `/second-opinion` per branch, Bretton's OK to merge.

Proposed later, not in this build: role notifications (§ 3).

## Implementation notes

Backend built on branch `prd/prd_moderation_notifications` (2026-12-06).

### Chunks

- 01 One moderation outcome mapping and writer — 20b460ab
- 02 Storage, moderator naming and community ban notifications — 95e45a34
- 03 Read side for content removal rows — fd91ba2b
- 04 Community post removals and instance removals — 78107d13
- 05 Community comment removals — afd31406

### Decisions made during the build

- Q-02a: an unban of a ban whose `expiresAt` already passed writes no row.
- Q-02b: inherited unbans and restores arrive as record deletes with no `createdAt`; the firehose event time (`time_us`) drives the 7-day freshness and `notification_activation` checks.
- Q-02c: a ban row whose community is deleted reads hidden, as `communityInvitation` does, and the 7-day hidden-reference sweep removes it.
- Q-03a: when a firehose-first restore is attributed to another moderator, the attribution transaction sets `moderation_detail.moderatorDid` on the existing row; attribution to the recipient deletes the row.
- Q-03b: instance-scope removal rows still serve `community`; clients choose the "Coves admins" wording.
- A restore row names the moderator who performed the restore, not the moderator of the lifted removal. It carries the lifted removal's code and reason.
- Instance-scope rows carry the instance action's public reason token as both `removalCode` and `removalReason`, never the private note. Clients render instance `removalReason` as a reason-token label, not free text.
- Removals of unindexed posts or posts in another community notify nobody.
- A rewrite of an already-active post or comment removal (new record CID, same subject, removal still active) writes nothing (§ 4.1, effective changes only).

### Notes for maintainers and clients

- `moderation_detail`: ban rows carry `moderatorDid`, `banReason`, `banExpiresAt` (the community is the subject). Content rows carry `communityDid`, `removalScope`, `removalCode`, `removalReason`, and `moderatorDid` for community scope only. It is read per page in `listModerationDetails`, not as a main-list column.
- Migrations: 116 rewrites the notification constraints for all four reasons and adds a partial index on `moderation_detail->>'moderatorDid'`; 117 adds community comment removal `createdAt` and `outbox_echo`, with a backfill.
- Gates: `notifications.NewModerationOutcomeGates(authorityDID, bridgeHosts)` is built once in cmd/server (`buildModerationOutcomeGates()`) and passed to each repository that writes rows: moderation, admin report, community action, community ban, admission, community comment removal. Constructors panic on zero gates.
- Writer: `notifyModerationOutcomeTx(ctx, tx, gates, change)` runs inside the apply transaction and does no SQL when the change maps to nothing. Author is `ModerationChange.AuthorDID` when set, else the subject URI's repo DID; a legacy `social.coves.community.post` URI with no `AuthorDID` maps to nobody.
- Read side: a removed post's author still sees its row (author exemption, including never-public posts), and the retention sweep keeps it. While a hidden removal code is active (`moderation.HiddenCommunityRemovalCodes()` plus the instance hidden reasons), every row about that subject is served without title, excerpt, thumbnail, alt or `removalReason`, including older rows. Labels are not stripped.
- New reasons must be served by the list and the unread count before anything writes them; `list_service.go` drops unknown reasons while the unread count still counts them.

### Deferred findings (open)

- Chunk 02: concurrent erasure of two accounts that named each other as moderator can deadlock in the `moderatorDid` scrub. Postgres aborts one; it is retryable.
- Chunk 03: `listNotificationCommunities`' "not indexed" error prints the subject URI instead of the community DID.
- Chunk 04: an external restore arriving acceptance-first after a recovered-but-never-effective removal can write a spurious `contentRestored`.
- Chunk 05: migration 117's backfill misses pre-117 echo rows whose outbox write lost its response; an admin restore of such a comment can send a duplicate community `contentRestored`. Fix: a second backfill match on the write fingerprint minus `createdAt`.
- The automatic NSFW label path was not live-checked (the hermetic classifier is unreachable); T1 tests cover it.

### Still to do outside this branch

- Bretton publishes the notification and removal lexicon changes per docs/LEXICON_PUBLISHING.md.
- Web rows in coves-frontend.
- Mobile, in a separate thread.
