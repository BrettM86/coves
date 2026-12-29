//go:build integration

package jetstream

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/comments"
	"Coves/internal/core/communities"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func trustServerBanBridge(t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), "INSERT INTO server_ban_bridges (authority_did,endpoint,registrable_domain) VALUES ($1,'https://bridge.test','bridge.test')", fixtures.InstanceDID())
	require.NoError(t, err)
}

func TestServerBanMembership(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := t.Context()
	const (
		alice     = "did:plc:alice"
		bob       = "did:plc:bob"
		native    = "did:plc:native"
		community = "did:plc:bridgegroup"
		foreign   = "did:web:other.test"
	)
	local := fixtures.InstanceDID()
	check := func(authority, did string, want bool) {
		t.Helper()
		ban, err := postgres.NewAccountBanReader(db, authority).ActiveBan(ctx, did)
		require.NoError(t, err)
		assert.Equal(t, want, ban.InForce(time.Now()), "%s on %s", did, authority)
	}
	seedVerifiedActor(t, db, alice, "alice.bridge.test", bridgedTestPDS)
	seedVerifiedActor(t, db, bob, "bob.bridge.test", bridgedTestPDS)
	seedVerifiedActor(t, db, native, "handle.bridge.test", "https://native.example")
	insertBridgedCommunity(t, db, community, "group.bridge.test", alice)
	seedVerifiedActor(t, db, community, "writer.example.net", bridgedTestPDS)
	_, err := db.ExecContext(ctx, "UPDATE users SET origin=CASE WHEN did=$1 THEN 'lemmy.world' ELSE 'Lemmy.ML.' END, origin_username=handle", bob)
	require.NoError(t, err)
	liftOrigin := fixtures.ServerBan(t, db, local, "activitypub", "lemmy.ml")
	check(local, alice, false)
	trustServerBanBridge(t, db)
	check(local, alice, true)
	check(local, bob, false)
	check(local, native, false)
	check(foreign, alice, false)
	seedVerifiedActor(t, db, alice, "offdomain.example", bridgedTestPDS)
	check(local, alice, false)
	seedVerifiedActor(t, db, alice, "alice.bridge.test", bridgedTestPDS)
	liftPDS := fixtures.ServerBan(t, db, local, "pds", "bridge.test")
	check(local, bob, true)
	check(local, community, false)
	liftPDS()
	check(local, alice, true)
	check(local, bob, false)
	_, err = db.ExecContext(ctx, "UPDATE users SET origin='lemmy.world' WHERE did=$1", alice)
	require.NoError(t, err)
	check(local, alice, false)
	_, err = db.ExecContext(ctx, "UPDATE users SET origin='lemmy.ml' WHERE did=$1", alice)
	require.NoError(t, err)
	check(local, alice, true)
	seedVerifiedActor(t, db, alice, "alice.example", "https://native.example")
	check(local, alice, false)
	fixtures.ServerBan(t, db, foreign, "pds", "native.example")
	liftOrigin()
	check(foreign, alice, true)
	check(local, alice, false)
}

func TestServerBanSubscriptionEvents(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testkit.DB(t)
	const (
		user = "did:plc:subuser"
		one  = "did:plc:communityone"
		two  = "did:plc:communitytwo"
	)
	consumer := subscriptionUpdateFixture(t, db, user, one, two)
	now := time.Now().UnixMicro()
	create := func(key, rev, subject string) *JetstreamEvent {
		return revCommitEvent(user, subscriptionCollection, "create", key, rev, "bafycreate", now, subscriptionRecord(subject, float64(2)))
	}
	first := create("3ksubupdate1", revA, one)
	fixtures.ServerBan(t, db, "did:web:test.local", "pds", "other.test")
	require.ErrorIs(t, consumer.HandleEvent(ctx, first), ErrUnresolvedReference)
	require.Empty(t, subscriptionRowsForUser(t, db, user))
	require.Zero(t, communitySubscriberCount(t, db, one))
	seedVerifiedActor(t, db, user, "subscriber.bridge.test", bridgedTestPDS)
	require.NoError(t, consumer.HandleEvent(ctx, first))
	before := subscriptionRowsForUser(t, db, user)
	require.Len(t, before, 1)
	lift := fixtures.ServerBan(t, db, "did:web:test.local", "pds", "bridge.test")
	require.NoError(t, consumer.HandleEvent(ctx, revCommitEvent(user, subscriptionCollection, "update", "3ksubupdate1", revB, "bafymove", now+1, subscriptionRecord(two, float64(4)))))
	assert.Equal(t, before, subscriptionRowsForUser(t, db, user))
	require.NoError(t, consumer.HandleEvent(ctx, create("3ksubupdate2", revB, two)))
	assert.Equal(t, before, subscriptionRowsForUser(t, db, user))
	assert.Equal(t, 1, communitySubscriberCount(t, db, one))
	assert.Equal(t, 0, communitySubscriberCount(t, db, two))
	lift()
	require.NoError(t, consumer.HandleEvent(ctx, create("3ksubupdate3", testkit.TID(), two)))
	assert.Equal(t, 1, communitySubscriberCount(t, db, two))
}

