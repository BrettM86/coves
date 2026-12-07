//go:build integration

package moderation_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"
	"Coves/internal/core/posts"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community comment removal and restore notifications written by local
// completions against real Postgres: the service's own completion (C1), the
// firehose copy of a commit completing an open intent (C2), and the local
// completion attributing a retraction the firehose indexed first (C6). The
// action store and the consumers' comment removal repository carry the
// instance's moderation outcome gates (fixtures.InstanceDID()). Rows are read
// from the notifications table, event IDs from the comment's
// moderation_actions rows.

// commentContentNotifications is the comment author's contentRemoved and
// contentRestored rows, oldest first. The thread's post is never removed, so
// every such row is about the comment.
func (f *communityCommentDBFixture) commentContentNotifications(t *testing.T) []storedModerationNotification {
	t.Helper()
	return moderationNotificationsFor(t, f.db, postDBAuthor, "contentRemoved", "contentRestored")
}

// commentActionIDs is the IDs of the actions about commentURI, oldest first
// by insertion.
func (f *communityCommentDBFixture) commentActionIDs(t *testing.T, commentURI string) []string {
	t.Helper()
	rows, err := f.db.Query(`SELECT id FROM moderation_actions WHERE subject_uri = $1 ORDER BY id`, commentURI)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		out = append(out, id)
	}
	require.NoError(t, rows.Err())
	return out
}

