//go:build integration

package moderation_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/atproto/jetstream"
	"Coves/internal/atproto/pds"
	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"
	"Coves/internal/db/postgres"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community comment removal and restore notifications written by inherited
// changes (C3), by the delayed application of a held removal (C4) and around
// a comment's move between communities: removal records of the comment in
// rosteralpha's repo with no local intent, handed to the production post
// consumer, and the comment and root paths of the consumers' comment removal
// repository, which carries the instance's gates. A removal create or update
// is judged by the record's createdAt, a removal delete by the event's
// time_us, each against the notification_activation row and DB now() less
// 168 hours; a held removal is judged at its application by its stored
// createdAt. Times are relative to DB now() with margins of hours. Inherited
// rows carry no moderatorDid: the record's moderator is not trusted.

const (
	commentInheritedModeratorRecordCID = "bafyreicommentinheritedmoderatortwoaaaaaaaaaaaaaaaaaaa"
	commentInheritedDanglingParentURI  = "at://did:plc:rosterauthor/social.coves.community.comment/3kcommentdangling1"
)

// commentCommunityActionIDs is the IDs of rosteralpha's community-scope
// actions about commentURI, oldest first by insertion.
func (f *communityCommentDBFixture) commentCommunityActionIDs(t *testing.T, commentURI string) []string {
	t.Helper()
	rows, err := f.db.Query(`
		SELECT id FROM moderation_actions WHERE subject_uri = $1 AND scope_kind = 'community' ORDER BY id
	`, commentURI)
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

// commentInstanceContentNotifications is the comment author's contentRemoved
// and contentRestored rows of an instance action.
func (f *communityCommentDBFixture) commentInstanceContentNotifications(t *testing.T) []storedModerationNotification {
	t.Helper()
	community := map[string]bool{}
	for _, id := range f.commentCommunityActionIDs(t, commentAlphaURI) {
		community[id] = true
	}
	out := []storedModerationNotification{}
	for _, row := range f.commentContentNotifications(t) {
		if !community[row.EventID] {
			out = append(out, row)
		}
	}
	return out
}

// commentCommunityContentNotifications is the comment author's
// contentRemoved and contentRestored rows other than those of an instance
// action, oldest first.
func (f *communityCommentDBFixture) commentCommunityContentNotifications(t *testing.T) []storedModerationNotification {
	t.Helper()
	instance := map[string]bool{}
	for _, row := range f.commentInstanceContentNotifications(t) {
		instance[row.EventID] = true
	}
	out := []storedModerationNotification{}
	for _, row := range f.commentContentNotifications(t) {
		if !instance[row.EventID] {
			out = append(out, row)
		}
	}
	return out
}

// wantCommentCommunityNotifications resolves want against rosteralpha's
// community-scope actions about the comment: each row's action is an index
// among them.
func (f *communityCommentDBFixture) wantCommentCommunityNotifications(t *testing.T, want []wantContentRow) []storedModerationNotification {
	t.Helper()
	ids := f.commentCommunityActionIDs(t, commentAlphaURI)
	out := []storedModerationNotification{}
	for _, row := range want {
		require.Greater(t, len(ids), row.action, "an expected row names a logged community action")
		out = append(out, commentAlphaContentNotification(row.reason, ids[row.action], row.detail))
	}
	return out
}

// commentRemovalRepository is the consumers' comment removal repository over
// the fixture's database with the instance's gates.
func (f *communityCommentDBFixture) commentRemovalRepository() *postgres.CommunityCommentRemovalRepository {
	return postgres.NewCommunityCommentRemovalRepository(f.db, f.outcomeGates)
}

// commentRemovalState is the state of rosteralpha's comment removal row for
// commentURI, "" when none.
func (f *communityCommentDBFixture) commentRemovalState(t *testing.T, commentURI string) string {
	t.Helper()
	var state string
	err := f.db.QueryRow(`
		SELECT state FROM community_comment_removals WHERE repository_did = $1 AND subject_uri = $2
	`, rosterCommunity, commentURI).Scan(&state)
	if err == sql.ErrNoRows {
		return ""
	}
	require.NoError(t, err)
	return state
}

var (
	commentInheritedSpam = inheritedRemovalDetail("spam", "Posting phishing links")
	// commentInheritedOutboxCode is the detail of a removal carrying the
	// instance outbox's code and no reason.
	commentInheritedOutboxCode = map[string]any{
		"communityDid": "did:plc:rosteralpha", "removalScope": "community", "removalCode": "spam",
	}
	commentInheritedRemovedFirst       = wantContentRow{reason: "contentRemoved", action: 0, detail: commentInheritedSpam}
	commentInheritedRestoredAfterFirst = wantContentRow{reason: "contentRestored", action: 1, detail: commentInheritedSpam}
)

// C3: inherited removals and restores of an indexed comment reach its author
// only when fresh by their own clock (create: record createdAt; delete: event
// time_us) and after activation. The community echo of the instance's own
// removal (matched by the outbox row's owned record CID, or by its pending
// write's fingerprint) writes no community row, the instance row staying the
// only one; a moderator-authored record over the same subject is not the
// outbox's and writes. A rewrite of the applied removal, another community's
// removal record and a redelivery write nothing. A forced write failure fails
// the event and leaves the decision as it was.
func TestCommunityCommentRemovalNotificationDB_InheritedViaConsumer(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	type env struct {
		f       *communityCommentDBFixture
		comment seededCommunityComment
		now     time.Time
	}
	removal := func(e env, createdAge time.Duration) map[string]any {
		return commentRemovalBody(e.comment, "spam", commentRemovalReason, recordTime(e.now.Add(-createdAge)))
	}
	removeAt := func(createdAge, eventAge time.Duration) func(t *testing.T, e env) error {
		return func(t *testing.T, e env) error {
			return e.f.deliverPostAt("create", posts.RemovalCollection, e.comment.SubjectRkey, rosterHeadOneRev,
				inheritedRemovalCID, removal(e, createdAge), e.now.Add(-eventAge))
		}
	}
	standRemoval := func(createdAge time.Duration) func(t *testing.T, e env) {
		return func(t *testing.T, e env) {
			require.NoError(t, removeAt(createdAge, 0)(t, e), "fixture: the inherited removal applies")
			active, _ := e.f.commentDecision(t, e.comment.URI)
			require.True(t, active, "fixture: the inherited removal is applied")
		}
	}
	restoreAt := func(eventAge time.Duration) func(t *testing.T, e env) error {
		return func(t *testing.T, e env) error {
			return e.f.deliverPostAt("delete", posts.RemovalCollection, e.comment.SubjectRkey, rosterHeadTwoRev, "", nil,
				e.now.Add(-eventAge))
		}
	}
	// instanceRemoves has the instance admin remove the comment through the
	// outbox at coexistHeadOne; the outbox's record is not yet indexed.
	instanceRemoves := func(t *testing.T, e env) {
		instance := e.f.instanceModeration(t)
		e.f.setCommitHead(coexistHeadOne)
		e.f.setCommentRemovalWriteCID(e.comment, coexistInstanceRemovalCID)
		instance.removeContent(t, seededCommunityPost{URI: e.comment.URI, CID: e.comment.CID}, "comment-inherited-instance-remove")
		require.Len(t, e.f.commentInstanceContentNotifications(t), 1, "fixture: the instance removal writes its row")
	}
	outboxRecord := func(t *testing.T, e env) *pds.RecordResponse {
		standing := e.f.standRecord(posts.RemovalCollection, e.comment.SubjectRkey)
		require.NotNil(t, standing, "fixture: the outbox wrote the community's removal record")
		require.Equal(t, coexistInstanceRemovalCID, standing.CID, "fixture: the outbox's removal record")
		return standing
	}
	outboxEcho := func(t *testing.T, e env) error {
		record := outboxRecord(t, e)
		return e.f.deliverPostAt("create", posts.RemovalCollection, e.comment.SubjectRkey, coexistHeadOne.Rev,
			record.CID, record.Value, e.now)
	}
	// outboxRowKeeps leaves the outbox row's owned record CID or its pending
	// write's fingerprint as the only thing matching the echo.
	outboxRowKeeps := func(match string) func(t *testing.T, e env) {
		return func(t *testing.T, e env) {
			instanceRemoves(t, e)
			column := "last_write_started_at"
			if match == "fingerprint" {
				column = "owned_removal_cid"
			}
			result, err := e.f.db.Exec(`UPDATE moderation_community_record_writes SET `+column+` = NULL
				WHERE community_did = $1 AND subject_uri = $2`, rosterCommunity, e.comment.URI)
			require.NoError(t, err)
			updated, err := result.RowsAffected()
			require.NoError(t, err)
			require.EqualValues(t, 1, updated, "fixture: the outbox row of the comment")
		}
	}

	for _, row := range []struct {
		name          string
		activationAge time.Duration
		setup         func(t *testing.T, e env)
		deliver       func(t *testing.T, e env) error
		fail          bool
		redeliver     bool
		want          []wantContentRow
		// removed is whether rosteralpha's removal decision is active after
		// deliver.
		removed bool
		// instanceRow: the instance removal's row stays the author's only
		// other row.
		instanceRow bool
	}{
		{name: "removal record 8 days old, event fresh", deliver: removeAt(8*day, 0), want: []wantContentRow{}, removed: true},
		{
			name: "removal record before activation", activationAge: 2 * day, deliver: removeAt(3*day, 0),
			want: []wantContentRow{}, removed: true,
		},
		{
			name: "removal record 6d23h old, event 8 days old", deliver: removeAt(6*day+23*time.Hour, 8*day),
			want: []wantContentRow{commentInheritedRemovedFirst}, removed: true,
		},
		{
			name: "outbox echo of an instance removal matched by the owned record CID", setup: outboxRowKeeps("owned CID"),
			deliver: outboxEcho, want: []wantContentRow{}, removed: true, instanceRow: true,
		},
		{
			name: "outbox echo of an instance removal matched by the pending write's fingerprint", setup: outboxRowKeeps("fingerprint"),
			deliver: outboxEcho, want: []wantContentRow{}, removed: true, instanceRow: true,
		},
		{
			// The stored echo's delete retracts the community's removal and
			// writes no community row: the instance row stays the only one.
			name: "fresh delete of the stored outbox echo",
			setup: func(t *testing.T, e env) {
				outboxRowKeeps("owned CID")(t, e)
				require.NoError(t, outboxEcho(t, e), "fixture: the outbox echo applies")
			},
			deliver: func(t *testing.T, e env) error {
				return e.f.deliverPostAt("delete", posts.RemovalCollection, e.comment.SubjectRkey, coexistHeadTwo.Rev, "", nil, e.now)
			},
			want: []wantContentRow{}, instanceRow: true,
		},
		{
			// M2's record carries the outbox's content and a moderator key: it
			// is not the outbox's record.
			name: "moderator-authored record over the instance's removal", setup: instanceRemoves,
			deliver: func(t *testing.T, e env) error {
				record := outboxRecord(t, e)
				body := map[string]any{}
				for key, value := range record.Value {
					body[key] = value
				}
				body["moderator"] = rosterSecondModerator
				return e.f.deliverPostAt("create", posts.RemovalCollection, e.comment.SubjectRkey, coexistHeadTwo.Rev,
					commentInheritedModeratorRecordCID, body, e.now)
			},
			want:    []wantContentRow{{reason: "contentRemoved", action: 0, detail: commentInheritedOutboxCode}},
			removed: true, instanceRow: true,
		},
		{
			name: "rewrite of the applied removal with a new CID, code and reason", setup: standRemoval(time.Hour),
			deliver: func(t *testing.T, e env) error {
				return e.f.deliverPostAt("update", posts.RemovalCollection, e.comment.SubjectRkey, rosterHeadTwoRev,
					inheritedRewriteCID, commentRemovalBody(e.comment, "off-topic", inheritedRewriteReason, recordTime(e.now)), e.now)
			},
			want: []wantContentRow{commentInheritedRemovedFirst}, removed: true,
		},
		{
			name: "removal record from a community the comment is not in",
			setup: func(t *testing.T, e env) {
				insertRosterCommunity(t, e.f.db, postDBUnhostedCommunity, "rosterbridged.test", false)
			},
			deliver: func(t *testing.T, e env) error {
				event := postStandEventIn(postDBUnhostedCommunity, "create", posts.RemovalCollection, e.comment.SubjectRkey,
					rosterHeadOneRev, inheritedRemovalCID, removal(e, time.Hour))
				event.TimeUS = e.now.UnixMicro()
				return e.f.deliverPost(event)
			},
			want: []wantContentRow{},
		},
		{
			name: "restore event 8 days old lifting a fresh removal", setup: standRemoval(time.Hour), deliver: restoreAt(8 * day),
			want: []wantContentRow{commentInheritedRemovedFirst},
		},
		{
			name: "restore event before activation lifting a fresh removal", activationAge: 2 * day,
			setup: standRemoval(time.Hour), deliver: restoreAt(3 * day),
			want: []wantContentRow{commentInheritedRemovedFirst},
		},
		{
			name: "fresh restore lifting a removal 8 days old", setup: standRemoval(8 * day), deliver: restoreAt(0),
			want: []wantContentRow{commentInheritedRestoredAfterFirst},
		},
		{
			name: "removal whose notification write fails", deliver: removeAt(time.Hour, 0), fail: true,
			want: []wantContentRow{},
		},
		{
			name: "restore whose notification write fails", setup: standRemoval(8 * day), deliver: restoreAt(0), fail: true,
			want: []wantContentRow{}, removed: true,
		},
		{
			name: "removal redelivered", deliver: removeAt(time.Hour, 0), redeliver: true,
			want: []wantContentRow{commentInheritedRemovedFirst}, removed: true,
		},
		{
			name: "restore redelivered", setup: standRemoval(8 * day), deliver: restoreAt(0), redeliver: true,
			want: []wantContentRow{commentInheritedRestoredAfterFirst},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityCommentDBFixture(t)
			comment := f.seedThread(t).Comment
			now := f.databaseNow(t)
			activationAge := 30 * day
			if row.activationAge != 0 {
				activationAge = row.activationAge
			}
			f.setNotificationActivation(t, now.Add(-activationAge))
			e := env{f: f, comment: comment, now: now}
			if row.setup != nil {
				row.setup(t, e)
			}
			actionsBefore := f.commentActions(t, comment.URI)
			instanceRows := f.commentInstanceContentNotifications(t)
			if row.fail {
				failModerationNotifications(t, f.db, postDBAuthor)
			}

			err := row.deliver(t, e)

			if row.fail {
				require.Error(t, err, "the forced notification failure fails the event")
				assert.Equal(t, actionsBefore, f.commentActions(t, comment.URI), "no action is logged")
			} else {
				require.NoError(t, err, "the consumer applies the event")
			}
			assert.Equal(t, f.wantCommentCommunityNotifications(t, row.want), f.commentCommunityContentNotifications(t),
				"the author's community rows")
			active, _ := f.commentDecision(t, comment.URI)
			assert.Equal(t, row.removed, active, "whether the community's removal decision is active")
			if row.instanceRow {
				assert.Len(t, instanceRows, 1, "the instance removal's row")
				assert.Equal(t, instanceRows, f.commentInstanceContentNotifications(t), "the instance row stays as it was")
			}
			if !row.redeliver {
				return
			}

			require.NoError(t, row.deliver(t, e), "the redelivery applies")

			assert.Equal(t, f.wantCommentCommunityNotifications(t, row.want), f.commentCommunityContentNotifications(t),
				"the redelivery writes no second row")
		})
	}
}