func TestServerBanCommentNotifications(t *testing.T) {
	t.Parallel()
	f, moderator := abhMentionFixture(t)
	mentioned := f.recipient(t)
	author := f.gate.commenterDID
	lift := fixtures.ServerBanAuthor(t, f.gate.db, author)
	f.create(t, mentioned)
	assert.Equal(t, abhHidden, readStoredHideReason(t, f.gate.db, "comments", f.uri))
	assert.Zero(t, abhRecordNotifications(t, f))
	moderator.Ban(t, author, nil)
	lift()
	f.key = testkit.TID()
	f.create(t, mentioned)
	assert.Zero(t, abhRecordNotifications(t, f))
	moderator.Unban(t, author)
	f.key = testkit.TID()
	f.create(t, mentioned)
	assert.Equal(t, 1, mentionEditRows(t, f, mentioned, "mention"))
}

func TestServerBanDeferredActivity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kind, host string
		blocked          bool
	}{
		{"no relevant ban", "", "", false},
		{"new user on banned PDS", "pds", "peopleandplanet.id", true},
		{"unrelated PDS", "pds", "elsewhere.test", false},
		{"missing bridge origin", "activitypub", "lemmy.ml", true},
		{"unrelated bridge origin", "activitypub", "lemmy.world", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newAccountBanHideFixture(t)
			now := time.Now()
			require.NoError(t, f.posts.consumer.HandleEvent(ctx, pv2Event(accAuthor, "create", "abhroot0", testkit.TID(), abhRootCID(0), now.UnixMicro(), pv2Record(accCommunity, "thread root", "root body"))))
			require.NoError(t, f.posts.consumer.HandleEvent(ctx, acceptanceEvent(accCommunity, abhRootURI(0), abhRootCID(0), testkit.TID(), now.UnixMicro())))
			require.NoError(t, f.comments.HandleEvent(ctx, bhCommentEvent(bhOther, "abhsubject0", abhSubjectCID(0), testkit.TID(), now.UnixMicro(), "", abhRootURI(0), abhRootCID(0), abhRootURI(0), abhRootCID(0))))
			_, err := f.db.ExecContext(ctx, "DELETE FROM users WHERE did=$1", bhAuthor)
			require.NoError(t, err)
			comment := abhCommentEvent(0, testkit.TID(), now.UnixMicro(), now.UTC().Format(time.RFC3339Nano))
			vote := abhUpvoteEvent(0, testkit.TID(), now.UnixMicro(), now.UTC().Format(time.RFC3339Nano))
			if tc.kind != "" {
				fixtures.ServerBan(t, f.db, fixtures.InstanceDID(), tc.kind, tc.host)
				if tc.kind == "activitypub" {
					trustServerBanBridge(t, f.db)
					seedVerifiedActor(t, f.db, bhAuthor, "writer.bridge.test", bridgedTestPDS)
				}
				assert.ErrorIs(t, f.comments.HandleEvent(ctx, comment), ErrUnresolvedReference)
				assert.ErrorIs(t, f.votes.HandleEvent(ctx, vote), ErrUnresolvedReference)
				assert.Zero(t, countRows(t, f.db, "SELECT count(*) FROM comments WHERE uri=$1", abhCommentURI(0)))
				assert.Zero(t, countRows(t, f.db, "SELECT count(*) FROM votes WHERE uri=$1", abhVoteURI(0)))
				assert.Zero(t, countRows(t, f.db, "SELECT count(*) FROM notifications WHERE record_uri=$1", abhCommentURI(0)))
				assert.Equal(t, subjectCounts{}, readSubjectCounts(t, f.db, "SELECT upvote_count, downvote_count, score FROM comments WHERE uri=$1", abhSubjectURI(0)))
				if tc.kind == "activitypub" {
					_, err = f.db.ExecContext(ctx, "UPDATE users SET origin='lemmy.ml', origin_username='writer' WHERE did=$1", bhAuthor)
					require.NoError(t, err)
				} else {
					seedVerifiedActor(t, f.db, bhAuthor, "writer.example.org", "https://peopleandplanet.id")
				}
			}
			require.NoError(t, f.comments.HandleEvent(ctx, comment))
			require.NoError(t, f.votes.HandleEvent(ctx, vote))
			reason, upvotes := bhNotHidden, 1
			if tc.blocked {
				reason, upvotes = abhHidden, 0
			}
			checkAccountBanHides(t, f, abhVote, []abhRecord{{wantUpvotes: upvotes, wantHideReason: reason}}, tc.name)
			checkAccountBanHides(t, f, abhComment, []abhRecord{{wantPlaceholder: tc.blocked, wantHideReason: reason}}, tc.name)
		})
	}
}