// commentAlphaContentNotification is the row a change of commentAlphaURI
// writes: subject the comment at its CID, root its thread's post, no actor or
// record.
func commentAlphaContentNotification(reason, eventID string, detail map[string]any) storedModerationNotification {
	return storedModerationNotification{
		Reason: reason, EventID: eventID, SubjectURI: "at://did:plc:rosterauthor/social.coves.community.comment/3kcommentalpha1",
		SubjectCID:  sql.NullString{String: "bafyreiacommentalphaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Valid: true},
		RootPostURI: sql.NullString{String: "at://did:plc:rosterauthor/social.coves.community.postv2/3kpostalpha1", Valid: true},
		Detail:      detail,
	}
}

// wantCommentContentNotifications resolves want against the comment's
// actions: each row's action is an index among them.
func (f *communityCommentDBFixture) wantCommentContentNotifications(t *testing.T, want []wantContentRow) []storedModerationNotification {
	t.Helper()
	ids := f.commentActionIDs(t, commentAlphaURI)
	out := []storedModerationNotification{}
	for _, row := range want {
		require.Greater(t, len(ids), row.action, "an expected row names a logged action")
		out = append(out, commentAlphaContentNotification(row.reason, ids[row.action], row.detail))
	}
	return out
}

// commentSpamRemovalDetail is the moderation_detail of a community removal of
// the comment with code spam and reason "Posting phishing links", and of the
// restore lifting it, naming moderatorDID ("" for none).
func commentSpamRemovalDetail(moderatorDID string) map[string]any {
	detail := map[string]any{
		"communityDid": "did:plc:rosteralpha", "removalScope": "community",
		"removalCode": "spam", "removalReason": "Posting phishing links",
	}
	if moderatorDID != "" {
		detail["moderatorDid"] = moderatorDID
	}
	return detail
}

var (
	commentRemovedByModerator = wantContentRow{
		reason: "contentRemoved", action: 0, detail: commentSpamRemovalDetail("did:plc:troublemaker456"),
	}
	commentRestoredBySecondModerator = wantContentRow{
		reason: "contentRestored", action: 1, detail: commentSpamRemovalDetail("did:plc:rostermodtwo"),
	}
)

// commentRemovalNotificationOutcome is what a row of the harness expects
// after its act: an error or not, the author's rows, whether rosteralpha's
// removal decision on the comment is active, the comment's community version
// and the open intents.
type commentRemovalNotificationOutcome struct {
	err         bool
	rows        []wantContentRow
	removed     bool
	version     int64
	openIntents int
}

// assertCommentRemovalNotificationOutcome checks want against the fixture.
func assertCommentRemovalNotificationOutcome(t *testing.T, f *communityCommentDBFixture, err error, want commentRemovalNotificationOutcome) {
	t.Helper()
	if want.err {
		require.Error(t, err, "the forced notification failure fails the completion")
	} else {
		require.NoError(t, err)
	}
	assert.Equal(t, f.wantCommentContentNotifications(t, want.rows), f.commentContentNotifications(t), "the author's rows")
	active, _ := f.commentDecision(t, commentAlphaURI)
	assert.Equal(t, want.removed, active, "whether the community's removal decision is active")
	assert.EqualValues(t, want.version, f.commentVersion(t, commentAlphaURI), "the comment's community version")
	assert.Equal(t, want.openIntents, f.openIntents(t), "the open intents")
}

// removeCommentAlpha is M's removal of the unremoved comment with code spam.
func removeCommentAlpha(f *communityCommentDBFixture) error {
	_, err := f.removeComment(rosterModerator, commentAlphaURI, "spam", commentRemovalReason, 0, "remove-comment-1")
	return err
}

// restoreCommentAlpha is M2's restore of the comment M removed.
func restoreCommentAlpha(f *communityCommentDBFixture) error {
	_, err := f.restoreComment(rosterSecondModerator, commentAlphaURI, 1, "restore-comment-1")
	return err
}

// removeCommentAlphaFirst has M remove the comment at head one; the next
// batch commits at head two.
func removeCommentAlphaFirst(t *testing.T, f *communityCommentDBFixture) {
	t.Helper()
	require.NoError(t, removeCommentAlpha(f), "fixture: M removes the comment")
	f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
}

// C1: M removes the comment with code spam and reason "Posting phishing
// links", then M2 restores it. Each completion writes one row to the author
// naming the acting moderator, the community, the thread's post and the
// removal's code and reason. A completion superseded by a later change of the
// removal record the index already holds, a removal completing after the
// comment moved to another community's thread, and a rewrite of the applied
// removal write nothing. A forced write failure fails the completion and logs
// nothing; same-key replays (and the removal's firehose copy) write no second
// row.
func TestCommunityCommentRemovalNotificationDB_LocalCompletion(t *testing.T) {
	t.Parallel()
	act := func(fn func(f *communityCommentDBFixture) error) func(*testing.T, *communityCommentDBFixture) error {
		return func(_ *testing.T, f *communityCommentDBFixture) error { return fn(f) }
	}
	for _, row := range []struct {
		name  string
		setup func(t *testing.T, f *communityCommentDBFixture, thread commentDBThread)
		act   func(t *testing.T, f *communityCommentDBFixture) error
		fail  bool
		// replay runs after act and must change nothing.
		replay func(t *testing.T, f *communityCommentDBFixture, thread commentDBThread)
		want   commentRemovalNotificationOutcome
		// after checks the row's further outcomes.
		after func(t *testing.T, f *communityCommentDBFixture)
	}{
		{
			name: "removal", act: act(removeCommentAlpha),
			want: commentRemovalNotificationOutcome{rows: []wantContentRow{commentRemovedByModerator}, removed: true, version: 1},
		},
		{
			// The restore row names M2, who performed the restore, and
			// snapshots M's lifted removal.
			name: "restore by a second moderator",
			setup: func(t *testing.T, f *communityCommentDBFixture, _ commentDBThread) {
				removeCommentAlphaFirst(t, f)
			},
			act: act(restoreCommentAlpha),
			want: commentRemovalNotificationOutcome{
				rows: []wantContentRow{commentRemovedByModerator, commentRestoredBySecondModerator}, version: 2,
			},
		},
		{
			name: "removal replayed by key and by its firehose copy", act: act(removeCommentAlpha),
			replay: func(t *testing.T, f *communityCommentDBFixture, thread commentDBThread) {
				require.NoError(t, removeCommentAlpha(f), "the same-key removal replays")
				require.NoError(t, f.deliverPost(postStandEvent("create", posts.RemovalCollection, thread.Comment.SubjectRkey,
					rosterHeadOneRev, commentRemovalWrittenCID,
					moderatorCommentRemovalBody(thread.Comment, rosterModerator, "spam", commentRemovalReason, postDBIntentCreatedAt))),
					"the firehose copy is handled")
			},
			want: commentRemovalNotificationOutcome{rows: []wantContentRow{commentRemovedByModerator}, removed: true, version: 1},
		},
		{
			name: "restore replayed by key",
			setup: func(t *testing.T, f *communityCommentDBFixture, _ commentDBThread) {
				removeCommentAlphaFirst(t, f)
			},
			act: act(restoreCommentAlpha),
			replay: func(t *testing.T, f *communityCommentDBFixture, _ commentDBThread) {
				require.NoError(t, restoreCommentAlpha(f), "the same-key restore replays")
			},
			want: commentRemovalNotificationOutcome{
				rows: []wantContentRow{commentRemovedByModerator, commentRestoredBySecondModerator}, version: 2,
			},
		},
		{
			name: "removal whose notification write fails", act: act(removeCommentAlpha), fail: true,
			want: commentRemovalNotificationOutcome{err: true, rows: []wantContentRow{}, openIntents: 1},
		},
		{
			name: "restore whose notification write fails",
			setup: func(t *testing.T, f *communityCommentDBFixture, _ commentDBThread) {
				removeCommentAlphaFirst(t, f)
			},
			act: act(restoreCommentAlpha), fail: true,
			want: commentRemovalNotificationOutcome{
				err: true, rows: []wantContentRow{commentRemovedByModerator}, removed: true, version: 1, openIntents: 1,
			},
		},
		{
			// A delete of the removal record written outside Coves is indexed
			// at a rev after M's commit before M's completion runs: the
			// completion logs M's action and changes nothing else.
			name: "superseded removal",
			setup: func(t *testing.T, f *communityCommentDBFixture, thread commentDBThread) {
				require.NoError(t, f.deliverPost(postStandEvent("delete", posts.RemovalCollection, thread.Comment.SubjectRkey,
					"3krosterrev09", "", nil)), "fixture: a later delete of the record is indexed")
				require.Equal(t, "3krosterrev09", f.recordGateRev(t, commentAlphaRemovalURI), "fixture: the gate holds the later rev")
			},
			act:  act(removeCommentAlpha),
			want: commentRemovalNotificationOutcome{rows: []wantContentRow{}},
		},
		{
			// M removes at head one; a rewrite of the removal record written
			// outside Coves stands in the repo and is indexed at a rev after
			// head two, where M2's restore then commits: the completion logs
			// M2's action and leaves the newer removal row, its decision and
			// the version alone.
			name: "superseded restore",
			setup: func(t *testing.T, f *communityCommentDBFixture, thread commentDBThread) {
				removeCommentAlphaFirst(t, f)
				rewrite := moderatorCommentRemovalBody(thread.Comment, rosterModerator, "off-topic", commentRemovalReason, postDBIntentCreatedAt)
				f.repo.setPostRecord(posts.RemovalCollection, thread.Comment.SubjectRkey, commentDBRewrittenCID, rewrite)
				require.NoError(t, f.deliverPost(postStandEvent("update", posts.RemovalCollection, thread.Comment.SubjectRkey,
					"3krosterrev09", commentDBRewrittenCID, rewrite)), "fixture: a later rewrite of the record is indexed")
				require.Equal(t, "3krosterrev09", f.recordGateRev(t, commentAlphaRemovalURI), "fixture: the gate holds the later rev")
				require.EqualValues(t, 2, f.commentVersion(t, commentAlphaURI), "fixture: the rewrite moved the version")
			},
			act: func(_ *testing.T, f *communityCommentDBFixture) error {
				_, err := f.restoreComment(rosterSecondModerator, commentAlphaURI, 2, "restore-comment-1")
				return err
			},
			want: commentRemovalNotificationOutcome{
				rows: []wantContentRow{commentRemovedByModerator}, removed: true, version: 2,
			},
			after: func(t *testing.T, f *communityCommentDBFixture) {
				var recordCID string
				require.NoError(t, f.db.QueryRow(`
					SELECT record_cid FROM community_comment_removals WHERE repository_did = $1 AND subject_uri = $2
				`, rosterCommunity, commentAlphaURI).Scan(&recordCID), "the newer removal row stands")
				assert.Equal(t, commentDBRewrittenCID, recordCID, "the standing removal row is the rewrite's")
			},
		},
		{
			// The comment is re-created under rosterbeta's post while M's
			// batch is in flight: the completion logs M's action and holds
			// the removal.
			name: "removal completing after the comment moved to another community",
			setup: func(t *testing.T, f *communityCommentDBFixture, _ commentDBThread) {
				insertRosterCommunity(t, f.db, rosterBeta, "rosterbeta.test", true)
				betaPost := f.indexAcceptedPost(t, rosterBeta, postDBSeedFor("3kpostbeta1"))
				f.repo.checkWrite = func(string, []pds.Write, string) error {
					_, err := f.db.Exec(`UPDATE comments SET root_uri = $2, root_cid = $3, parent_uri = $2, parent_cid = $3 WHERE uri = $1`,
						commentAlphaURI, betaPost.URI, betaPost.CID)
					return err
				}
			},
			act:  act(removeCommentAlpha),
			want: commentRemovalNotificationOutcome{rows: []wantContentRow{}},
		},
		{
			// M rewrites the applied removal to another code: the new record
			// CID moves the active decision and notifies nobody.
			name: "rewrite of the applied removal",
			setup: func(t *testing.T, f *communityCommentDBFixture, thread commentDBThread) {
				removeCommentAlphaFirst(t, f)
				f.setCommentRemovalWriteCID(thread.Comment, commentDBRewrittenCID)
			},
			act: func(_ *testing.T, f *communityCommentDBFixture) error {
				_, err := f.removeComment(rosterModerator, commentAlphaURI, "off-topic", commentRemovalReason, 1, "remove-comment-2")
				return err
			},
			want: commentRemovalNotificationOutcome{rows: []wantContentRow{commentRemovedByModerator}, removed: true, version: 2},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityCommentDBFixture(t)
			thread := f.seedThread(t)
			if row.setup != nil {
				row.setup(t, f, thread)
			}
			actionsBefore := f.commentActions(t, commentAlphaURI)
			if row.fail {
				failModerationNotifications(t, f.db, postDBAuthor)
			}

			err := row.act(t, f)

			assertCommentRemovalNotificationOutcome(t, f, err, row.want)
			if row.after != nil {
				row.after(t, f)
			}
			if row.fail {
				assert.Equal(t, actionsBefore, f.commentActions(t, commentAlphaURI), "no action is logged")
			}
			if row.replay != nil {
				row.replay(t, f, thread)
				assertCommentRemovalNotificationOutcome(t, f, nil, row.want)
			}
		})
	}
}

