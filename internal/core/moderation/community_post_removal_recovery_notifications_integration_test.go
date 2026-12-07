//go:build integration

package moderation_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/notifications"
	"Coves/internal/core/posts"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
)

// Community post removal and restore notifications written by recovery: the
// expired-intent sweep completing a lost removal or restore (P4), and the
// local completion of a restore whose removal delete the firehose indexed
// first, attributing the actorless restore (P5).

// P4: M's removal or restore commits with its response lost and no retry or
// firehose copy arrives. The expired-intent sweep completes the intent with
// one row naming M; a second sweep and the commit's late firehose copy (a
// removal completed at its guard rev reaching applyIndexedRemovalTx) write
// nothing more. A forced write failure fails the sweep and leaves the intent
// open and the admission as it was. A removal recovered at its guard rev by
// the writer's re-read (commit then 500) and then copied by the firehose
// writes exactly one row.
func TestCommunityPostRemovalNotificationDB_RecoveryCompletesTheIntent(t *testing.T) {
	t.Parallel()
	sweep := func(t *testing.T, f *communityPostDBFixture, _ seededCommunityPost) error {
		f.pastIntentExpiry()
		_, err := f.service.SweepExpiredIntents(context.Background())
		return err
	}
	sweepAgain := func(t *testing.T, f *communityPostDBFixture, _ seededCommunityPost) {
		swept, err := f.service.SweepExpiredIntents(context.Background())
		require.NoError(t, err, "the second sweep runs")
		assert.Zero(t, swept, "the second sweep finds no open intent")
	}
	removalCopy := func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
		body := moderatorRemovalRecordBody(post, rosterModerator, "spam", postDBRemovalReason, postDBIntentCreatedAt)
		f.deliverRemovalCommit(t, post, rosterHeadOneRev, recordCIDOf(t, body), body)
	}
	for _, row := range []struct {
		name  string
		setup func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost)
		act   func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) error
		fail  bool
		// after runs once the act is checked and must change nothing.
		after []func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost)
		want  postRemovalNotificationOutcome
	}{
		{
			name: "lost removal swept, then swept again and copied by the firehose",
			setup: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
				loseRemoval(t, f, post, "spam")
			},
			act: sweep, after: []func(*testing.T, *communityPostDBFixture, seededCommunityPost){sweepAgain, removalCopy},
			want: postRemovalNotificationOutcome{
				rows: []wantContentRow{removedByModerator}, status: posts.AdmissionStatusRemoved, version: 2,
			},
		},
		{
			name: "lost restore swept, then swept again",
			setup: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
				loseRestore(t, f, post, "spam")
			},
			act: sweep, after: []func(*testing.T, *communityPostDBFixture, seededCommunityPost){sweepAgain},
			want: postRemovalNotificationOutcome{
				rows:   []wantContentRow{removedByModerator, restoredByModerator},
				status: posts.AdmissionStatusAccepted, version: 3,
			},
		},
		{
			name: "lost removal whose notification write fails",
			setup: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
				loseRemoval(t, f, post, "spam")
			},
			act: sweep, fail: true,
			want: postRemovalNotificationOutcome{
				err: true, rows: []wantContentRow{}, status: posts.AdmissionStatusAccepted, version: 1, openIntents: 1,
			},
		},
		{
			name: "lost restore whose notification write fails",
			setup: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
				loseRestore(t, f, post, "spam")
			},
			act: sweep, fail: true,
			want: postRemovalNotificationOutcome{
				err: true, rows: []wantContentRow{removedByModerator}, status: posts.AdmissionStatusRemoved, version: 2,
				openIntents: 1,
			},
		},
		{
			// The author's edit is indexed while the post is removed, so the
			// restore's acceptance (pinning the CID M restored) lifts the
			// removal into pending_reacceptance.
			name: "lost restore swept after an author edit",
			setup: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
				loseRestore(t, f, post, "spam")
				result, err := postgres.NewAdmissionRepository(f.db, fixtures.ModerationOutcomeGates(t)).UpsertPending(
					context.Background(), posts.UpsertPendingCommand{
						CommunityDID: rosterCommunity, PostURI: post.URI, EvaluatedCID: "bafyreipostalphaeditedaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					})
				require.NoError(t, err, "fixture: the author's edit is indexed")
				require.Equal(t, posts.AdmissionStatusRemoved, result.Admission.Status, "fixture: the post stays removed")
			},
			act: sweep,
			want: postRemovalNotificationOutcome{
				rows:   []wantContentRow{removedByModerator, restoredByModerator},
				status: posts.AdmissionStatusPendingReacceptance, version: 3,
			},
		},
		{
			name: "removal recovered at its guard rev, then copied by the firehose",
			act: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) error {
				f.setRemovalWriteCID(post, recordCIDOf(t,
					moderatorRemovalRecordBody(post, rosterModerator, "spam", postDBRemovalReason, postDBIntentCreatedAt)))
				f.repo.applyThenErr = fmt.Errorf("applyWrites: %w", pds.ErrServerError)
				_, err := f.removePost(rosterModerator, post.URI, "spam", postDBRemovalReason, postDBSeededVersion, "remove-post-1")
				require.Equal(t, []storedIntent{{State: "completed", CommitRev: rosterHeadZeroRev}}, f.intents(t),
					"fixture: the intent completes at its guard rev")
				return err
			},
			after: []func(*testing.T, *communityPostDBFixture, seededCommunityPost){removalCopy},
			want: postRemovalNotificationOutcome{
				rows: []wantContentRow{removedByModerator}, status: posts.AdmissionStatusRemoved, version: 2,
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

			err := row.act(t, f, post)

			assertPostRemovalNotificationOutcome(t, f, post, err, row.want)
			if row.fail {
				assert.Equal(t, actionsBefore, f.postActions(t), "no action is logged")
			}
			for _, after := range row.after {
				after(t, f, post)
				assertPostRemovalNotificationOutcome(t, f, post, nil, row.want)
			}
		})
	}
}