func TestServerBanExistingComment(t *testing.T) {
	t.Parallel()
	f := newServerBanEventThread(t)
	now := time.Now()
	require.NoError(t, f.comments.HandleEvent(t.Context(), abhCommentEvent(0, testkit.TID(), now.UnixMicro(), now.UTC().Format(time.RFC3339Nano))))
	check := func(viewer string, hidden bool) {
		t.Helper()
		req := &comments.GetCommentsRequest{PostURI: abhRootURI(0), Sort: "new", Depth: 10, Limit: 50}
		if viewer != "" {
			req.ViewerDID = &viewer
		}
		thread, err := f.threads.GetComments(t.Context(), req)
		require.NoError(t, err)
		require.Len(t, thread.Comments, 1)
		comment := thread.Comments[0].Comment
		assert.Equal(t, hidden, comment.IsDeleted)
		if hidden {
			body, err := json.Marshal(comment)
			require.NoError(t, err)
			assert.NotContains(t, string(body), abhCommentText(0))
			return
		}
		require.IsType(t, &comments.CommentRecord{}, comment.Record)
		assert.Equal(t, abhCommentText(0), comment.Record.(*comments.CommentRecord).Content)
	}
	check("", false)
	lift := fixtures.ServerBanAuthor(t, f.db, bhAuthor)
	check("", true)
	check(ccrUser, true)
	check(bhAuthor, false)
	f.moderator.Ban(t, bhAuthor, nil)
	lift()
	check("", true)
	f.moderator.Unban(t, bhAuthor)
	check("", false)
}

func TestServerBanUnaffectedSubscriber(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	const subscriber = "did:plc:unaffected"
	const group = "did:plc:sharedgroup"
	consumer := subscriptionUpdateFixture(t, db, subscriber, group)
	seedVerifiedActor(t, db, subscriber, "writer.bridge.test", bridgedTestPDS)
	_, err := db.ExecContext(t.Context(), "UPDATE users SET origin='lemmy.world',origin_username='writer' WHERE did=$1", subscriber)
	require.NoError(t, err)
	const authority = "did:web:test.local"
	_, err = db.ExecContext(t.Context(), "INSERT INTO server_ban_bridges (authority_did,endpoint,registrable_domain) VALUES ($1,'https://bridge.test','bridge.test')", authority)
	require.NoError(t, err)
	fixtures.ServerBan(t, db, authority, "activitypub", "lemmy.ml")
	subscribe := func(key string) {
		t.Helper()
		require.NoError(t, consumer.HandleEvent(t.Context(), revCommitEvent(subscriber, subscriptionCollection, "create", key, testkit.TID(), "bafycreate", time.Now().UnixMicro(), subscriptionRecord(group, float64(2)))))
	}
	subscribe("3ksubupdate1")
	require.Equal(t, 1, communitySubscriberCount(t, db, group))
	seedVerifiedActor(t, db, "did:plc:nativewriter", "native.writer.test", "https://native.test")
	fixtures.ServerBan(t, db, authority, "pds", "bridge.test")
	require.NoError(t, consumer.HandleEvent(t.Context(), revCommitEvent("did:plc:nativewriter", subscriptionCollection, "create", "3ksubupdate2", testkit.TID(), "bafysecond", time.Now().UnixMicro(), subscriptionRecord(group, float64(2)))))
	require.Equal(t, 2, communitySubscriberCount(t, db, group))
}

