# Notifications

Formerly `docs/PRD_NOTIFICATIONS.md` and `docs/NOTIFICATIONS_IMPLEMENTATION.md`. Code comments cite this file by section heading and tests cite decision Q4, so keep both stable.

The AppView tells a user when someone replies to their post or comment, mentions them, or upvotes their post or comment. Delivery is in-app only: no push, no email, and clients poll. Fan-out is `internal/core/notifications`, the tables are migrations 053 to 055, and the API is `social.coves.notification.*`: `listNotifications`, `getUnreadCount`, `updateSeen`, `getPreferences` and `putPreferences`. Every endpoint is behind `RequireAuth`, and the recipient is always the caller. Web and mobile rules are in [plans/NOTIFICATIONS_CLIENTS.md](plans/NOTIFICATIONS_CLIENTS.md).

Notifications are AppView-local derived state, as in Bluesky. A user reading through another AppView sees none, and nothing before activation is backfilled.

## Reasons

- `postReply`: a top-level comment, to the root post's author.
- `commentReply`: a reply to a comment, to the parent comment's author. When that author also wrote the post, they get `commentReply` only.
- `mention`: a user `#mention` facet in a comment or postv2 post, to each mentioned user, on create and when an edit adds the mention.
- `upvote`: one group per post or comment, to its author. Downvotes never notify.
- `communityInvitation`: an invitation to moderate or own a community ([COMMUNITIES.md § Invitations and ownership transfer](COMMUNITIES.md#invitations-and-ownership-transfer)), to the invitee. The author is the inviter, `community` names the community, and there is no `rootPost`, `subject` or `record`. The row is written in the invitation's transaction with `subject_uri` `at://<community DID>`. The invitee gets nothing when it has no `users` row or is an aggregator, or when either party blocks the other; the invitation is still created. When the inviter or the invitee is erased, nothing is created ([COMMUNITIES.md § Account erasure](COMMUNITIES.md#account-erasure)). The trusted-bridge-PDS exclusion does not apply to this reason. The row stays after the invitation is accepted, declined, replaced or lapses, and reads hidden once the community is deleted. It is not one of the reasons `putPreferences` can turn off.
- `communityReport`: one group per hosted community, to each usable member of its roster, announcing open reports in its moderator queue ([§ Community report groups](#community-report-groups)). `community` names the community and `reportCount` counts its open reports; there is no `author`, `rootPost`, `subject` or `record`, and nothing names the reporter. It is not one of the reasons `putPreferences` can turn off.

- `contentLabeled`: the instance automatically labelled the recipient's post or comment `nsfw` ([§ Moderation outcomes](#moderation-outcomes)), to its author. `subject` is the labelled post or comment and `rootPost` the thread post for a comment; there is no `author` or `record`.
- `appealResolved`: an admin decided the recipient's appeal of an instance `nsfw` label (automatic or admin-applied) ([§ Moderation outcomes](#moderation-outcomes)), to the appellant. `appealOutcome` is `granted` (the label was retracted) or `denied`; `subject` and `rootPost` are as for `contentLabeled`.
- `communityBanned`: a community banned the recipient, or changed the reason or expiry of their ban ([§ Moderation outcomes](#moderation-outcomes)), to the banned account. `community` names the community, `banReason` and `banExpiresAt` are the ban's reason and expiry as of the change, and `moderator` is the moderator who acted, when the ban was made on this instance and the moderator has a `users` row. There is no `author`, `rootPost`, `subject` or `record`.
- `communityUnbanned`: a community lifted the recipient's ban, to the unbanned account. `community` and `moderator` are as for `communityBanned`; there is no ban reason or expiry.
- `contentRemoved`: a community or the instance removed the recipient's post or comment, to its author. `subject` is the post or comment, with the CID stored on the row, and `rootPost` the thread post for a comment; there is no `author` or `record`. `community` is the subject's community at the time of the action, for both scopes, when it is still indexed. `removalScope` is `community` or `instance`, `removalCode` the removal code (free-form, since another host's community can mint its own) and `removalReason` the moderator's explanation, all as stored. `moderator` is the moderator who acted, on a community-scope row only, when the moderator has a `users` row; an instance-scope row never names one. The author reads the subject's text on this row despite its removal status ([§ Deleted and removed content](#deleted-and-removed-content)).
- `contentRestored`: a community or the instance lifted a removal of the recipient's post or comment, to its author. Fields are as for `contentRemoved`. `subject.status` is the subject's current state, so a post still removed at the other scope keeps that scope's status.

The writers are in [§ Moderation outcomes](#moderation-outcomes).

`reason` is an open set on the wire.

## Recipients

A postv2 URI's repo DID is its author, and so is a comment's. Legacy `social.coves.community.post` events are no longer consumed, but legacy rows remain, so a reply or upvote on a legacy post takes the author from `posts.author_did`. If that row is missing, the event notifies nobody, mentions included. Mentions are fanned out only from comments and postv2 posts, and only when the thread root is a post.

One record notifies each recipient at most once. The reply recipient never also gets a mention from that record, after edits and re-creates too. The rule keys on who the reply recipient is, not on whether their reply row exists, so a reply row lost to retention or a lifted block does not reopen the mention. Mentions of the author or of a community DID are dropped.

Nobody is notified of their own action, which covers the author's automatic upvote on every create. A recipient gets nothing when they have no `users` row, are erased, are an aggregator, or are hosted on a trusted bridge PDS, or when either party blocks the other at write time. A block created later hides existing rows at read time but does not undo a bump. An erased actor notifies nobody. Community blocks suppress nothing. Community bans, instance account bans, PDS account-status restrictions and community removals are in § Moderated accounts and communities.

## Activity time

`sort_at` is the AppView's index time and drives both ordering and unread. Bluesky uses `least(createdAt, indexedAt)`; Coves does not, because it indexes late as a matter of course (dead-letter redrives, lagging external PDSes, Jetstream cursor rewinds), and under Bluesky's rule a late reply would arrive already read. A record's `createdAt` never affects ordering, so a future-dated record cannot pin itself to the top. `record_created_at` is for display only.

Writes stamp `sort_at` with `clock_timestamp()`, not the transaction-start `now()`, so time spent waiting on locks does not make a row look older than a `seen_at` set meanwhile. An `updateSeen` landing between the insert and the commit still marks the row read without it being shown. That window is milliseconds and is accepted.

## Time gates

The migration writes one `notification_activation` row at deploy time. A record whose `createdAt` is before it never notifies, which keeps redrives and first-time indexing of older activity quiet. A missing row is an error (`ErrNotificationActivationMissing`), never "no cutoff". There is no feature flag.

The freshness gate drops a record whose `createdAt` is more than 7 days before index time, bounding cursor rewinds and first-time indexing of an old repo. Exactly 7 days still notifies.

A mention added by an edit is fresh when the edit's Jetstream event time is within 7 days of index time; with no event time, freshness passes. Activation still uses the stored `createdAt`, so editing a record created before launch never notifies. An active re-create uses the pre-update `created_at` and stores it as `record_created_at`.

Inherited community bans and unbans (no local intent) use their own clock: a ban create or update uses the ban record's `createdAt`, and an unban, a record delete with no record, uses the firehose event's `time_us` (Q-02b), for both the activation and the 7-day check. A delete with no event time notifies nothing. Bans and unbans made on this instance (local completion, firehose-first completion, the expired-intent sweep) skip both checks, so a completion reconciled days later still notifies. Inherited community post and comment removals and restores follow the same rule: a removal uses the removal record's `createdAt` (unparsable means no notification), and a restore, the removal record's delete, uses the event's `time_us`. A comment removal's `createdAt` is stored on its `community_comment_removals` row as `record_created_at` (migration 117), and a held removal applied later is judged by that stored time against the application's index time; a row stored before migration 117 has none and never notifies.

A `createdAt` that is not RFC 3339 parses as now and passes both gates. This is a known backlog issue. The consumers clamp a future `createdAt` to now.

## Mentions

Edits diff the new facets against the stored ones, and only newly added DIDs notify. Removing a mention retracts nothing. `richtext.MentionedDIDs` stops at the facet parse bound and returns the dropped count, which the `Fanout*` callers log.

A record holds at most `MaxMentionsPerRecord` (10) mention rows, in total, across its create, every edit, re-create and resurrection (decided 2026-09-29). The budget is 10 minus the record's existing mention rows, read inside the writing transaction; recipients who already hold a row are skipped, and the rest are cut in facet order. Rows kept on a deleted record still count when it comes back. A slot freed by retention or erasure can be used again, so re-adding a mention after retention pruned its row notifies again.

## Upvote groups

There is one row per (recipient, subject), with no actor or record. Counts and names are derived at read time from live `votes` rows, so they cannot drift.

Q4: a qualifying upvote is a live `up` vote whose voter is not the recipient, not erased, not an aggregator, and not blocked either way. A voter on a trusted bridge PDS counts. `qualifyingUpvoteSQL` in `notification_repo.go` defines it for `upvoteCount`, `recentUpvoters`, the alive rule and emptiness. `FanoutVoteCreate` applies the same Q4 rules in Go before a bump, so a Q4 change must update both.

A voter bumps a group only with their first upvote on that subject, ever (decided 2026-09-29). Removing and re-adding an upvote does not bump again, and a group deleted when the voter un-voted is not recreated by the re-vote. An earlier downvote does not count. `EarlierUpvoteExists` checks for any other `up` vote by the voter on the subject, live or soft-deleted. Hard deletes of votes reopen the first bump: erasure, as expected, and `cmd/reindex-votes`, after which every voter could bump again.

A bump raises `sort_at` with `GREATEST`, never lowers it, and marks the group unread. `root_post_uri` is written on insert only, so a comment resurrected under a different root repoints its group through `ReplaceUpvoteGroupRootTx`. A vote on a comment whose stored root is not a post never bumps.

Every other committed change to a subject's vote set asks to delete the group if it is empty. `upvoteGroupAliveSQL` is the one alive rule: a qualifying native upvote exists, or the item's bridged total is above 0. DeleteIfEmpty, both statements of the empty-group sweep and the read predicate use it. The list aggregate uses `qualifyingUpvoteSQL` plus `bridgedUpvoteTotalSQL`, and `SweepHiddenReferenceNotifications` skips the alive rule. The caller of DeleteIfEmpty must hold the subject's posts or comments row lock. At READ COMMITTED a DELETE that waits on a concurrent bump evaluates its subquery against its original snapshot and would delete a group whose new upvote is live.

`recentUpvoters` lists up to 3 native voters by `votes.indexed_at` descending, ties by higher vote ID, not by the vote's `createdAt`. A voter who re-votes is named first, but the group does not move.

## Community report groups

There is one `communityReport` row per (recipient, community), with `subject_uri` `at://<community DID>` and no actor, record or root post (migration 093, unique index `uq_notifications_community_report_group`). "The community's queue" is its community-visible open reports (`communityVisibleReportSQL`): open, reason not `csam` or `illegal`, the community hosted here and resolved from the indexed content (a comment's parent chain, never its declared root), the subject not deleted and not removed by the community.

Bump: `adminReportRepo.Create` resolves, in the report's own transaction, the community whose queue the new report is in. When there is one and the instance has not removed it, the candidates are its effective roster (owner and moderators, `EffectiveRoster` over hosted role rows) minus suspended accounts (an in-force instance ban or a takendown or suspended restriction under the configured instance, `accountRestrictedSQL`, the role authorizer's definition). `FanoutCommunityReport` drops the reporter and applies the recipient exclusions (no `users` row, erased, aggregator, trusted-bridge PDS); blocks do not apply, since the reporter is not an actor on the row. Each surviving recipient's group is upserted with `sort_at` raised by `GREATEST` to `clock_timestamp()`, which makes it unread again. A failed bump fails the report.

Count: `reportCount` is the queue's community-visible open report count at read time, counting reports, not subjects, and including the recipient's own reports.

Clear: nothing deletes the row when the queue empties. `communityReportGroupAliveSQL` is the read rule for the list and the unread count: the community is hosted and not removed by the instance, the recipient still holds a role on its roster and is not suspended, and the queue holds at least one community-visible open report the recipient did not file. A dismissal, a resolution or the subject's deletion that empties the queue hides the group; a later report bumps the same row again.

## Moderation outcomes

`contentLabeled` and `appealResolved` (migration 107) have a `subject_uri`, a `subject_cid`, an optional `root_post_uri` (a comment's thread post) and no record or actor. `subject_cid` is the CID the label or appeal was at, and the list serves it as `subject.cid` in place of the subject's current CID; `rootPost` is served live, as for other reasons. `event_id` is the moderation event: the label's `moderation_actions.id` for `contentLabeled`, the appeal's `admin_reports.id` in decimal for `appealResolved`. They deduplicate on `(reason, event_id)` (unique index `uq_notifications_moderation_event`), not on the record key, so a replayed event writes nothing, while label, grant, edit, label, grant on one post writes two of each. `appeal_outcome` is `granted` or `denied` on `appealResolved` and NULL otherwise.

Each row is written in the transaction of the outcome it reports, never after commit, so a failed write fails the outcome:

- `contentLabeled`: the automatic label (`AutoLabelContent`) when it applies, to the subject's author (`posts.author_did` for a legacy post). An admin `labelContent`, an unchanged label or a replayed result writes nothing.
- `appealResolved` `granted`: `retractContentLabel`, one row per appeal `ResolveGrantedAppeals` resolves. A retraction with no open appeal writes nothing.
- `appealResolved` `denied`: `DenyOpenAppeal`, in one transaction with the appeal's resolution. A replayed denial resolves nothing and writes nothing.

`notifications.ModerationOutcomeFor` is the mapping from a committed moderation change (`ModerationChange`) to the notification it produces, if any. Three kinds of change map to one: a community ban change (below), a content removal or restore (below), and the instance's automatic `nsfw` label on a post or comment, which maps to `contentLabeled` with the label's action ID as `event_id`. The recipient is the change's `AuthorDID` (the indexed author) when set, else the subject URI's repo DID; a legacy `social.coves.community.post` without `AuthorDID` maps to none, since its URI repo is the community. `notifyModerationOutcomeTx` is the one writer: it runs the mapping and writes through `writeModerationNotificationTx`, which the appeal paths also call directly with their explicit `appealResolved` rows. Both take the `ModerationOutcomeGates` value (instance authority DID and trusted-bridge host checker), built once by `NewModerationOutcomeGates`, which refuses an empty DID or a nil checker; the moderation, admin report, community action, community ban and admission repositories panic on zero gates.

`writeModerationNotificationTx` applies the recipient exclusions: no `users` row, erased, an aggregator, a trusted-bridge PDS, or an account restricted under the configured instance (`accountRestrictedSQL`). A gated recipient gets no row and the outcome still commits. These transactions already hold locks erasure can wait on (content and report rows for labels and appeals; the ban intent row, the ban record's rev gate and the ban-subject advisory lock for bans), so the erasure gate is a non-blocking `pg_try_advisory_xact_lock_shared` on the recipient's erasure key: when an erasure holds it, the recipient is treated as erased. The moderator DID of a ban, removal or restore row gets the same non-waiting gate plus a `deleted_accounts` check; when the lock is not acquired or the moderator is erased, `moderatorDid` is left out and the row is still written. A `contentLabeled` or `appealResolved` row is written for a subject deleted before the outcome, and listed with `subject.status` `deleted` like other reasons; a ban row whose community is deleted reads hidden ([§ Read-time visibility](#read-time-visibility)). None of the six reasons (`contentLabeled`, `appealResolved`, `communityBanned`, `communityUnbanned`, `contentRemoved`, `contentRestored`) can be turned off with `putPreferences`.

Community ban rows (`communityBanned`, `communityUnbanned`, migration 116) have `subject_uri` `at://<community DID>`, no `subject_cid`, no `root_post_uri`, and no record or actor. `event_id` is the ban's `moderation_actions.id`. `moderation_detail` (jsonb) holds `moderatorDid` (the action's `actor_did`, never the record's `moderator` field, and absent for an inherited ban), `banReason` and `banExpiresAt`; the unban row holds `moderatorDid` only. Migration 116 rewrites 107's constraints once for six moderation reasons (the two ban reasons, `contentLabeled`, `appealResolved`, and the later `contentRemoved`, `contentRestored`): ban rows take the ban shape; content rows need `subject_cid`, and `contentRemoved`/`contentRestored` on a comment need `root_post_uri`; all six need `event_id` and have no actor or record. `moderation_detail` is NULL for `contentLabeled` and `appealResolved`.

Every ban entry point calls `notifyModerationOutcomeTx` after `insertCommunityBanAction`, in the same transaction, so a failed write fails the ban change:

- local completion (`completeBanIntent` through `CompleteIntent`): ban, reason edit, expiry edit, unban;
- firehose-first completion (`completeBanIntentFromEvent` from `ApplyBanRecordEvent`), whose bare transaction gets the gates value from `CommunityBanRepository`; a failure leaves the rev gate unclaimed so the event redelivers;
- inherited bans (`ApplyBanRecordEvent` with no open intent): create, update and delete;
- the expired-open-intent sweep, which completes through `CompleteIntent`.

The mapping (`communityBanOutcomeFor`) gives `communityBanned` for a ban or a change of its reason or expiry and `communityUnbanned` for an unban of an indexed ban, to the banned account, with the community as subject. It gives nothing for a superseded commit, a re-index that changes only the record CID, a ban whose `expiresAt` is at or before index time, an unban of a ban whose `expiresAt` had already passed (Q-02a), a moderator banning themself, or an inherited change that fails the time gates ([§ Time gates](#time-gates)). Whether reason or expiry changed is read from the ban row the change replaces; no indexed post or comment is read. The ban reason is snapshotted from the record in hand, NUL characters stripped, cut to 2000 graphemes and 20000 UTF-8 bytes without splitting a grapheme. The recipient exclusions above apply, so a gated recipient gets no row and the ban still commits. Blocks between the moderator and the recipient do not hide a ban row, since the moderator is not its actor.

Content removal rows (`contentRemoved`, `contentRestored`) are written by `contentRemovalOutcomeFor` through `notifyModerationOutcomeTx`, in the transaction of the state change, so a failed write fails the action or the firehose event. `event_id` is the remove or restore action's `moderation_actions.id`. The changes that notify:

- a community moderator's removal or restore of an admitted `social.coves.community.postv2` post: local completion (`completePostIntent`, through `notifyPostIntentOutcome`), firehose-first completion (`ApplyRemovalRecord`, or for a restore `completeRestoreByAcceptanceTx` from the commit's acceptance), and the expired-intent sweep. A completion notifies only when it changed the decision: a removal that moved the admission into `removed`, a restore that moved it out (into `accepted`, or `pending_reacceptance` when the author's edit was indexed while it was removed). One superseded by a newer change, or finding the decision already in place (such as a second removal changing a removed post's code), writes nothing. A removal recovered at its guard rev after its commit's acceptance delete was indexed is refused as older and notifies nobody; when the commit's removal record then reaches the index and moves the admission into `removed` (`applyIndexedRemovalTx`), it notifies for the moderator's logged action;
- inherited community post removals and restores (no local intent) from the firehose consumer: `ApplyRemovalRecord` and `ApplyRemovalRecordDelete` (`notifyInheritedPostOutcomeTx`). Only a `postv2` post indexed in the removing community notifies (an unlocked read of `posts`), since the consumer applies any indexed community's record about any URI: a record about another community's post, another collection, or a post not yet indexed writes nothing, and its removal still applies. A restore notifies only when it lifted a removal in effect: the admission was `removed` and the delete moved it out, or the same commit's acceptance, indexed first, did. A delete stale under the watermark, or of a record whose removal never took effect, writes nothing;
- a community moderator's removal or restore of a comment (`social.coves.community.removal` records, [MODERATION.md § Community comment removals](MODERATION.md#community-comment-removals)): local completion (`applyLocalCommentRemoval`, `retractLocalCommentRemoval`), firehose-first completion (`completeCommentRemoveIntentFromEvent` from `RecordRemoval`, `completeCommentRestoreIntentFromEvent` from `DeleteRemoval`), and the expired-intent sweep. Only a first application notifies; a superseded completion, a replay, and a rewrite of a removal already applied write nothing. A removal whose comment's thread does not resolve to the community logs its action as held (`ModerationChange.Held`), which maps to no row; when the comment or its root arrives later, the application notifies as inherited (below). A restore notifies only when it retracts an applied removal;
- inherited community comment removals and restores (no local intent): `RecordRemoval` applies a removal through `reconcileTx`, now or when the comment or its thread root is indexed later (`ApplyHeldForComment`, `ApplyHeldForRoot`), and `DeleteRemoval` retracts an applied one. A record from a repo other than the community of the comment's thread root applies nothing and writes nothing. A re-application after the comment moved back to the community, and the demotion when it moved away, write nothing (`ModerationChange.SubjectMoved`). Deleting a held removal writes nothing;
- an instance admin's `removeContent` or `restoreContent` of a post or comment, after `SetRemovalDecision`.

The recipient is the subject's author: the indexed author when the change carries one (the instance paths do, which covers a legacy post), else the subject URI's repo DID. A legacy post without an indexed author notifies nobody, never its community. A change with no subject CID maps to no row, since the row requires one. An actor removing or restoring their own content notifies nobody, and the recipient exclusions above apply.

`moderation_detail` holds `communityDid` (the subject's community), `removalScope` (`community` or `instance`), `removalCode`, `removalReason` and, on community scope only, `moderatorDid`. The reason is snapshotted with NUL characters stripped, cut to 1000 graphemes and 10000 UTF-8 bytes without splitting a grapheme. A community removal takes code and reason from the removal record in hand; a restore row snapshots the lifted removal's code and reason, and its `moderatorDid` is the moderator who performed the restore. An instance row stores the action's public reason token (such as `social.coves.moderation.defs#reasonSpam`) as both `removalCode` and `removalReason`; the admin's private note is never stored. An instance restore names the subject by the CID the removal observed when the subject is no longer indexed.

An inherited change has no actor, so its row has no `moderatorDid`. It notifies only when it passes the time gates ([§ Time gates](#time-gates)). A firehose rewrite of a removal the admission (for a comment, the applied `community_comment_removals` row) already holds writes nothing, and neither does a removal record written or deleted by the instance removal outbox (the instance action already notified). For a comment, `RecordRemoval` judges the record an outbox echo (`instanceOutboxWroteCommentRemoval`) when it has no moderator key and either its CID is the one `moderation_community_record_writes` owns or, once a write started, its subject CID, code, empty reason and `createdAt` match the last write; the judgement is stored as `outbox_echo` on the removal row, so its later application and the delete that lifts it write no community row, and the instance row is the only one. Migration 117 sets `outbox_echo` on rows indexed before it whose record CID the outbox row of their subject owns; it cannot apply the fingerprint test, since those rows have no `createdAt`.

A restore seen on the firehose before its local intent completes is first logged and notified as inherited. When the intent later attributes that action (`attributeRestoreNotificationTx`; for a post at the commit's acceptance, for a comment at the restore's completion), the row is deleted if the intent's actor is its recipient, else `moderatorDid` is set to the actor unless the actor's account is erased or its erasure gate is held. A stale inherited restore wrote no row, and attribution writes none.

## Bridged upvote totals

Decided 2026-10-02 and 2026-10-03. The bridged-vote poller stores each native item's Lemmy upvote total (via Tidepool) in `bridged_upvote_count`. Totals have no voters, so they add to `upvoteCount` and never appear in `recentUpvoters`. A group with only bridged upvotes has a count and no names. Coves treats bridged and native votes as disjoint and does not deduplicate.

- A group bumps only when a poll finds the total above the item's high-water mark, `GREATEST(bridged_upvote_peak, bridged_upvote_count)`, once per new high. 5, 3, 5, 4, 5 notifies nothing; 6 then notifies once.
- Migration 053 backfilled the peak from the stored totals, so totals present at launch notify nobody.
- Activation, freshness and `asOf` age do not apply. An increase observed after launch bumps even on old content.
- Recipient gates and the deleted or removed gate apply. Self, erased-actor and block rules have no actor to check.
- A decrease asks to delete the group if empty.
- A spurious spike raises the peak for good. After a group is deleted at zero, a climb back only to the old peak recreates nothing.

Only the poller writes groups from totals, in `BridgedVotesRepository.ApplyAggregate`: one READ COMMITTED transaction that locks the item row, applies the guarded aggregate update and raises the peak, then applies the group change. A stale `asOf` changes nothing, and a failed notification write rolls back the aggregate. The poller only visits items inside its lookback (90 days by default). The Jetstream `bridgedStats` path is not hooked, because it carries totals only for bridge-PDS authors, who are never notified.

The gate is the whole poller configuration, not a host. `cmd/server` builds the repository with `WithBridgedUpvoteTotals()` when `TRUSTED_BRIDGE_PDS_HOSTS` is non-empty or `HOSTED_COMMUNITY_VOTE_BRIDGE_HOST` is set, and both settings are read at boot. `HOSTED_COMMUNITY_VOTE_BRIDGE_HOST` names one bridge (scheme and host only, the same rule as a `TRUSTED_BRIDGE_PDS_HOSTS` entry) that the poller asks for totals on public, visible posts and comments in communities this instance hosts. Hosted subjects are a separate sweep share with their own budget and rotation, are dialled only at that host, and apply through the same `ApplyAggregate`. While either setting is set, every stored total counts, including one from a bridge since removed, which stays counted and frozen because the poller no longer dials it. There is no provenance column. With both settings empty, totals are not counted and do not keep groups alive, so the hourly sweep deletes bridged-only groups permanently; turning the gate back on does not restore them. A compromised trusted bridge, or a compromised hosted-community vote host for hosted subjects, can bump once per poll by reporting a rising total, capped by `bridgedvotes.MaxBridgedCount`.

## Deleted and removed content

Decided 2026-10-01, extended to admin removals 2026-10-06. Notifications about deleted or removed content stay as placeholders, and that content gets no new notifications.

- An author delete keeps every row, including on a zero-row soft delete.
- The API returns a `status` on the reference (`rootPost`, `subject` or `record`), never placeholder text: `deleted`, `removedByModerator` or `removedByServerAdmin`. A reference with a status carries no title, community, preview, excerpt, labels, thumbnail or, on `rootPost`, author, createdAt or stats; its CID is the record's current one.
- Any active instance-scope admin removal gives `removedByServerAdmin`, even alongside a community removal. Community removals alone give `removedByModerator`. An author's delete wins over both. Label decisions change nothing.
- A comment whose root post has an active admin removal reads the root's status, so a reply's text never shows inside a removed thread. A live reply under an author-deleted or community-withdrawn root keeps its own excerpt.
- Placeholder rows are visible rows: they are listed, count as unread, and follow retention. Blocks and preferences still hide them.
- An upvote group on a deleted or removed item keeps its count and never bumps again.
- Restoring a removal does not backfill notifications for activity during it.
- Account erasure deletes rows outright. It is a privacy deletion, not a placeholder.

A `contentRemoved` or `contentRestored` row is the exception to "no text with a status", for its recipient only when they wrote the subject:

- The subject reads its removal status (`removedByModerator` or `removedByServerAdmin`), never hidden, even for a post removed before it was ever public. A post neither removed nor admitted (pending, awaiting re-acceptance, rejected, missing its admission row, or CID-mismatched) reads live; it carries only the text the author's own post view serves.
- A community-removed subject carries its title or excerpt and, for a post, its thumbnail and `thumbnailAlt`. Labels are served only while the subject is live.
- The author's delete wins: the subject reads `deleted` with no text, even when a removal is still active.
- A subject with an active instance removal carries no text, including when a community removal is also active.
- A comment whose root post has an active instance removal reads the root's status on `rootPost`, and the comment carries no excerpt.
- Another user's row about the same subject (a reply, a mention) still reads its removal status with no text.

Withheld content carries no text on any row. A post or comment is withheld while it has an active removal coded `doxing` or `illegal-content` at community scope (a post's admission in its own community `removed` with that `decision_code`, or an applied `community_comment_removals` row with that `code`), or an active instance removal whose action reason is `#reasonDoxing` or `#reasonIllegalContent`. Every row of any reason and any recipient that names it as `subject`, `record` or `rootPost` loses that position's title, preview or excerpt, thumbnail and `thumbnailAlt`, and a row whose subject is withheld loses `removalReason`. The check is live: lifting the withheld removal while an ordinary removal stays active serves the earlier ordinary row's `removalReason` and the author's text again.

A post shows a placeholder only if it was publicly visible at the moment it was deleted or removed. Columns cannot tell that afterwards, so the withdrawing transaction records it in `notification_public_post_withdrawals` (migration 055, postv2 only, no foreign key):

- `authorDelete` is written in the tombstone transaction by `RecordPostAuthorDeleteWithdrawalTx`, after the soft delete, when the post passes `admittedPostsPredicate` for the anonymous viewer. A post soft-deleted only by `compensateAuthorDelete` gets no marker and stays hidden.
- `communityWithdrawal` is written by `compareAndSwapWithWithdrawal` in `admission_repo.go`, inside the admission transaction of `ApplyAcceptanceDelete` and `ApplyRemoval`. It locks the admission row, decides whether the post was public and undeleted just before the write, and upserts the marker with the event's rev. A removal commit is an acceptance delete plus a removal put at one rev, applied in either order, so a non-public `ApplyRemoval` keeps a marker with the same rev and deletes any other. A marker failure rolls back the admission write. This is the one write notifications make into another domain.
- An admin removal does not stop either marker.
- Lifting a removal needs no marker change. The read rule requires `status = 'removed'`, so a stale marker is ignored.

Legacy posts never get markers, so a deleted or removed legacy post is hidden, not a placeholder. Nearly all of them are aggregator posts.

A post that was never public (pending, rejected, awaiting re-acceptance, missing its admission row, or CID-mismatched) still gets rows written; they stay hidden until the post is accepted and then appear with their original `sort_at`, possibly already read. Deleted or removed while in that state, the post stays hidden, except on its author's own `contentRemoved` or `contentRestored` row, which is never hidden.

## Moderated accounts and communities

The rules are in [MODERATION.md](MODERATION.md) (§ Account bans, § Account status restrictions, § Community removal) and [POSTS.md](POSTS.md) § 4.1 for community bans. Their effect on notifications:

- A comment or vote that the consumer records hidden at index time (`hide_reason` `community_ban` or `account_ban`) notifies no one, as if the AppView had refused the write. A comment still pending its ban check fans out, and its rows stay hidden until it is classified; a pending vote that comes out unhidden is counted and fanned out then.
- A comment create, edit or active re-create by an account whose instance ban is in force, or whose PDS-confirmed takendown or suspended status is stored, sends no reply or mention notifications. The status records no hide marker, so nothing is undone when it ends, and nothing is backfilled either. Votes by a status-restricted account still count and enter upvote groups.
- The write gate (`ReferenceStates`) withdraws a comment recorded `account_ban` as `removedByServerAdmin` and one recorded `community_ban` as `removedByModerator` (or `removedByServerAdmin` under an instance removal or a removed community), also after the ban ends. It withdraws a post in a community under an active instance removal, and a comment whose parent chain reaches one, as `removedByServerAdmin`. So a reply to a ban-hidden comment, or a mention added later by editing one, notifies nobody. A ban or status restriction on the author of a referenced post or comment does not block fan-out; the read rule below covers it.
- At read time, content by an account whose instance ban is in force or whose status restriction is stored (`accountRestrictedSQL`) reads `removedByServerAdmin` and turns live again when the restriction ends. Content in a community under an active instance removal (a comment by the community its parent chain reaches) reads `removedByServerAdmin` until the community is restored. A comment recorded `account_ban` reads `removedByServerAdmin` permanently, one recorded `community_ban` reads `removedByModerator` (or an admin removal's status), and one pending its ban check is hidden.
- Self-view: the account-restriction and community-removal reads and the `account_ban` marker exempt a reference the recipient authored, so an account sees its own content in its own notifications as before. `listNotifications` hydrates that content as the recipient sees it: the recipient's own posts in a removed community or while the recipient is restricted are loaded with the recipient as viewer, and the recipient's own comments recorded `account_ban` are shown live. The `community_ban` marker and direct removal decisions on that content or on a comment's root post are not exempt. The unread count and the list apply the same rule, so they agree.

## Write path

A notification change runs inside the index transaction that caused it, and only when that mutation applied. Rev-gated replays, unchanged CIDs and rejected events change nothing. Every early-commit branch in the comment and vote consumers writes its notifications before it commits. Consumers depend on `notifications.Repository` and never import the service: the pure `Fanout*` functions in `fanout.go` return intents, and `ApplyTx` and `ApplyUpvoteGroupTx` write them. Record-keyed rows insert `ON CONFLICT DO NOTHING`, so duplicate delivery, direct fetch and redrive are idempotent.

The write gate reads reference state through `Lookups.ReferenceStates` and refuses fan-out when the record, its root, its parent or the vote subject is deleted, community-removed, admin-removed or not indexed. A comment that arrives before its root or parent loses its notifications, and nothing backfills them (decided 2026-10-06); otherwise a comment pointing at a nonexistent post could plant rows that stay hidden forever. Pending and rejected posts read live here. This is deliberately not the read-time classification.

Every notification-writing consumer transaction runs at READ COMMITTED, and `ErasureGateTx` refuses any other level. It takes the shared advisory lock on the actor's erasure key, then checks `deleted_accounts` in a separate statement. It runs right after the rev check wins and before any content row is locked; moving it later deadlocks with erasure. Lock order everywhere is subject row, then notification row, then the `users` foreign key.

A recipient erased mid-fan-out raises 23503 on `notifications_recipient_did_fkey`. `ApplyTx` and the group upsert skip that recipient inside a savepoint and keep the caller's earlier writes. Any other error aborts the transaction, and the event is retried or dead-lettered. `ApplyTx` writes all intents in one `unnest` INSERT under one savepoint, because Postgres caches only 64 subtransaction IDs per backend; it falls back to per-intent savepoints only on that 23503. An unparsable thread URI means no recipient, never an error, so a malformed record cannot stall a Jetstream lane.

## Read-time visibility

`notificationVisibility` in `notification_visibility.go` builds the one predicate, used by both `List` and `CountUnread`, so list and count always agree. Extend it there. Post references are classified with `admittedPostsPredicate` bound to the anonymous viewer, never the recipient, so a pending post reads hidden, even to its author, on every row except its author's own `contentRemoved` or `contentRestored` row (below). A row is visible when no reference it needs reads hidden, neither party blocks the other (per voter for groups), an upvote group is alive, and the reason is not disabled.

A `communityInvitation`, `communityBanned` or `communityUnbanned` row reads hidden once its community (the subject DID) is deleted (Q-02c), so the hidden-reference sweep in § Retention deletes it 7 days later.

`contentRemoved` and `contentRestored` are subject-reference reasons like `contentLabeled`. When the recipient wrote the subject post, the subject lookup takes a leading branch (`authorExemptPostStateSQL`) that reads `deleted`, `removedByServerAdmin` or `removedByModerator` instead of hidden; a comment subject already reads its removal status. The root post rule is unchanged, so a comment under an instance-removed root reads the root's status. Because the exemption is part of the shared predicate, list, unread count and the retention sweep agree on these rows.

Withheld subjects are not a visibility rule; they never hide a row. `List` reads them per page with `subjectWithheldSQL` in `notification_visibility.go` over the page's subject, record and root post URIs that read `removedByModerator` or `removedByServerAdmin`, plus the subject of a `contentRemoved` or `contentRestored` row that reads `deleted` (the author's delete leaves the removal active); withholding needs an active removal, so a page with none of these runs no extra statement. It runs in the list's snapshot and marks the positions as `Withheld`; the list service then strips their text ([§ Deleted and removed content](#deleted-and-removed-content)). The codes come from `moderation.HiddenCommunityRemovalCodes` and `moderation.HiddenActionReasons`.

Attacker-chosen URIs can name phantom subjects and roots, so every reference check is a positive EXISTS or join, never "no deleted row exists". The list query wraps the predicate in `CASE WHEN ... THEN true ELSE false END` as a planner estimate barrier; without it the planner abandons the recipient sort index. `TestNotificationList_RecipientSortIndexWithMostlyBlocked` catches that.

## Seen state

Each user has one monotonic `seen_at`, as in Bluesky, with two changes (decided 2026-09-28). The client sends the largest `sortAt` it displayed, not its last poll time, and the server stores `GREATEST(seen_at, LEAST(seenAt, now()))`. It never moves backwards or ahead of server time. The read sweep trusts `seen_at`, so the clamp is load-bearing.

Unread is `sort_at > seen_at`. A user who has never marked anything seen has a NULL `seen_at`, and only their newest visible row is unread, so a new user is not shown a huge count. A zero or epoch `seenAt` turns that into everything unread.

`getUnreadCount` stops at 101, meaning "100+". Keep its bound written as `n.sort_at > COALESCE((SELECT seen_at ...), '-infinity')` with no join: a joined or OR'd `seen_at` scans the whole read history. `TestNotificationUnreadCount_SeenAtBoundsRecipientIndexScan` pins it.

`listNotifications` reads `seen_at`, the page and the upvote aggregate in one REPEATABLE READ transaction and returns the stored `seenAt`. Clients judge deeper pages against page one's `seenAt`, so the `updateSeen` sent after page one does not mark them read.

`updateSeen` and `putPreferences` return `AccountNotIndexed` (400) for a caller with no `users` row.

## Listing

Paging is keyset on `(sort_at DESC, id DESC)`. The cursor is base64url of `<RFC3339Nano UTC>|<id>`, and a malformed one is `InvalidCursor` (400), never echoed or logged. `limit` is 1 to 100, default 50. A bumped group moves above the cursor and is skipped by later pages; clients reload page one.

Hydration is batched per page, never per row. A reference the list query saw as live but that is missing or deleted at hydration omits the whole row; rows are never half-filled. So a page can be short, even empty, while `cursor` is present. One warning per request, "notifications: omitted unhydratable rows", gives counts by reason and cause, never identifiers. Times are RFC 3339 with nanoseconds; never truncate them, because clients echo `sortAt` into `updateSeen`.

## Previews

Decided 2026-10-03.

- A post preview is its title, or when the title is absent or whitespace-only, a body excerpt. An image post without a real title has no text, only its thumbnail. `rootPost.title` is omitted when blank and never falls back to the body. Excerpts are cut at 1,000 grapheme clusters.
- Each reference carries its own author's self-labels in `labels`, unfiltered and not inherited between positions. Values over 128 bytes are dropped and the first 10 kept, to stay valid against `com.atproto.label.defs#selfLabels`. A live comment whose stored labels do not parse omits the row rather than show unlabeled text.
- A post reference may carry `thumbnail`: the first image of an image post or the link card's thumbnail. `posts.PreviewThumbnail` is the only source. It projects only a blob the stored record carries with a valid CID through the image proxy, and rejects an embed already claiming the served `#view` shape or a URL string in the record. Feeds, `post.get` and comment views do not reject those. Comments, videos and quoted posts get none. With the image proxy disabled, as in dev, there are no thumbnails.
- `thumbnailAlt` is the first image's alt text, bounded to 1,000 grapheme clusters and 10,000 bytes and omitted when blank. Link cards have none.
- A live `rootPost` also carries the post's `author`, `createdAt` and `stats`, taken from the same post hydration; all three are absent when the root post has a status.
- A `subject` on the author's `contentRemoved` or `contentRestored` row carries its preview and thumbnail despite a `removedByModerator` status. A withheld post or comment has no preview, excerpt, title, thumbnail or `thumbnailAlt` in any position ([§ Deleted and removed content](#deleted-and-removed-content)).
- Community `contentWarnings` are not applied. That waits until community NSFW is part of the NSFW system.

`TestNotificationListLexicon_Contract` checks view field names against `defs.json`, so a new view field needs a lexicon property.

## Preferences

Each reason but `communityInvitation`, `communityReport`, `contentLabeled`, `appealResolved`, `communityBanned`, `communityUnbanned`, `contentRemoved` and `contentRestored` can be turned off. Preferences are AppView-local, not a PDS record, and default to all on. `putPreferences` takes a partial update and returns the full object. They filter at read time only: rows are still written while a reason is off, so turning it back on shows them again.

## Retention

The policy is the one Bluesky's AppView ran while it was Postgres-backed (atproto PR 1893, removed in early 2024). A job in `cmd/server` runs hourly; the constants are in `notification.go`.

- Read rows go once `sort_at` is more than 30 days before `seen_at`. A user who never marked anything seen uses their newest row of any kind as the reference, so a hidden newest row can delete their only visible unread row.
- Unread rows go only for users with a `seen_at` and more than 500 unread, and only rows more than 180 days older than their newest.
- Empty upvote groups go.
- Rows whose required reference reads hidden go once `sort_at` is more than 7 days old (decided 2026-10-06). Rows hidden only by a block, a preference or the alive rule stay. A reply to a post still pending after 7 days is lost. The author's `contentRemoved` or `contentRestored` row about their own post never reads hidden, so it stays even when the post was never public or is pending again after a lifted removal.

Each sweep deletes at most 10,000 rows per transaction with `FOR UPDATE SKIP LOCKED` and loops while batches come back full. A failing sweep logs `notification retention sweep failed` and the next sweep still runs.

## Erasure

`user_repo.go` `Delete` takes the exclusive erasure lock, writes the `deleted_accounts` marker, deletes content, then deletes notifications where the user is recipient or actor, then strips `moderatorDid` from other users' `moderation_detail` where it names the user (the rows stay, keeping `banReason` and `banExpiresAt`, and list without `moderator`), then deletes their withdrawal markers and their `notification_state`, then the community role invitations naming the user, then the marks on open community write intents whose records name the user (inserted from an unlocked read of the intents), then their `community_roles` rows, then the affected communities' roster versions, then the role record delete queue rows ([COMMUNITIES.md § Account erasure](COMMUNITIES.md#account-erasure)), then the `users` row. Deleting notifications before content deadlocks with a consumer that holds a content row; a test pins the order. Every transaction that writes a role row takes its subject's shared erasure gate, and every one that writes an invitation, including an acceptance and an accept intent's completion, the inviter's and the invitee's, before those rows, so erasure waits at its gate rather than on them. A decline (the invitee's gate only) and an invite superseding an earlier open invitation (not that invitation's inviter's gate) are the exceptions; the inviter's erasure can wait on that invitation row until they commit, which is safe because they do not wait outside Postgres and take no lock erasure holds. Invitations go before role rows, the order those writers lock them in ([MODERATION.md § Locks and the one lock order](MODERATION.md#locks-and-the-one-lock-order)). Groups the user voted in are left to the read rule and the empty-group sweep. Other users' rows keep `root_post_uri` pointing at the erased author's post, as `comments.root_uri` does.

## Operations

- No new env vars. Bridged totals depend on `TRUSTED_BRIDGE_PDS_HOSTS` or `HOSTED_COMMUNITY_VOTE_BRIDGE_HOST` (either one turns them on), and thumbnails on `IMAGE_PROXY_ENABLED` with an absolute `IMAGE_PROXY_BASE_URL` or `IMAGE_PROXY_CDN_URL`.
- Migration 054 builds `idx_votes_voter_subject_upvotes` `CONCURRENTLY` outside a transaction, with no `IF NOT EXISTS`. If interrupted, drop the INVALID index by hand (`DROP INDEX CONCURRENTLY idx_votes_voter_subject_upvotes`) before retrying.
- A new migration after 059 needs a `MigrateDownOne` step at each rollback site in `internal/db/postgres` (grep `MigrateDownOne(t, db, 59`) and an update to the "035 through 059" comment in `admission_repo_schema_test.go`.
- The lexicons go out in the notifications release in [LEXICON_PUBLISHING.md](LEXICON_PUBLISHING.md). Caddy needs no change: `@appview` already routes `/xrpc/*`.
- T2 covers replies, mentions, upvotes and mark-seen with real sign-in. Bridged totals have no T2, because the hermetic stack has no bridge.