// indexCommentAlphaUnder hands the author's create of commentAlphaURI
// replying to parentURI (in post's thread) to the production comment
// consumer, which applies the comment's held removals, and returns its error.
func (f *communityCommentDBFixture) indexCommentAlphaUnder(post seededCommunityPost, parentURI, parentCID string) error {
	return f.comments.HandleEvent(context.Background(), &jetstream.JetstreamEvent{
		Kind: "commit", Did: postDBAuthor, TimeUS: time.Now().UnixMicro(),
		Commit: &jetstream.CommitEvent{
			Rev: "3kcommentrev01", Operation: "create", Collection: moderation.CommentCollection,
			RKey: commentDBAlphaRkey, CID: commentAlphaCID, Record: map[string]any{
				"$type":   moderation.CommentCollection,
				"content": commentDBContent,
				"reply": map[string]any{
					"root":   map[string]any{"uri": post.URI, "cid": post.CID},
					"parent": map[string]any{"uri": parentURI, "cid": parentCID},
				},
				"createdAt": "2026-11-12T08:00:00Z",
			},
		},
	})
}

// C4: a removal record for a comment not yet indexed is held and notifies
// nobody when logged; its application once the comment (or the thread's
// post) is indexed writes one row with the stored code and reason when the
// stored createdAt is fresh at application. A held removal stale by then, a
// held echo of the instance outbox's record and a held row from before
// migration 117 (no stored createdAt) write nothing. A forced write failure
// fails the application and leaves the removal held; a second reconcile
// writes nothing.
func TestCommunityCommentRemovalNotificationDB_DelayedApplication(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	type env struct {
		f    *communityCommentDBFixture
		post seededCommunityPost
		now  time.Time
	}
	comment := seededCommunityComment{URI: commentAlphaURI, CID: commentAlphaCID, SubjectRkey: posts.SubjectRkey(commentAlphaURI)}
	holdRemoval := func(createdAge time.Duration) func(t *testing.T, e env) {
		return func(t *testing.T, e env) {
			require.NoError(t, e.f.deliverPostAt("create", posts.RemovalCollection, comment.SubjectRkey, rosterHeadOneRev,
				inheritedRemovalCID, commentRemovalBody(comment, "spam", commentRemovalReason, recordTime(e.now.Add(-createdAge))), e.now),
				"fixture: the removal record is indexed")
			require.Equal(t, "held", e.f.commentRemovalState(t, comment.URI), "fixture: the removal is held")
		}
	}
	shiftHeldCreatedAt := func(t *testing.T, e env, expression string) {
		_, err := e.f.db.Exec(`UPDATE community_comment_removals SET record_created_at = `+expression+`
			WHERE repository_did = $1 AND subject_uri = $2`, rosterCommunity, comment.URI)
		require.NoError(t, err, "fixture: the held row's stored createdAt")
	}
	indexComment := func(_ *testing.T, e env) error {
		return e.f.indexCommentAlphaUnder(e.post, e.post.URI, e.post.CID)
	}
	reconcileComment := func(_ *testing.T, e env) error {
		return e.f.commentRemovalRepository().ApplyHeldForComment(context.Background(), comment.URI)
	}

	for _, row := range []struct {
		name string
		// unindexedPost: the thread's post is indexed by apply, not before.
		unindexedPost bool
		setup         func(t *testing.T, e env)
		apply         func(t *testing.T, e env) error
		fail          bool
		want          []wantContentRow
		// state is the removal row's state after apply.
		state string
	}{
		{
			name: "held 1 day, applied when its comment is indexed", setup: holdRemoval(day), apply: indexComment,
			want: []wantContentRow{commentInheritedRemovedFirst}, state: "applied",
		},
		{
			name: "held 1 day, applied when its thread's post is indexed", unindexedPost: true,
			setup: func(t *testing.T, e env) {
				holdRemoval(day)(t, e)
				require.NoError(t, e.f.indexCommentAlphaUnder(e.post, e.post.URI, e.post.CID), "fixture: the comment is indexed")
				require.Equal(t, "held", e.f.commentRemovalState(t, comment.URI), "fixture: the post is not indexed yet")
			},
			apply: func(t *testing.T, e env) error {
				e.f.indexAcceptedPost(t, rosterCommunity, postDBAlpha)
				return e.f.commentRemovalRepository().ApplyHeldForRoot(context.Background(), e.post.URI)
			},
			want: []wantContentRow{commentInheritedRemovedFirst}, state: "applied",
		},
		{
			name: "held at 6 days old, applied 2 days later",
			setup: func(t *testing.T, e env) {
				holdRemoval(6*day)(t, e)
				shiftHeldCreatedAt(t, e, `record_created_at - interval '2 days'`)
			},
			apply: indexComment, want: []wantContentRow{}, state: "applied",
		},
		{
			name: "held row from before migration 117",
			setup: func(t *testing.T, e env) {
				holdRemoval(day)(t, e)
				shiftHeldCreatedAt(t, e, `NULL`)
			},
			apply: indexComment, want: []wantContentRow{}, state: "applied",
		},
		{
			// The instance removes the indexed comment; the outbox's record
			// arrives while the comment's parent is a dangling reply, so it is
			// held, then applies when the parent resolves again.
			name: "held echo of the instance outbox's record",
			setup: func(t *testing.T, e env) {
				require.NoError(t, indexComment(t, e), "fixture: the comment is indexed")
				instance := e.f.instanceModeration(t)
				e.f.setCommitHead(coexistHeadOne)
				e.f.setCommentRemovalWriteCID(comment, coexistInstanceRemovalCID)
				instance.removeContent(t, seededCommunityPost{URI: comment.URI, CID: comment.CID}, "comment-held-instance-remove")
				standing := e.f.standRecord(posts.RemovalCollection, comment.SubjectRkey)
				require.NotNil(t, standing, "fixture: the outbox wrote the community's removal record")
				_, err := e.f.db.Exec(`UPDATE comments SET parent_uri = $2 WHERE uri = $1`, comment.URI, commentInheritedDanglingParentURI)
				require.NoError(t, err)
				require.NoError(t, e.f.deliverPostAt("create", posts.RemovalCollection, comment.SubjectRkey, coexistHeadOne.Rev,
					standing.CID, standing.Value, e.now), "fixture: the outbox's record is indexed")
				require.Equal(t, "held", e.f.commentRemovalState(t, comment.URI), "fixture: the echo is held")
			},
			apply: func(t *testing.T, e env) error {
				_, err := e.f.db.Exec(`UPDATE comments SET parent_uri = $2 WHERE uri = $1`, comment.URI, e.post.URI)
				require.NoError(t, err)
				return reconcileComment(t, e)
			},
			want: []wantContentRow{}, state: "applied",
		},
		{
			name: "application whose notification write fails", setup: holdRemoval(day), apply: indexComment, fail: true,
			want: []wantContentRow{}, state: "held",
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newCommunityCommentDBFixture(t)
			now := f.databaseNow(t)
			f.setNotificationActivation(t, now.Add(-30*day))
			post := seededCommunityPost{URI: "at://" + postDBAuthor + "/" + moderation.PostV2Collection + "/" + postDBAlpha.RKey, CID: postDBAlpha.CID}
			if !row.unindexedPost {
				post = f.seedAcceptedPost(t, postDBAlpha)
			}
			e := env{f: f, post: post, now: now}
			row.setup(t, e)
			assert.Empty(t, f.commentCommunityContentNotifications(t), "logging the held removal writes no row")
			if row.fail {
				failModerationNotifications(t, f.db, postDBAuthor)
			}

			err := row.apply(t, e)

			if row.fail {
				require.Error(t, err, "the forced notification failure fails the application")
			} else {
				require.NoError(t, err, "the held removal is applied")
			}
			assert.Equal(t, f.wantCommentCommunityNotifications(t, row.want), f.commentCommunityContentNotifications(t),
				"the author's community rows")
			assert.Equal(t, row.state, f.commentRemovalState(t, comment.URI), "the removal's state")
			if row.fail {
				return
			}

			require.NoError(t, reconcileComment(t, e), "a second reconcile")

			assert.Equal(t, f.wantCommentCommunityNotifications(t, row.want), f.commentCommunityContentNotifications(t),
				"a second reconcile writes no row")
		})
	}
}