func TestServerBanPostVerificationBackoff(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), testkit.DB(t)
	fresh := &independentDocument{
		mockIdentityResolverForUser: &mockIdentityResolverForUser{resolveErr: context.DeadlineExceeded},
		document:                    identity.DeclaredIdentity{DID: pv2Other, DeclaredHandle: "slow.bridge.test", PDSURL: bridgedTestPDS},
	}
	f := postHydrationWithResolver(t, db, fresh)
	WithPostServerBanAuthority(fixtures.InstanceDID())(f.consumer)
	trustServerBanBridge(t, db)
	fixtures.ServerBan(t, db, fixtures.InstanceDID(), "activitypub", "lemmy.ml")
	event := pv2Event(pv2Other, "create", "slowfirst", testkit.TID(), "bafyfirst", time.Now().UnixMicro(), pv2Record(pv2Community, "Slow author", "Post"))
	err := f.consumer.HandleEvent(ctx, event)
	require.ErrorIs(t, err, ErrUnresolvedReference)
	require.NotErrorIs(t, err, errRedriveDeferred)
	require.Equal(t, 1, fresh.calls)
	retry := f.consumer.HandleEvent(ctx, event)
	assert.ErrorIs(t, retry, errRedriveDeferred)
	assert.Equal(t, 1, fresh.calls, "do not repeat reverse verification on the serial lane")
	count := func() int {
		return countRows(t, db, "SELECT count(*) FROM posts WHERE uri=$1", pv2URI(pv2Other, "slowfirst"))
	}
	require.Zero(t, count())
	seedVerifiedActor(t, db, pv2Other, "author.native.test", "https://native.test")
	require.NoError(t, f.consumer.HandleEvent(ctx, event))
	require.Equal(t, 1, count(), "verified move must unblock replay even during backoff")
}

func TestServerBanMoveWhileVoteWaits(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	f := newServerBanEventThread(t)
	seedVerifiedActor(t, f.db, bhAuthor, "author.native.test", "https://native.test")
	fixtures.ServerBan(t, f.db, fixtures.InstanceDID(), "pds", "banned.test")

	// Hold the same subject lock and change the same two rows as the identity owner.
	move, err := f.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer move.Rollback()
	_, err = move.ExecContext(ctx, "SELECT pg_advisory_xact_lock("+communities.BanSubjectLockKeySQL+")", bhAuthor)
	require.NoError(t, err)
	_, err = move.ExecContext(ctx, `WITH moved AS (
        UPDATE account_identities SET pds_url='https://banned.test',version=DEFAULT WHERE did=$1 RETURNING did,pds_url)
        UPDATE users SET pds_url=moved.pds_url FROM moved WHERE users.did=moved.did`, bhAuthor)
	require.NoError(t, err)

	vote := bhUpvoteEvent(bhAuthor, "moved", testkit.TID(), time.Now().UnixMicro(), abhRootURI(0), abhRootCID(0))
	done := make(chan error, 1)
	go func() { done <- f.votes.HandleEvent(ctx, vote) }()
	waitForLockWaitOrDone(t, move, done, true, "vote must wait for the identity move")
	require.Empty(t, done)
	require.NoError(t, move.Commit())
	if err := <-done; err != nil {
		require.ErrorIs(t, err, ErrUnresolvedReference)
		require.NoError(t, f.votes.HandleEvent(ctx, vote))
	}
	assert.Equal(t, subjectCounts{}, readSubjectCounts(t, f.db, "SELECT upvote_count, downvote_count, score FROM posts WHERE uri=$1", abhRootURI(0)))
}