// recoverRemovalAfterItsAcceptanceDelete has M's removal commit at head one
// with its response lost, the commit's acceptance delete reach the post
// consumer first, and a same-key retry complete the intent at its guard rev:
// the removal record is indexed and M's action logged, but the admission
// change is refused as older than the indexed delete, so the post is pending
// and nobody is notified yet.
func recoverRemovalAfterItsAcceptanceDelete(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
	t.Helper()
	f.setNotificationActivation(t, f.databaseNow(t).Add(-30*24*time.Hour))
	loseRemoval(t, f, post, "spam")
	require.NoError(t, f.deliverPost(postStandEvent("delete", posts.AcceptanceCollection, post.SubjectRkey, rosterHeadOneRev, "", nil)),
		"fixture: the acceptance delete is indexed first")
	_, err := f.removePost(rosterModerator, post.URI, "spam", postDBRemovalReason, postDBSeededVersion, "remove-post-1")
	require.NoError(t, err, "fixture: the same-key retry settles the lost commit")
	require.Equal(t, 0, f.openIntents(t), "fixture: the intent completes")
	require.Equal(t, posts.AdmissionStatusPending, f.admission(t, post.URI).Status, "fixture: the removal is refused as older")
	require.Empty(t, moderationNotificationsFor(t, f.db, postDBAuthor, "contentRemoved", "contentRestored"),
		"fixture: the refused completion notifies nobody")
}

// P3 and P4: M's removal recovered at its guard rev after its commit's
// acceptance delete was indexed (recoverRemovalAfterItsAcceptanceDelete)
// takes effect when the commit's removal create reaches the index
// (applyIndexedRemovalTx), which writes the one row naming M; a redelivery
// writes no second row. A forced write failure fails the event and leaves the
// post pending, and the redelivery then writes the row. An external restore
// deleting the record before its copy arrives lifts a removal that never took
// effect and writes nothing.
func TestCommunityPostRemovalNotificationDB_RemovalRecoveredBeforeItsCopy(t *testing.T) {
	t.Parallel()
	removalCopy := func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) error {
		body := moderatorRemovalRecordBody(post, rosterModerator, "spam", postDBRemovalReason, postDBIntentCreatedAt)
		return f.deliverPost(postStandEvent("create", posts.RemovalCollection, post.SubjectRkey, rosterHeadOneRev, recordCIDOf(t, body), body))
	}
	removed := postRemovalNotificationOutcome{
		rows: []wantContentRow{removedByModerator}, status: posts.AdmissionStatusRemoved, version: 2,
	}
	for _, row := range []struct {
		name string
		act  func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) error
		fail bool
		want postRemovalNotificationOutcome
		// replayed is the outcome after act is delivered again (with the
		// forced failure released).
		replayed postRemovalNotificationOutcome
	}{
		{name: "removal copy", act: removalCopy, want: removed, replayed: removed},
		{
			name: "removal copy whose notification write fails", act: removalCopy, fail: true,
			want:     postRemovalNotificationOutcome{err: true, rows: []wantContentRow{}, status: posts.AdmissionStatusPending},
			replayed: removed,
		},
		{
			name: "external restore before the removal copy",
			act: func(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) error {
				event := postStandEvent("delete", posts.RemovalCollection, post.SubjectRkey, rosterHeadTwoRev, "", nil)
				return f.deliverPost(event)
			},
			want:     postRemovalNotificationOutcome{rows: []wantContentRow{}, status: posts.AdmissionStatusPending},
			replayed: postRemovalNotificationOutcome{rows: []wantContentRow{}, status: posts.AdmissionStatusPending},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f, post := newPostRemovalNotificationFixture(t)
			recoverRemovalAfterItsAcceptanceDelete(t, f, post)
			release := func() {}
			if row.fail {
				release = failModerationNotifications(t, f.db, postDBAuthor)
			}

			err := row.act(t, f, post)

			assertPostRemovalNotificationOutcome(t, f, post, err, row.want)
			assert.Empty(t, restoredRows(t, f), "no contentRestored row")
			release()
			assertPostRemovalNotificationOutcome(t, f, post, row.act(t, f, post), row.replayed)
			assert.Empty(t, restoredRows(t, f), "no contentRestored row after the replay")
		})
	}
}