// loseCommentRemoval has M's removal of the comment commit at head one with
// its response lost, leaving the intent open. The record's CID is the one the
// PDS assigns its body (commentDBRemovalBodyCID).
func loseCommentRemoval(t *testing.T, f *communityCommentDBFixture, comment seededCommunityComment) {
	t.Helper()
	f.setCommentRemovalWriteCID(comment, commentDBRemovalBodyCID)
	f.repo.mu.Lock()
	f.repo.applyThenErr = errors.New("pds: connection reset by peer")
	f.repo.mu.Unlock()
	require.ErrorIs(t, removeCommentAlpha(f), moderation.ErrModerationUnavailable, "fixture: the removal's response is lost")
	require.Equal(t, 1, f.openIntents(t), "fixture: the removal intent is open")
}

// loseCommentRestore has M remove the comment at head one, then M2's restore
// commit at head two with its response lost, leaving the restore intent open.
func loseCommentRestore(t *testing.T, f *communityCommentDBFixture) {
	t.Helper()
	removeCommentAlphaFirst(t, f)
	f.repo.mu.Lock()
	f.repo.applyThenErr = errors.New("pds: connection reset by peer")
	f.repo.mu.Unlock()
	require.ErrorIs(t, restoreCommentAlpha(f), moderation.ErrModerationUnavailable, "fixture: the restore's response is lost")
	require.Equal(t, 1, f.openIntents(t), "fixture: the restore intent is open")
}