// Moved: an applied inherited removal whose comment is re-created under
// rosterbeta's post is demoted by an actorless subject-moved retract-removal,
// and re-applied by a subject-moved apply-removal when the comment comes back
// under rosteralpha's post. Neither system action writes a row: the original
// contentRemoved stays the author's only row at each step.
func TestCommunityCommentRemovalNotificationDB_MovedCommentWritesNoNewRow(t *testing.T) {
	t.Parallel()
	f := newCommunityCommentDBFixture(t)
	thread := f.seedThread(t)
	comment := thread.Comment
	now := f.databaseNow(t)
	f.setNotificationActivation(t, now.Add(-30*24*time.Hour))
	require.NoError(t, f.deliverPostAt("create", posts.RemovalCollection, comment.SubjectRkey, rosterHeadOneRev, inheritedRemovalCID,
		commentRemovalBody(comment, "spam", commentRemovalReason, recordTime(now.Add(-time.Hour))), now),
		"the inherited removal applies")
	want := []wantContentRow{commentInheritedRemovedFirst}
	assert.Equal(t, f.wantCommentCommunityNotifications(t, want), f.commentCommunityContentNotifications(t),
		"the inherited removal writes its row")

	insertRosterCommunity(t, f.db, rosterBeta, "rosterbeta.test", true)
	betaPost := f.indexAcceptedPost(t, rosterBeta, postDBSeedFor("3kpostbeta1"))
	moveTo := func(post seededCommunityPost) {
		t.Helper()
		_, err := f.db.Exec(`UPDATE comments SET root_uri = $2, root_cid = $3, parent_uri = $2, parent_cid = $3 WHERE uri = $1`,
			comment.URI, post.URI, post.CID)
		require.NoError(t, err)
		require.NoError(t, f.commentRemovalRepository().ApplyHeldForComment(context.Background(), comment.URI),
			"the re-created comment's removals are reconciled")
	}

	moveTo(betaPost)

	require.Equal(t, "held", f.commentRemovalState(t, comment.URI), "fixture: the removal is demoted")
	require.Len(t, f.commentCommunityActionIDs(t, comment.URI), 2, "fixture: the subject-moved retract-removal is logged")
	assert.Equal(t, f.wantCommentCommunityNotifications(t, want), f.commentCommunityContentNotifications(t),
		"the demotion writes no row")

	moveTo(thread.Post)

	require.Equal(t, "applied", f.commentRemovalState(t, comment.URI), "fixture: the removal is re-applied")
	require.Len(t, f.commentCommunityActionIDs(t, comment.URI), 3, "fixture: the subject-moved apply-removal is logged")
	assert.Equal(t, f.wantCommentCommunityNotifications(t, want), f.commentCommunityContentNotifications(t),
		"the re-application writes no row")
}
