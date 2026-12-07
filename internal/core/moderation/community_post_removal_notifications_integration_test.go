//go:build integration

package moderation_test

import (
	"database/sql"
	"errors"
	"testing"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community post removal and restore notifications written by local
// completions against real Postgres: the service's own completion (P1) and
// the firehose copy of a commit completing an open intent (P2). The action
// store and the consumer's admission repository carry the instance's
// moderation outcome gates (fixtures.InstanceDID()). Rows are read from the
// notifications table, event IDs from the local moderation_actions rows.

// newPostRemovalNotificationFixture is newCommunityPostDBFixture with the
// post's author an indexed user (no users row is a gate) and postDBAlpha
// seeded.
func newPostRemovalNotificationFixture(t *testing.T) (*communityPostDBFixture, seededCommunityPost) {
	t.Helper()
	f := newCommunityPostDBFixture(t)
	_, err := f.db.Exec(`
		INSERT INTO users (did, handle, pds_url, created_at) VALUES ($1, 'rosterauthor.test', 'https://native.pds.test', NOW())
	`, postDBAuthor)
	require.NoError(t, err)
	return f, f.seedAcceptedPost(t, postDBAlpha)
}

// contentNotifications is the author's contentRemoved and contentRestored
// rows whose event is one of rosteralpha's local post actions, oldest first.
func (f *communityPostDBFixture) contentNotifications(t *testing.T) []storedModerationNotification {
	t.Helper()
	local := map[string]bool{}
	for _, id := range f.localPostActionIDs(t) {
		local[id] = true
	}
	out := []storedModerationNotification{}
	for _, row := range moderationNotificationsFor(t, f.db, postDBAuthor, "contentRemoved", "contentRestored") {
		if local[row.EventID] {
			out = append(out, row)
		}
	}
	return out
}

// localPostActionIDs is the IDs of rosteralpha's local post actions, oldest
// first.
func (f *communityPostDBFixture) localPostActionIDs(t *testing.T) []string {
	t.Helper()
	return f.postActionIDsOf(t, "local")
}

// postActionIDsOf is the IDs of rosteralpha's post actions of origin, oldest
// first.
func (f *communityPostDBFixture) postActionIDsOf(t *testing.T, origin string) []string {
	t.Helper()
	rows, err := f.db.Query(`
		SELECT id FROM moderation_actions
		WHERE scope_community_did = $1 AND origin = $3 AND subject_uri LIKE 'at://%/' || $2 || '/%'
		ORDER BY created_at, id
	`, rosterCommunity, moderation.PostV2Collection, origin)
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

// wantContentRow is an expected row: its reason, the index of its event among
// the local post actions, and its moderation_detail.
type wantContentRow struct {
	reason string
	action int
	detail map[string]any
}

// postAlphaContentNotification is the row a change of postAlphaURI writes:
// subject the post at its CID, no root, actor or record.
func postAlphaContentNotification(reason, eventID string, detail map[string]any) storedModerationNotification {
	return storedModerationNotification{
		Reason: reason, EventID: eventID, SubjectURI: "at://did:plc:rosterauthor/social.coves.community.postv2/3kpostalpha1",
		SubjectCID: sql.NullString{String: "bafyreiapostalphaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Valid: true},
		Detail:     detail,
	}
}

// wantContentNotifications resolves want against the local post actions.
func (f *communityPostDBFixture) wantContentNotifications(t *testing.T, want []wantContentRow) []storedModerationNotification {
	t.Helper()
	ids := f.localPostActionIDs(t)
	out := []storedModerationNotification{}
	for _, row := range want {
		require.Greater(t, len(ids), row.action, "an expected row names a logged local action")
		out = append(out, postAlphaContentNotification(row.reason, ids[row.action], row.detail))
	}
	return out
}

// removalByModeratorDetail is the moderation_detail of M's community removal
// of the post with code and reason, and of the restore lifting it.
func removalByModeratorDetail(code string) map[string]any {
	return map[string]any{
		"communityDid": "did:plc:rosteralpha", "removalScope": "community", "moderatorDid": "did:plc:troublemaker456",
		"removalCode": code, "removalReason": "Selling followers",
	}
}

var (
	removedByModerator  = wantContentRow{reason: "contentRemoved", action: 0, detail: removalByModeratorDetail("spam")}
	restoredByModerator = wantContentRow{reason: "contentRestored", action: 1, detail: removalByModeratorDetail("spam")}
)

// postRemovalNotificationOutcome is what a row of the harness expects after
// its act: an error or not, the author's rows, the admission's status, the
// post's community version (0: not checked, for superseded completions whose
// version this chunk does not change) and the open intents.
type postRemovalNotificationOutcome struct {
	err         bool
	rows        []wantContentRow
	status      posts.AdmissionStatus
	version     int64
	openIntents int
	// localActions is how many local post actions are logged, 0 when
	// unchecked.
	localActions int
}

// assertPostRemovalNotificationOutcome checks want against the fixture.
func assertPostRemovalNotificationOutcome(t *testing.T, f *communityPostDBFixture, post seededCommunityPost, err error, want postRemovalNotificationOutcome) {
	t.Helper()
	if want.err {
		require.Error(t, err, "the forced notification failure fails the completion")
	} else {
		require.NoError(t, err)
	}
	assert.Equal(t, f.wantContentNotifications(t, want.rows), f.contentNotifications(t), "the author's rows")
	assert.Equal(t, want.status, f.admission(t, post.URI).Status, "the admission's status")
	if want.version != 0 {
		assert.EqualValues(t, want.version, f.postVersion(t, post.URI), "the post's community version")
	}
	assert.Equal(t, want.openIntents, f.openIntents(t), "the open intents")
	if want.localActions != 0 {
		assert.Len(t, f.localPostActionIDs(t), want.localActions, "the logged local post actions")
	}
}

// P1: M removes the post with code spam and reason "Selling followers", then
// restores it. Each completion writes one row to the author naming M, the
// community and the removal's code and reason: contentRemoved, then
// contentRestored snapshotting the removal it lifts. A forced write failure
// fails the completion and leaves the admission, version, actions and intent
// as they were. Same-key replays (and the removal's firehose copy) write no
// second row.
func TestCommunityPostRemovalNotificationDB_LocalCompletion(t *testing.T) {
	t.Parallel()
	remove := func(f *communityPostDBFixture, post seededCommunityPost) error {
		_, err := f.removePost(rosterModerator, post.URI, "spam", postDBRemovalReason, postDBSeededVersion, "remove-post-1")
		return err
	}
	restore := func(f *communityPostDBFixture, post seededCommunityPost) error {
		_, err := f.restorePost(rosterModerator, post.URI, 2, "restore-post-1")
		return err
	}
	removeFirst := func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
		require.NoError(t, remove(f, post), "fixture: M removes the post")
		f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
	}
	removalCopy := func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
		f.deliverRemovalCommit(t, post, rosterHeadOneRev, postRemovalWrittenCID,
			moderatorRemovalRecordBody(post, rosterModerator, "spam", postDBRemovalReason, postDBIntentCreatedAt))
	}
	for _, row := range []struct {
		name  string
		setup func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost)
		act   func(f *communityPostDBFixture, post seededCommunityPost) error
		fail  bool
		// replay runs after act and must change nothing.
		replay func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost)
		want   postRemovalNotificationOutcome
	}{
		{
			name: "removal", act: remove,
			want: postRemovalNotificationOutcome{
				rows: []wantContentRow{removedByModerator}, status: posts.AdmissionStatusRemoved, version: 2,
			},
		},
		{
			name: "restore", setup: removeFirst, act: restore,
			want: postRemovalNotificationOutcome{
				rows:   []wantContentRow{removedByModerator, restoredByModerator},
				status: posts.AdmissionStatusAccepted, version: 3,
			},
		},
		{
			// The restore row names M2, who performed the restore, and
			// snapshots M's lifted removal.
			name: "restore by a second moderator", setup: removeFirst,
			act: func(f *communityPostDBFixture, post seededCommunityPost) error {
				_, err := f.restorePost(rosterSecondModerator, post.URI, 2, "restore-post-1")
				return err
			},
			want: postRemovalNotificationOutcome{
				rows: []wantContentRow{removedByModerator, {reason: "contentRestored", action: 1, detail: map[string]any{
					"communityDid": "did:plc:rosteralpha", "removalScope": "community", "moderatorDid": "did:plc:rostermodtwo",
					"removalCode": "spam", "removalReason": "Selling followers",
				}}},
				status: posts.AdmissionStatusAccepted, version: 3,
			},
		},
		{
			// M changes the removal's code: a second removal of a removed
			// post is logged but notifies nobody.
			name: "removal of a removed post with another code", setup: removeFirst,
			act: func(f *communityPostDBFixture, post seededCommunityPost) error {
				_, err := f.removePost(rosterModerator, post.URI, "off-topic", postDBRemovalReason, 2, "remove-post-2")
				return err
			},
			want: postRemovalNotificationOutcome{
				rows: []wantContentRow{removedByModerator}, status: posts.AdmissionStatusRemoved, version: 3, localActions: 2,
			},
		},
		{
			name: "removal replayed by key and by its firehose copy", act: remove,
			replay: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
				require.NoError(t, remove(f, post), "the same-key removal replays")
				removalCopy(t, f, post)
			},
			want: postRemovalNotificationOutcome{
				rows: []wantContentRow{removedByModerator}, status: posts.AdmissionStatusRemoved, version: 2,
			},
		},
		{
			name: "restore replayed by key", setup: removeFirst, act: restore,
			replay: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
				require.NoError(t, restore(f, post), "the same-key restore replays")
			},
			want: postRemovalNotificationOutcome{
				rows:   []wantContentRow{removedByModerator, restoredByModerator},
				status: posts.AdmissionStatusAccepted, version: 3,
			},
		},
		{
			name: "removal whose notification write fails", act: remove, fail: true,
			want: postRemovalNotificationOutcome{
				err: true, rows: []wantContentRow{}, status: posts.AdmissionStatusAccepted, version: 1, openIntents: 1,
			},
		},
		{
			name: "restore whose notification write fails", setup: removeFirst, act: restore, fail: true,
			want: postRemovalNotificationOutcome{
				err: true, rows: []wantContentRow{removedByModerator}, status: posts.AdmissionStatusRemoved, version: 2,
				openIntents: 1,
			},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f, post := newPostRemovalNotificationFixture(t)
			if row.setup != nil {
				row.setup(t, f, post)
			}
			actionsBefore := f.postActions(t)
			if row.fail {
				failModerationNotifications(t, f.db, postDBAuthor)
			}

			err := row.act(f, post)

			assertPostRemovalNotificationOutcome(t, f, post, err, row.want)
			if row.fail {
				assert.Equal(t, actionsBefore, f.postActions(t), "no action is logged")
			}
			if row.replay != nil {
				row.replay(t, f, post)
				assertPostRemovalNotificationOutcome(t, f, post, nil, row.want)
			}
		})
	}
}