// deliverLostCommentRemovalCopy hands the removal create of M's lost commit
// at head one to the post consumer, which completes the open intent.
func deliverLostCommentRemovalCopy(t *testing.T, f *communityCommentDBFixture, comment seededCommunityComment) error {
	t.Helper()
	return f.deliverPost(postStandEvent("create", posts.RemovalCollection, comment.SubjectRkey, rosterHeadOneRev,
		commentDBRemovalBodyCID, moderatorCommentRemovalBody(comment, rosterModerator, "spam", commentRemovalReason, postDBIntentCreatedAt)))
}

// deliverLostCommentRestoreCopy hands the removal delete of M2's lost commit
// at head two to the post consumer, which completes the open intent.
func deliverLostCommentRestoreCopy(t *testing.T, f *communityCommentDBFixture, comment seededCommunityComment) error {
	t.Helper()
	return f.deliverPost(postStandEvent("delete", posts.RemovalCollection, comment.SubjectRkey, rosterHeadTwoRev, "", nil))
}

// C2: M's removal or M2's restore commits with its response lost and the
// commit's firehose copy completes the open intent: one row naming the
// intent's actor, and a redelivery writes no second row. An author restricted
// by this instance (the gates of the consumer's repository) gets no row and
// the removal still applies; a self-removal intent (its actor the author)
// writes no row and the removal applies. A forced write failure fails the
// event and leaves the decision, version, actions and intent as they were.
func TestCommunityCommentRemovalNotificationDB_FirehoseCompletesTheIntent(t *testing.T) {
	t.Parallel()
	loseRemoval := func(t *testing.T, f *communityCommentDBFixture, comment seededCommunityComment) {
		loseCommentRemoval(t, f, comment)
	}
	loseRestore := func(t *testing.T, f *communityCommentDBFixture, _ seededCommunityComment) {
		loseCommentRestore(t, f)
	}
	for _, row := range []struct {
		name    string
		setup   func(t *testing.T, f *communityCommentDBFixture, comment seededCommunityComment)
		deliver func(t *testing.T, f *communityCommentDBFixture, comment seededCommunityComment) error
		fail    bool
		// actor is the DID the copy's action names, "" when unchecked.
		actor string
		want  commentRemovalNotificationOutcome
	}{
		{
			name: "removal", setup: loseRemoval, deliver: deliverLostCommentRemovalCopy, actor: rosterModerator,
			want: commentRemovalNotificationOutcome{rows: []wantContentRow{commentRemovedByModerator}, removed: true, version: 1},
		},
		{
			name: "restore completed from its delete", setup: loseRestore, deliver: deliverLostCommentRestoreCopy,
			actor: rosterSecondModerator,
			want: commentRemovalNotificationOutcome{
				rows: []wantContentRow{commentRemovedByModerator, commentRestoredBySecondModerator}, version: 2,
			},
		},
		{
			name: "removal of an author restricted by this instance",
			setup: func(t *testing.T, f *communityCommentDBFixture, comment seededCommunityComment) {
				restrictAccountByInstance(t, f.db, postDBAuthor)
				loseCommentRemoval(t, f, comment)
			},
			deliver: deliverLostCommentRemovalCopy, actor: rosterModerator,
			want: commentRemovalNotificationOutcome{rows: []wantContentRow{}, removed: true, version: 1},
		},
		{
			name: "self-removal intent",
			setup: func(t *testing.T, f *communityCommentDBFixture, comment seededCommunityComment) {
				loseCommentRemoval(t, f, comment)
				_, err := f.db.Exec(`UPDATE community_write_intents SET actor_did = $2 WHERE community_did = $1 AND state = 'open'`,
					rosterCommunity, postDBAuthor)
				require.NoError(t, err, "fixture: the intent's actor is the author")
			},
			deliver: deliverLostCommentRemovalCopy, actor: postDBAuthor,
			want: commentRemovalNotificationOutcome{rows: []wantContentRow{}, removed: true, version: 1},
		},
		{
			name: "removal whose notification write fails", setup: loseRemoval, deliver: deliverLostCommentRemovalCopy, fail: true,
			want: commentRemovalNotificationOutcome{err: true, rows: []wantContentRow{}, openIntents: 1},
		},
		{
			name: "restore whose notification write fails", setup: loseRestore, deliver: deliverLostCommentRestoreCopy, fail: true,
			want: commentRemovalNotificationOutcome{
				err: true, rows: []wantContentRow{commentRemovedByModerator}, removed: true, version: 1, openIntents: 1,
			},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityCommentDBFixture(t)
			comment := f.seedThread(t).Comment
			row.setup(t, f, comment)
			actionsBefore := f.commentActions(t, comment.URI)
			if row.fail {
				failModerationNotifications(t, f.db, postDBAuthor)
			}

			err := row.deliver(t, f, comment)

			assertCommentRemovalNotificationOutcome(t, f, err, row.want)
			if row.fail {
				assert.Equal(t, actionsBefore, f.commentActions(t, comment.URI), "no action is logged")
				return
			}
			if row.actor != "" {
				added := newCommentActions(actionsBefore, f.commentActions(t, comment.URI))
				if assert.Len(t, added, 1, "the copy logs one action") {
					assert.Equal(t, row.actor, added[0].ActorDID, "the copy's action names the intent's actor")
				}
			}

			require.NoError(t, row.deliver(t, f, comment), "the redelivery applies")

			assertCommentRemovalNotificationOutcome(t, f, nil, row.want)
		})
	}
}