// attributionHeadOne is the head the external removal of the P5 fixture
// commits at.
var attributionHeadOne = pds.LatestCommit{CID: rosterHeadOneCID, Rev: rosterHeadOneRev}

// externalOffTopicRestoreDetail is the moderation_detail of a restore lifting
// the P5 fixture's external off-topic removal, which names no moderator.
func externalOffTopicRestoreDetail() map[string]any {
	return map[string]any{
		"communityDid": "did:plc:rosteralpha", "removalScope": "community",
		"removalCode": "off-topic", "removalReason": "Selling followers",
	}
}

// loseRestoreOfExternalRemoval stands a removal written outside Coves (code
// off-topic, no moderator) at head one, then has M's restore commit at head
// two with its response lost, and the commit's removal delete reach the post
// consumer first (fresh event time): an actorless restore action awaiting M's
// intent, which stays open.
func loseRestoreOfExternalRemoval(t *testing.T, f *communityPostDBFixture, post seededCommunityPost) {
	t.Helper()
	f.setNotificationActivation(t, f.databaseNow(t).Add(-30*24*time.Hour))
	f.standExternalRemoval(t, post, attributionHeadOne, postFirehoseExternalRemovalCID,
		removalRecordBody(post, "off-topic", postDBRemovalReason, postFirehoseExternalCreatedAt))
	f.setCommitHead(pds.LatestCommit{CID: rosterHeadTwoCID, Rev: rosterHeadTwoRev})
	f.setAcceptanceWriteCID(post, recordCIDOf(t, acceptanceRecordBody(post, postDBIntentCreatedAt)))
	f.repo.applyThenErr = errors.New("pds: connection reset by peer")
	_, err := f.restorePost(rosterModerator, post.URI, 2, "restore-post-1")
	require.Error(t, err, "fixture: the restore's response is lost")
	require.Equal(t, 1, f.openIntents(t), "fixture: the restore intent is open")
	require.NoError(t, f.deliverPost(postStandEvent("delete", posts.RemovalCollection, post.SubjectRkey, rosterHeadTwoRev, "", nil)),
		"fixture: the removal delete is indexed first")
	require.Equal(t, 1, f.openIntents(t), "fixture: the restore intent awaits its completion")
}

// restoreActions is rosteralpha's restore actions of the post.
func (f *communityPostDBFixture) restoreActions(t *testing.T) []storedPostAction {
	t.Helper()
	out := []storedPostAction{}
	for _, action := range f.postActions(t) {
		if action.Action == "restore" {
			out = append(out, action)
		}
	}
	return out
}

// restoreActionID is the ID of the post's one restore action.
func (f *communityPostDBFixture) restoreActionID(t *testing.T, post seededCommunityPost) string {
	t.Helper()
	var id string
	require.NoError(t, f.db.QueryRow(`
		SELECT id FROM moderation_actions WHERE scope_community_did = $1 AND subject_uri = $2 AND action = 'restore'
	`, rosterCommunity, post.URI).Scan(&id), "the post has one restore action")
	return id
}

// restoredRows is the author's contentRestored rows.
func restoredRows(t *testing.T, f *communityPostDBFixture) []storedModerationNotification {
	t.Helper()
	return moderationNotificationsFor(t, f.db, postDBAuthor, "contentRestored")
}