// loseRemoval has M's removal of the post commit at head one with its
// response lost, leaving the intent open.
func loseRemoval(t *testing.T, f *communityPostDBFixture, post seededCommunityPost, code string) {
	t.Helper()
	f.setRemovalWriteCID(post, recordCIDOf(t, moderatorRemovalRecordBody(post, rosterModerator, code, postDBRemovalReason, postDBIntentCreatedAt)))
	f.repo.applyThenErr = errors.New("pds: connection reset by peer")
	_, err := f.removePost(rosterModerator, post.URI, code, postDBRemovalReason, postDBSeededVersion, "remove-post-1")
	require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "fixture: the removal's response is lost")
	require.Equal(t, 1, f.openIntents(t), "fixture: the removal intent is open")
}

// loseRestore has M remove the post with code at head one, then M's restore
// commit at head two with its response lost, leaving the restore intent open.
func loseRestore(t *testing.T, f *communityPostDBFixture, post seededCommunityPost, code string) {
	t.Helper()
	_, err := f.removePost(rosterModerator, post.URI, code, postDBRemovalReason, postDBSeededVersion, "remove-post-1")
	require.NoError(t, err, "fixture: M removes the post")
	f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
	f.setAcceptanceWriteCID(post, recordCIDOf(t, acceptanceRecordBody(post, postDBIntentCreatedAt)))
	f.repo.applyThenErr = errors.New("pds: connection reset by peer")
	_, err = f.restorePost(rosterModerator, post.URI, 2, "restore-post-1")
	require.ErrorIs(t, err, moderation.ErrModerationUnavailable, "fixture: the restore's response is lost")
	require.Equal(t, 1, f.openIntents(t), "fixture: the restore intent is open")
}