// loseRestoreOfAnUnindexedRewrite has the external removal standing at head
// one rewritten outside Coves to rewrite (CID commentDBRewrittenCID, landing
// at head two and not indexed) after the restore's CID check, and actorDID's
// restore batch delete that record at head three with its response lost: the
// restore intent stays open.
func loseRestoreOfAnUnindexedRewrite(t *testing.T, f *communityCommentDBFixture, comment seededCommunityComment, actorDID string, rewrite map[string]any) {
	t.Helper()
	f.setCommitHead(pds.LatestCommit{CID: commentDBHeadThreeCID, Rev: rosterHeadThreeRev})
	// The rewrite lands right after the writer's first head read, as in
	// TestCommunityCommentActionsDB_RestoreLogsTheCodeItsBatchDeleted; the
	// batch then commits at head three and its response is lost.
	f.repo.mu.Lock()
	f.repo.afterHeadRead = func(r *fakeRosterRepo) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.afterHeadRead = func(r *fakeRosterRepo) {
			r.setPostRecord(posts.RemovalCollection, comment.SubjectRkey, commentDBRewrittenCID, rewrite)
			r.landCommit(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
		}
	}
	f.repo.applyThenErr = errors.New("pds: connection reset by peer")
	f.repo.mu.Unlock()
	_, err := f.restoreComment(actorDID, comment.URI, 1, "restore-comment-1")
	require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "the lost response reads as unavailable")
	require.False(t, f.repo.hasRecord(posts.RemovalCollection, comment.SubjectRkey), "fixture: the batch deleted the rewritten record")
}