// P5: a restore whose removal delete the firehose indexed before M's intent
// completed is logged actorless and writes an actorless contentRestored row.
// The intent's completion (the expired-intent sweep) attributes the action:
// to M, the row stays and names M, and the author's listNotifications serves
// M's profile as the moderator; to the author (a self-restore), the row is
// deleted; to M erased after the actorless row, the row names no moderator.
// A forced failure of the attribution's notification UPDATE or DELETE fails
// the completion and leaves the action unattributed, the intent open and the
// row as it was.
func TestCommunityPostRemovalNotificationDB_AttributionOfAFirehoseFirstRestore(t *testing.T) {
	t.Parallel()
	actorless := func(f *communityPostDBFixture, t *testing.T, post seededCommunityPost) []storedModerationNotification {
		return []storedModerationNotification{postAlphaContentNotification("contentRestored", f.restoreActionID(t, post),
			externalOffTopicRestoreDetail())}
	}
	namingModerator := func(f *communityPostDBFixture, t *testing.T, post seededCommunityPost) []storedModerationNotification {
		detail := externalOffTopicRestoreDetail()
		detail["moderatorDid"] = "did:plc:troublemaker456"
		return []storedModerationNotification{postAlphaContentNotification("contentRestored", f.restoreActionID(t, post), detail)}
	}
	none := func(*communityPostDBFixture, *testing.T, seededCommunityPost) []storedModerationNotification {
		return []storedModerationNotification{}
	}
	attributeToAuthor := func(t *testing.T, f *communityPostDBFixture) {
		_, err := f.db.Exec(`UPDATE community_write_intents SET actor_did = $2 WHERE community_did = $1 AND state = 'open'`,
			rosterCommunity, postDBAuthor)
		require.NoError(t, err, "fixture: the restore intent's actor is the author")
	}
	for _, row := range []struct {
		name string
		// before runs after the actorless row is written and before the
		// completion.
		before func(t *testing.T, f *communityPostDBFixture)
		// failOn is the notification event forced to fail, "" for none.
		failOn string
		// actor is the restore action's actor after the completion, "" when
		// it stays actorless.
		actor string
		want  func(f *communityPostDBFixture, t *testing.T, post seededCommunityPost) []storedModerationNotification
		// listedModerator is the moderator handle the author's listed
		// contentRestored serves, "" when unchecked.
		listedModerator string
	}{
		{
			name:   "attributed to M",
			before: func(t *testing.T, f *communityPostDBFixture) { f.indexUser(t, rosterModerator, "rostermod.test") },
			actor:  rosterModerator, want: namingModerator, listedModerator: "rostermod.test",
		},
		{name: "attributed to the author", before: attributeToAuthor, actor: postDBAuthor, want: none},
		{
			name:   "attributed to M erased after the actorless row",
			before: func(t *testing.T, f *communityPostDBFixture) { f.eraseAccount(t, rosterModerator, "rostermod.test") },
			actor:  rosterModerator, want: actorless,
		},
		{name: "attribution to M whose notification update fails", failOn: "UPDATE", want: actorless},
		{name: "attribution to the author whose notification delete fails", before: attributeToAuthor, failOn: "DELETE", want: actorless},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f, post := newPostRemovalNotificationFixture(t)
			loseRestoreOfExternalRemoval(t, f, post)
			assert.Equal(t, actorless(f, t, post), restoredRows(t, f), "the firehose-first restore writes an actorless row")
			if row.before != nil {
				row.before(t, f)
			}
			if row.failOn != "" {
				failModerationNotificationWrites(t, f.db, postDBAuthor, row.failOn)
			}
			f.pastIntentExpiry()

			_, err := f.service.SweepExpiredIntents(context.Background())

			assert.Equal(t, row.want(f, t, post), restoredRows(t, f), "the author's contentRestored rows")
			if row.failOn != "" {
				require.Error(t, err, "the forced notification failure fails the completion")
				assert.Equal(t, 1, f.openIntents(t), "the intent stays open")
				assert.Equal(t, []storedPostAction{externalPostAction("restore", post.URI, postDBReasonRuleViolation)},
					f.restoreActions(t), "the restore action stays unattributed")
				return
			}
			require.NoError(t, err, "the completion attributes the restore")
			assert.Equal(t, 0, f.openIntents(t), "the intent completes")
			if actions := f.restoreActions(t); assert.Len(t, actions, 1, "one restore action") {
				assert.Equal(t, row.actor, actions[0].ActorDID, "the restore action names the intent's actor")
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
