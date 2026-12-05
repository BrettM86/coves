# PRD: Moderation outcome notifications

Status: draft, 2026-12-05. Open questions in § 9 need Bretton's answers before the build.

## 1. Problem

A user is not told when a community bans them or when a community moderator removes their post or comment. They find out by trying to post, or by opening the post and seeing the "removed by the community" notice (web chunk 04). The ban's free-text reason is stored ("Shown to the banned account", per the `social.coves.moderation.ban` lexicon) but nothing shows it.

Notifications for moderation already exist, but each one was added on its own path:

| Reason | Written by | Keyed on |
|---|---|---|
| `contentLabeled` | `AutoLabelContent`, explicit call to `WriteModerationNotification` | `moderation_actions.id` |
| `appealResolved` | `retractContentLabel`, `DenyOpenAppeal`, explicit calls | `admin_reports.id` |
| `communityInvitation` | invitation repo, its own `FanoutCommunityInvitation` + `ApplyTx` | record key (none) |
| `communityReport` | `adminReportRepo.Create`, its own group upsert | (recipient, community) group |

Every ban, unban, removal and restore, at instance or community scope, local or indexed from the firehose, already lands in one table, `moderation_actions`. Five functions insert into it today:

- `moderationTransaction.InsertAction` (`moderation_repo.go`): instance remove, restore, label, retract, account ban.
- `insertCommunityPostAction` (`community_post_action_repo.go`): community post remove and restore.
- `insertCommentRemovalAction` (`community_comment_removal_repo.go`): community comment remove and restore.
- `insertCommunityBanAction` (`community_ban_action_repo.go`): community ban (`remove` on an `account` subject) and unban (`restore`).
- `insertCommunityRoleAction` (`community_action_repo.go`): role grants, removals, transfers.

So the hook for "tell the affected user" exists in one place in the data model, but not in the code.

## 2. Goal

1. Tell an account when a community bans it, changes its ban, or unbans it, with the community, the reason the moderator wrote, and the expiry.
2. Tell an author when a community moderator removes or restores their post or comment, with the reason code and the free-text reason.
3. Route every moderation outcome notification, new and existing, through one writer driven by the moderation action log, so the next moderation reason is a mapping entry, not a new write path.
4. Show the new rows on web (on top of `prd/prd_web_community_moderators`) and mobile.

## 3. Non-goals

- Push or email delivery. Notifications stay in-app and polled ([NOTIFICATIONS.md](NOTIFICATIONS.md)).
- Telling a reporter that their report was acted on.
- Appeals of community bans or removals (PRD_COMMUNITY_MODERATORS § Non-goals).
- A notification when a timed ban lapses on its own. Expiry writes no action row, and the user can post again without being told.
- Moving `communityInvitation` and `communityReport` onto the action log. They are not outcomes of an action on the recipient: an invitation is an offer to the recipient, and a report group is a queue count for moderators. They keep their writers but share the recipient rules and the reason registry (§ 5.1).

## 4. New reasons

All four are moderation-outcome reasons: no `author` (actor), no `record`, keyed on `event_id` = `moderation_actions.id`, written in the transaction that inserts the action, not turnable off with `putPreferences`, and gated by the existing moderation recipient rules (no `users` row, erased, aggregator, trusted-bridge PDS, instance-restricted).

| Reason | Fires on | Recipient | `subject` | Extra view fields |
|---|---|---|---|---|
| `communityBanned` | community ban created, or an existing ban's reason or expiry changed | the banned account | `at://<community DID>` (as `communityReport`) | `community`, `banReason`, `banExpiresAt` |
| `communityUnbanned` | community unban (ban record deleted) | the unbanned account | `at://<community DID>` | `community` |
| `contentRemoved` | community-scope remove of a post or comment; instance-scope remove if Q1 says so | the author | the post or comment; `rootPost` for a comment | `community`, `removalScope` (`community` or `instance`), `removalCode`, `removalReason` |
| `contentRestored` | the matching restore | the author | as above | `community`, `removalScope` |

Rules:

- **No self-notification.** When the acting moderator is the recipient (a moderator removing their own post), nothing is written. Inherited actions have no actor and always notify.
- **Inherited actions notify.** A ban or removal indexed from the community's repo (origin `inherited`, e.g. a moderator acting from another app) affects the user just as much.
- **Snapshot, not live.** `banReason`, `banExpiresAt`, `removalCode` and `removalReason` are copied into the row when it is written, so a later unban or edit does not rewrite history. They are the moderator's words to this user and go only to this user.
- **The author sees their own removed content.** Today a reference with status `removedByModerator` carries no title or excerpt, even to its author ([NOTIFICATIONS.md § Moderated accounts and communities](NOTIFICATIONS.md#moderated-accounts-and-communities)). A `contentRemoved` or `contentRestored` row's `subject` is exempt for its recipient, who is the author: it carries its title or excerpt and its `status`. This matches the author's view of their own removed post on their profile. Other reasons keep the current rule.
- **Withheld reasons.** A removal coded `doxing` or `illegal-content` gets a row with the code and no free-text reason or excerpt, so the notification never re-displays the content that was removed for being harmful. (Q5.)
- **Restores do not delete the earlier row.** The removal row stays, and the restore adds a new unread row. Rows age out under normal retention.
- **Visibility.** A ban row reads hidden once the community is deleted, as `communityInvitation` does. A removal row follows the existing reference rules for the subject, with the author exemption above.

## 5. Architecture

### 5.1 One registry of reasons

`internal/core/notifications/notification.go` gains a reason family table that replaces the ad hoc `IsModerationOutcome` check:

```go
type ReasonKind int // Activity (reply, mention, upvote), ModerationOutcome, ModeratorDuty (invitation, report)

var reasonKinds = map[Reason]ReasonKind{...}
```

Preferences, the lexicon contract test, and the list view builder switch on the kind, not on hard-coded reason lists. `putPreferences` refuses any non-Activity reason.

### 5.2 One mapping from action to notification

A pure function in `internal/core/notifications`:

```go
// FanoutModerationAction returns the outcome notification an action row
// produces, or none.
func FanoutModerationAction(action ModerationActionFacts) (*ModerationOutcomeIntent, bool)
```

`ModerationActionFacts` is the action row plus what the snapshot needs (subject author, ban reason and expiry, removal code and reason, root post). The mapping is a table on (scope, subject kind, action, label value):

| scope | subject | action | reason |
|---|---|---|---|
| instance | post/comment | `label` (automatic, `nsfw`) | `contentLabeled` |
| community | account | `remove` | `communityBanned` |
| community | account | `restore` | `communityUnbanned` |
| community | post/comment | `remove` / `restore` | `contentRemoved` / `contentRestored` |
| instance | post/comment | `remove` / `restore` | `contentRemoved` / `contentRestored` (Q1) |
| anything else | | | none |

`appealResolved` is the one moderation outcome not caused by an action on the subject (a denial writes no action). It keeps its event key (`admin_reports.id`) and goes through the same writer with an explicit intent.

### 5.3 One writer, called from one place

- `internal/db/postgres`: the five `INSERT INTO moderation_actions` sites become one `insertModerationActionTx(ctx, tx, row)` that inserts the row, builds the facts, calls `FanoutModerationAction`, and writes the result with `writeModerationNotificationTx` (generalized from today's function: it already does the erasure gate, recipient rules and `(reason, event_id)` dedup). A failed notification write fails the action, as today.
- `AutoLabelContent` stops calling `WriteModerationNotification` itself; the label action's insert produces the row. `ModerationNotification` and `Transaction.WriteModerationNotification` remain only for `appealResolved`.
- Role actions go through the same insert and map to nothing for now, so adding "you were made a moderator" later is a table entry.

Callers that log a ban or removal in a transaction not at READ COMMITTED would fail the erasure gate check. The build verifies each of the five sites' isolation first.

### 5.4 Storage

One migration (115) on `notifications`:

- `moderation_detail jsonb NULL`: the snapshot fields (`banReason`, `banExpiresAt`, `removalCode`, `removalReason`, `removalScope`, `communityDid`). One column instead of five, since only moderation-outcome rows use it. `appeal_outcome` stays where it is.
- The existing unique index `uq_notifications_moderation_event` on `(reason, event_id)` already covers dedup.

Free text is bounded by the lexicons (ban `reason`, removal `reason`); the writer truncates at the lexicon's grapheme limit rather than trusting a firehose record.

### 5.5 Lexicon

`social.coves.notification.listNotifications` `notificationView` gains `banReason`, `banExpiresAt`, `removalScope`, `removalCode`, `removalReason`, and the four reason strings join `knownValues`. `TestNotificationListLexicon_Contract` covers the field names. Lexicon release per [LEXICON_PUBLISHING.md](LEXICON_PUBLISHING.md).

## 6. Web

Built on `prd/prd_web_community_moderators`, which does not yet contain main's NSFW notification rows (`ModerationOutcomeRow.svelte`, merged 2afc255e). Step one is merging main into the integration branch.

- `rows.ts` parses the four new reasons into one `moderationOutcome` row family with `contentLabeled` and `appealResolved`, and `ModerationOutcomeRow.svelte` renders all six from one sentence table:
  - "c/name banned you until Jan 5." / "c/name banned you." then the reason as a quote.
  - "c/name unbanned you."
  - "A moderator of c/name removed your post "Title"." then code label and reason.
  - "c/name restored your post "Title"."
  - Instance-scope removals say "Coves admins" instead of the community (Q1).
- A ban row links to the community; a removal row links to the post or comment, where chunk 04's notice already shows.
- Strings in `en.json`; no hard-coded copy.

## 7. Mobile

Mobile parses only `postReply`, `commentReply`, `mention` and `upvote` today (`lib/models/notification.dart`) and drops everything else, including the existing NSFW rows.

- Add one `ModerationOutcome` model and row widget covering `contentLabeled`, `appealResolved` and the four new reasons, using the same sentence table as web.
- `communityInvitation` and `communityReport` stay unrendered on mobile, since mobile has no moderator tools yet (Q6).

## 8. Testing

- Backend, test-first: the mapping table as a pure unit test; one integration test per insert site proving the row is written in the action's transaction, that a replay writes nothing, that self-actions and gated recipients write nothing, and that an inherited firehose ban and removal notify. A characterization test pins today's `contentLabeled` and `appealResolved` output before the refactor moves them.
- Read side: list and unread count agree for the new reasons, the author exemption shows title and excerpt, `doxing`/`illegal-content` withhold text.
- Web: `rows.test.ts` parse cases and a browser test per sentence. Mobile: model parsing and widget tests.
- Live: on the local stack, ban and unban a real local account, remove and restore its post and comment from the web mod tools, and see each notification on web (Firefox) and on the emulator.

## 9. Open questions for Bretton

- **Q1. Instance admin removals.** Should an author also be told when a Coves admin (not a community moderator) removes or restores their content? Recommended: yes, same reasons with `removalScope: instance`; instance account bans stay out, since the account is locked out.
- **Q2. Show the moderator's free-text reason?** Recommended: yes. The lexicons already say it is shown to the author and the banned account.
- **Q3. Name the moderator?** The community modlog names the acting moderator. Recommended: the notification names only the community, because it goes straight to the person most likely to retaliate, and inherited actions have no moderator to name anyway.
- **Q4. Restores and unbans.** Recommended: notify both.
- **Q5. Withheld codes.** Recommended: `doxing` and `illegal-content` removals notify with the code only, no reason text or excerpt.
- **Q6. Mobile scope.** Recommended: mobile renders all six moderation-outcome reasons (picking up the NSFW ones it never had), but not invitations or report groups.
- **Q7. Build order.** Recommended: backend first as its own branch off coves main, then web on the moderators integration branch, then mobile. The web and mobile chunks only need the lexicon fields, so they can start against a local backend running the branch.

## 10. Chunks

1. Backend: characterization tests for `contentLabeled`/`appealResolved`, then `insertModerationActionTx` and the reason registry, moving the label path onto it with no behavior change.
2. Backend: migration 115, the four new reasons, snapshot fields, author exemption, lexicon.
3. Web: merge main into the moderators branch; one moderation-outcome row family with the six reasons.
4. Mobile: moderation-outcome model and row.
5. Live QA across the stack, then `/second-opinion` per branch and Bretton's OK to merge.