func TestServerBanErasedSubscriptionReplay(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), testkit.DB(t)
	const subscriber = "did:plc:pendinguser"
	const group = "did:plc:pendinggroup"
	const authority = "did:web:test.local"
	consumer := subscriptionUpdateFixture(t, db, subscriber, group)
	seedVerifiedActor(t, db, subscriber, "writer.bridge.test", bridgedTestPDS)
	_, err := db.ExecContext(ctx, "INSERT INTO server_ban_bridges (authority_did,endpoint,registrable_domain) VALUES ($1,'https://bridge.test','bridge.test')", authority)
	require.NoError(t, err)
	fixtures.ServerBan(t, db, authority, "activitypub", "lemmy.ml")
	event := revCommitEvent(subscriber, subscriptionCollection, "create", "3ksubupdate1", revA, "bafycreate", time.Now().UnixMicro(), subscriptionRecord(group, float64(2)))
	require.ErrorIs(t, consumer.HandleEvent(ctx, event), errRedriveDeferred)
	require.NoError(t, postgres.NewUserRepository(db).Delete(ctx, subscriber))
	require.NoError(t, consumer.HandleEvent(ctx, event))
	assert.Empty(t, subscriptionRowsForUser(t, db, subscriber))
	assert.Zero(t, communitySubscriberCount(t, db, group))
}

func TestServerBanThreadTraversal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newServerBanEventThread(t)
	seedVerifiedActor(t, f.db, bhOther, "reader.native.test", "https://native.test")
	fixtures.ServerBanAuthor(t, f.db, bhAuthor)
	now := time.Now().UnixMicro()
	comment := func(author, key, cid, parent, parentCID string) {
		t.Helper()
		require.NoError(t, f.comments.HandleEvent(ctx, bhCommentEvent(author, key, cid, testkit.TID(), now, "", abhRootURI(0), abhRootCID(0), parent, parentCID)))
	}
	comment(bhOther, "parent", "bafyparent", abhRootURI(0), abhRootCID(0))
	comment(bhAuthor, "refused", "bafyrefused", bhCommentURI(bhOther, "parent"), "bafyparent")
	comment(bhOther, "eligible", "bafyeligible", bhCommentURI(bhAuthor, "refused"), "bafyrefused")
	require.Equal(t, 2, countRows(t, f.db, "SELECT comment_count FROM posts WHERE uri=$1", abhRootURI(0)))
	require.Zero(t, countRows(t, f.db, "SELECT reply_count FROM comments WHERE uri=$1", bhCommentURI(bhOther, "parent")))
	thread, err := f.threads.GetComments(ctx, &comments.GetCommentsRequest{PostURI: abhRootURI(0), Sort: "new", Depth: 10, Limit: 50})
	require.NoError(t, err)
	require.Len(t, thread.Comments, 1)
	require.Len(t, thread.Comments[0].Replies, 1)
	hidden := thread.Comments[0].Replies[0]
	require.True(t, hidden.Comment.IsDeleted)
	require.Len(t, hidden.Replies, 1)
	assert.Equal(t, bhCommentURI(bhOther, "eligible"), hidden.Replies[0].Comment.URI)
	assert.False(t, hidden.Replies[0].Comment.IsDeleted)
}

func TestServerBanBridgeGroupSubmission(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"profile first", "post first"} {
		t.Run(order, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			f := newPV2Fixture(t, db)
			WithPostServerBanAuthority(fixtures.InstanceDID())(f.consumer)
			WithPostBridgeTrust(bridgeTrustForTests())(f.consumer)
			trustServerBanBridge(t, db)
			fixtures.ServerBan(t, db, fixtures.InstanceDID(), "pds", "bridge.test")
			seedVerifiedActor(t, db, pv2Other, "group.bridge.test", bridgedTestPDS)
			event := pv2Event(pv2Other, "create", "selfpost", testkit.TID(), "bafyselfpost", time.Now().UnixMicro(), pv2Record(pv2Other, "Group post", "Post"))
			if order == "post first" {
				assert.ErrorIs(t, f.consumer.HandleEvent(ctx, event), ErrUnresolvedReference)
			}
			insertBridgedCommunity(t, db, pv2Other, "group.bridge.test", pv2Author)
			require.NoError(t, f.consumer.HandleEvent(ctx, event))
			require.Equal(t, 1, countRows(t, db, "SELECT count(*) FROM posts WHERE uri=$1", pv2URI(pv2Other, "selfpost")))
		})
	}
}