// C6: an external spam removal stands; M's restore deletes an unindexed
// same-code rewrite of it with its response lost, and the batch's delete is
// indexed first without matching the intent: an actorless retract-removal and
// an actorless contentRestored row. The expired-intent sweep completes the
// restore and attributes the retraction: to M, the row stays and names M, and the
// author's listNotifications serves M's profile as the moderator; to the
// author (a self-restore), the row is deleted. A forced failure of the
// attribution's notification UPDATE or DELETE fails the completion and leaves
// the retraction actorless, the intent open and the row as it was.
func TestCommunityCommentRemovalNotificationDB_AttributionOfAFirehoseFirstRetraction(t *testing.T) {
	t.Parallel()
	retractionID := func(t *testing.T, f *communityCommentDBFixture) string {
		ids := f.commentActionIDs(t, commentAlphaURI)
		require.Len(t, ids, 2, "the external removal and its retraction")
		return ids[1]
	}
	actorless := func(t *testing.T, f *communityCommentDBFixture) []storedModerationNotification {
		return []storedModerationNotification{commentAlphaContentNotification("contentRestored", retractionID(t, f),
			commentSpamRemovalDetail(""))}
	}
	namingModerator := func(t *testing.T, f *communityCommentDBFixture) []storedModerationNotification {
		return []storedModerationNotification{commentAlphaContentNotification("contentRestored", retractionID(t, f),
			commentSpamRemovalDetail("did:plc:troublemaker456"))}
	}
	none := func(*testing.T, *communityCommentDBFixture) []storedModerationNotification {
		return []storedModerationNotification{}
	}
	attributeToAuthor := func(t *testing.T, f *communityCommentDBFixture) {
		_, err := f.db.Exec(`UPDATE community_write_intents SET actor_did = $2 WHERE community_did = $1 AND state = 'open'`,
			rosterCommunity, postDBAuthor)
		require.NoError(t, err, "fixture: the restore intent's actor is the author")
	}
	for _, row := range []struct {
		name string
		// before runs after the actorless row is written and before the
		// completion.
		before func(t *testing.T, f *communityCommentDBFixture)
		// failOn is the notification event forced to fail, "" for none.
		failOn string
		// actor is the retraction's actor after the completion.
		actor string
		want  func(t *testing.T, f *communityCommentDBFixture) []storedModerationNotification
		// listedModerator is the moderator handle the author's listed
		// contentRestored serves, "" when unchecked.
		listedModerator string
	}{
		{
			name:   "attributed to M",
			before: func(t *testing.T, f *communityCommentDBFixture) { f.indexUser(t, rosterModerator, "rostermod.test") },
			actor:  rosterModerator, want: namingModerator, listedModerator: "rostermod.test",
		},
		{name: "attributed to the author", before: attributeToAuthor, actor: postDBAuthor, want: none},
		{name: "attribution to M whose notification update fails", failOn: "UPDATE", want: actorless},
		{name: "attribution to the author whose notification delete fails", before: attributeToAuthor, failOn: "DELETE", want: actorless},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityCommentDBFixture(t)
			comment := f.seedThread(t).Comment
			f.setNotificationActivation(t, f.databaseNow(t).Add(-30*24*time.Hour))
			f.standExternalCommentRemoval(t, comment, pds.LatestCommit{CID: rosterHeadOneCID, Rev: rosterHeadOneRev},
				commentRemovalCID, commentRemovalBody(comment, "spam", commentRemovalReason, commentDBExternalCreatedAt))
			loseRestoreOfAnUnindexedRewrite(t, f, comment, rosterModerator,
				commentRemovalBody(comment, "spam", commentRemovalReason, "2026-11-13T11:00:00Z"))
			require.NoError(t, f.deliverPost(postStandEvent("delete", posts.RemovalCollection, comment.SubjectRkey,
				rosterHeadThreeRev, "", nil)), "fixture: the batch's delete is indexed first")
			retraction := externalCommentAction(rosterCommunity, "retract-removal", comment.URI, commentDBReasonSpam)
			require.Equal(t, retraction, f.commentActions(t, comment.URI)[1], "fixture: the delete logs an actorless retraction")
			assert.Equal(t, actorless(t, f), f.commentContentNotifications(t), "the firehose-first retraction writes an actorless row")
			if row.before != nil {
				row.before(t, f)
			}
			if row.failOn != "" {
				failModerationNotificationWrites(t, f.db, postDBAuthor, row.failOn)
			}

			f.pastIntentExpiry()

			_, err := f.service.SweepExpiredIntents(context.Background())

			assert.Equal(t, row.want(t, f), f.commentContentNotifications(t), "the author's contentRestored rows")
			if row.failOn != "" {
				require.Error(t, err, "the forced notification failure fails the completion")
				assert.Equal(t, 1, f.openIntents(t), "the intent stays open")
				assert.Equal(t, retraction, f.commentActions(t, comment.URI)[1], "the retraction stays actorless")
				return
			}
			require.NoError(t, err, "the completion attributes the retraction")
			assert.Equal(t, 0, f.openIntents(t), "the intent completes")
			if actions := f.commentActions(t, comment.URI); assert.Len(t, actions, 2, "the removal and one retraction") {
				assert.Equal(t, row.actor, actions[1].ActorDID, "the retraction names the intent's actor")
			}
			if row.listedModerator == "" {
				return
			}
			restored := listedNotifications(t, f.db, postDBAuthor, notifications.ReasonContentRestored)
			if assert.Len(t, restored, 1, "the author's listed contentRestored") && assert.NotNil(t, restored[0].Moderator) {
				assert.Equal(t, rosterModerator, restored[0].Moderator.DID, "the listed moderator is M")
				assert.Equal(t, row.listedModerator, restored[0].Moderator.Handle, "the listed moderator's handle")
			}
		})
	}
}