// deliverLostRemovalCopy hands the removal create of M's lost commit at head
// one to the post consumer (applyRemovalRecordTx completing the intent), then
// its acceptance delete. It returns the first error.
func deliverLostRemovalCopy(t *testing.T, f *communityPostDBFixture, post seededCommunityPost, code string) error {
	t.Helper()
	body := moderatorRemovalRecordBody(post, rosterModerator, code, postDBRemovalReason, postDBIntentCreatedAt)
	cid := recordCIDOf(t, body)
	if err := f.deliverPost(postStandEvent("create", posts.RemovalCollection, post.SubjectRkey, rosterHeadOneRev, cid, body)); err != nil {
		return err
	}
	return f.deliverPost(postStandEvent("delete", posts.AcceptanceCollection, post.SubjectRkey, rosterHeadOneRev, "", nil))
}

// deliverLostRestoreCopy hands M's lost restore commit at head two to the
// post consumer acceptance first (completeRestoreByAcceptanceTx completing
// the intent), then its removal delete. It returns the first error.
func deliverLostRestoreCopy(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) error {
	t.Helper()
	body := acceptanceRecordBody(post, postDBIntentCreatedAt)
	if err := f.deliverPost(postStandEvent("create", posts.AcceptanceCollection, post.SubjectRkey, rosterHeadTwoRev,
		recordCIDOf(t, body), body)); err != nil {
		return err
	}
	return f.deliverPost(postStandEvent("delete", posts.RemovalCollection, post.SubjectRkey, rosterHeadTwoRev, "", nil))
}

// P2: M's removal or restore commits with its response lost and the commit's
// firehose copy completes the open intent: one row naming the intent's actor
// M, and a redelivery writes no second row. An author restricted by this
// instance gets no row and the removal still applies; a self-removal intent
// (its actor the author) writes no row and the removal applies. A forced
// write failure fails the event and leaves the admission, version and intent
// as they were. A completion superseded by a newer change the index already
// applied (a removal copy after an external restore, a restore's acceptance
// copy after a newer external removal) logs M's action and writes no row for
// it.
func TestCommunityPostRemovalNotificationDB_FirehoseCompletesTheIntent(t *testing.T) {
	t.Parallel()
	loseSpamRemoval := func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
		loseRemoval(t, f, post, "spam")
	}
	removalCopy := func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) error {
		return deliverLostRemovalCopy(t, f, post, "spam")
	}
	for _, row := range []struct {
		name    string
		setup   func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost)
		deliver func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) error
		fail    bool
		// actor is the DID the first local action names, "" when unchecked.
		actor string
		want  postRemovalNotificationOutcome
	}{
		{
			name: "removal", setup: loseSpamRemoval, deliver: removalCopy, actor: rosterModerator,
			want: postRemovalNotificationOutcome{
				rows: []wantContentRow{removedByModerator}, status: posts.AdmissionStatusRemoved, version: 2,
			},
		},
		{
			name: "restore completed from its acceptance",
			setup: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
				loseRestore(t, f, post, "spam")
			},
			deliver: deliverLostRestoreCopy, actor: rosterModerator,
			want: postRemovalNotificationOutcome{
				rows:   []wantContentRow{removedByModerator, restoredByModerator},
				status: posts.AdmissionStatusAccepted, version: 3,
			},
		},
		{
			name: "removal of an author restricted by this instance",
			setup: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
				restrictAccountByInstance(t, f.db, postDBAuthor)
				loseSpamRemoval(t, f, post)
			},
			deliver: removalCopy, actor: rosterModerator,
			want: postRemovalNotificationOutcome{
				rows: []wantContentRow{}, status: posts.AdmissionStatusRemoved, version: 2,
			},
		},
		{
			name: "self-removal intent",
			setup: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
				loseSpamRemoval(t, f, post)
				_, err := f.db.Exec(`UPDATE community_write_intents SET actor_did = $2 WHERE community_did = $1 AND state = 'open'`,
					rosterCommunity, postDBAuthor)
				require.NoError(t, err, "fixture: the intent's actor is the author")
			},
			deliver: removalCopy, actor: postDBAuthor,
			want: postRemovalNotificationOutcome{
				rows: []wantContentRow{}, status: posts.AdmissionStatusRemoved, version: 2,
			},
		},
		{
			name: "removal whose notification write fails", setup: loseSpamRemoval, deliver: removalCopy, fail: true,
			want: postRemovalNotificationOutcome{
				err: true, rows: []wantContentRow{}, status: posts.AdmissionStatusAccepted, version: 1, openIntents: 1,
			},
		},
		{
			name: "restore whose notification write fails",
			setup: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
				loseRestore(t, f, post, "spam")
			},
			deliver: deliverLostRestoreCopy, fail: true,
			want: postRemovalNotificationOutcome{
				err: true, rows: []wantContentRow{removedByModerator}, status: posts.AdmissionStatusRemoved, version: 2,
				openIntents: 1,
			},
		},
		{
			name: "removal copy superseded by an external restore",
			setup: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
				loseSpamRemoval(t, f, post)
				rewrite := removalRecordBody(post, "off-topic", postDBRemovalReason, postFirehoseExternalCreatedAt)
				f.repo.setPostRecord(posts.RemovalCollection, post.SubjectRkey, postFirehoseExternalRemovalCID, rewrite)
				f.repo.landCommit(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
				require.NoError(t, f.deliverPost(postStandEvent("update", posts.RemovalCollection, post.SubjectRkey,
					rosterHeadTwoRev, postFirehoseExternalRemovalCID, rewrite)))
				f.repo.mu.Lock()
				delete(f.repo.records, posts.RemovalCollection+"/"+post.SubjectRkey)
				f.repo.mu.Unlock()
				f.repo.setPostRecord(posts.AcceptanceCollection, post.SubjectRkey, postFirehoseExternalAcceptanceCID,
					acceptanceRecordBody(post, postDBIntentCreatedAt))
				f.repo.landCommit(pds.LatestCommit{CID: postFirehoseHeadThreeCID, Rev: rosterHeadThreeRev})
				f.deliverRestoreCommitIn(t, rosterCommunity, post, rosterHeadThreeRev, postFirehoseExternalAcceptanceCID, false)
				require.Equal(t, posts.AdmissionStatusAccepted, f.admission(t, post.URI).Status,
					"fixture: the external restore is indexed")
			},
			deliver: removalCopy, actor: rosterModerator,
			want: postRemovalNotificationOutcome{
				rows: []wantContentRow{}, status: posts.AdmissionStatusAccepted,
			},
		},
		{
			name: "restore copy superseded by a newer external removal",
			setup: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
				loseRestore(t, f, post, "spam")
				f.standExternalRemoval(t, post, pds.LatestCommit{CID: postFirehoseHeadThreeCID, Rev: rosterHeadThreeRev},
					postFirehoseExternalRemovalCID, removalRecordBody(post, "doxing", postDBRemovalReason, postFirehoseExternalCreatedAt))
			},
			deliver: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) error {
				body := acceptanceRecordBody(post, postDBIntentCreatedAt)
				return f.deliverPost(postStandEvent("create", posts.AcceptanceCollection, post.SubjectRkey, rosterHeadTwoRev,
					recordCIDOf(t, body), body))
			},
			actor: rosterModerator,
			want: postRemovalNotificationOutcome{
				rows: []wantContentRow{removedByModerator}, status: posts.AdmissionStatusRemoved,
			},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f, post := newPostRemovalNotificationFixture(t)
			row.setup(t, f, post)
			actionsBefore := f.postActions(t)
			if row.fail {
				failModerationNotifications(t, f.db, postDBAuthor)
			}

			err := row.deliver(t, f, post)

			assertPostRemovalNotificationOutcome(t, f, post, err, row.want)
			if row.fail {
				assert.Equal(t, actionsBefore, f.postActions(t), "no action is logged")
				return
			}
			if row.actor != "" {
				var local []storedPostAction
				for _, action := range f.postActions(t) {
					if action.Origin == "local" {
						local = append(local, action)
					}
				}
				require.NotEmpty(t, local, "the copy logs a local action")
				assert.Equal(t, row.actor, local[0].ActorDID, "the first local action names the intent's actor")
			}

			require.NoError(t, row.deliver(t, f, post), "the redelivery applies")

			assertPostRemovalNotificationOutcome(t, f, post, nil, row.want)
		})
	}
}
