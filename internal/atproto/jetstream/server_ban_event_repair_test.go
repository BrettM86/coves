//go:build integration

package jetstream

import (
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/posts"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newServerBanEventThread(t *testing.T) abhFixture {
	t.Helper()
	f := newAccountBanHideFixture(t)
	now := time.Now().UnixMicro()
	require.NoError(t, f.posts.consumer.HandleEvent(t.Context(), pv2Event(accAuthor, "create", "abhroot0", testkit.TID(), abhRootCID(0), now, pv2Record(accCommunity, "thread root", "root body"))))
	require.NoError(t, f.posts.consumer.HandleEvent(t.Context(), acceptanceEvent(accCommunity, abhRootURI(0), abhRootCID(0), testkit.TID(), now)))
	return f
}

func TestServerBanEventVotes(t *testing.T) {
	t.Parallel()
	for _, replacement := range []bool{false, true} {
		name := "subject arrives after lift"
		if replacement {
			name = "replacement preserves eligible vote"
		}
		t.Run(name, func(t *testing.T) {
			f := newServerBanEventThread(t)
			ctx := t.Context()
			now := time.Now().UnixMicro()
			subject := bhCommentEvent(bhOther, "abhsubject0", abhSubjectCID(0), testkit.TID(), now, "", abhRootURI(0), abhRootCID(0), abhRootURI(0), abhRootCID(0))
			want := subjectCounts{}
			if replacement {
				require.NoError(t, f.comments.HandleEvent(ctx, subject))
				require.NoError(t, f.votes.HandleEvent(ctx, bhUpvoteEvent(bhAuthor, "first", testkit.TID(), now, abhSubjectURI(0), abhSubjectCID(0))))
				want = subjectCounts{Upvotes: 1, Score: 1}
			}
			lift := fixtures.ServerBanAuthor(t, f.db, bhAuthor)
			refused := bhVoteEvent(bhAuthor, "refused", testkit.TID(), now+1, "down", abhSubjectURI(0), abhSubjectCID(0))
			assert.NoError(t, f.votes.HandleEvent(ctx, refused))
			lift()
			if !replacement {
				require.NoError(t, f.comments.HandleEvent(ctx, subject))
			}
			require.NoError(t, f.votes.HandleEvent(ctx, refused))
			assert.Equal(t, want, readSubjectCounts(t, f.db, "SELECT upvote_count, downvote_count, score FROM comments WHERE uri=$1", abhSubjectURI(0)))
		})
	}
}

func TestServerBanEventRecount(t *testing.T) {
	t.Parallel()
	f := newServerBanEventThread(t)
	ctx := t.Context()
	now := time.Now().UnixMicro()
	lift := fixtures.ServerBanAuthor(t, f.db, bhAuthor)
	reply := func(did, key string) *JetstreamEvent {
		return bhCommentEvent(did, key, "bafyrei"+key, testkit.TID(), now, "", abhRootURI(0), abhRootCID(0), abhSubjectURI(0), abhSubjectCID(0))
	}
	require.NoError(t, f.comments.HandleEvent(ctx, reply(bhAuthor, "blockedreply")))
	lift()
	require.NoError(t, f.comments.HandleEvent(ctx, bhCommentEvent(bhOther, "abhsubject0", abhSubjectCID(0), testkit.TID(), now, "", abhRootURI(0), abhRootCID(0), abhRootURI(0), abhRootCID(0))))
	const replies = "SELECT reply_count FROM comments WHERE uri=$1"
	assert.Zero(t, countRows(t, f.db, replies, abhSubjectURI(0)))
	const leaving = "did:plc:leaving"
	seedVerifiedActor(t, f.db, leaving, "leaving.bridge.test", bridgedTestPDS)
	require.NoError(t, f.comments.HandleEvent(ctx, reply(leaving, "eligible")))
	require.Equal(t, 1, countRows(t, f.db, replies, abhSubjectURI(0)))
	users := postgres.NewUserRepository(f.db)
	require.NoError(t, users.Delete(ctx, leaving))
	assert.Zero(t, countRows(t, f.db, replies, abhSubjectURI(0)))
	assert.Equal(t, 1, countRows(t, f.db, "SELECT comment_count FROM posts WHERE uri=$1", abhRootURI(0)))
	stats, err := users.GetProfileStats(ctx, bhAuthor)
	require.NoError(t, err)
	assert.Zero(t, stats.CommentCount)
}

func TestServerBanEventResurrection(t *testing.T) {
	t.Parallel()
	f := newCommentNotificationRepairFixture(t, false, false)
	WithCommentAccountBanAuthority(fixtures.InstanceDID())(f.consumer)
	fixtures.ServerBanAuthor(t, f.db, revTestCommenter)
	require.NoError(t, f.consumer.HandleEvent(t.Context(), f.recreatedEvent(t, f.secondParentURI, f.secondParentCID)))
	kept := repairSnapshotForRecipient(t, f.before, f.mentionedDID)
	kept.rootPostURI = f.secondPostURI
	other := repairSnapshotForRecipient(t, f.before, f.newParentDID)
	other.rootPostURI = f.secondPostURI
	assert.ElementsMatch(t, []notificationRowSnapshot{kept, other}, notificationRowsForRecordOrSubject(t, f.db, f.uri), "move existing mentions, retire the old reply and suppress new fanout")
}

func TestServerBanEventCommentEdits(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"create", "update"} {
		t.Run(op, func(t *testing.T) {
			f, _ := abhMentionFixture(t)
			f.create(t)
			recipient := f.recipient(t)
			lift := fixtures.ServerBanAuthor(t, f.gate.db, f.gate.commenterDID)
			record := f.record(t, f.createdAt, recipient)
			edit := revCommitEvent(f.gate.commenterDID, CommentCollection, op, f.key, testkit.TID(), "bafyreiedited", time.Now().UnixMicro(), record)
			require.NoError(t, f.consumer.HandleEvent(t.Context(), edit))
			lift()
			var content string
			require.NoError(t, f.gate.db.QueryRowContext(t.Context(), "SELECT content FROM comments WHERE uri=$1", f.uri).Scan(&content))
			assert.Equal(t, record["content"], content)
			require.NoError(t, f.consumer.HandleEvent(t.Context(), edit))
			assert.Zero(t, mentionEditRows(t, f, recipient, "mention"))
		})
	}
}

func TestServerBanEventDeferredComment(t *testing.T) {
	t.Parallel()
	f := newServerBanEventThread(t)
	ctx := t.Context()
	now := time.Now()
	trustServerBanBridge(t, f.db)
	seedVerifiedActor(t, f.db, bhAuthor, "writer.bridge.test", bridgedTestPDS)
	fixtures.ServerBan(t, f.db, fixtures.InstanceDID(), "activitypub", "lemmy.ml")
	revs := increasingTIDs(t, 2)
	original := abhCommentEvent(0, revs[0], now.UnixMicro(), now.UTC().Format(time.RFC3339Nano))
	edit := abhCommentEvent(0, revs[1], now.UnixMicro()+1, now.UTC().Format(time.RFC3339Nano))
	edit.Commit.Operation = "update"
	edit.Commit.CID = "bafyreiedited"
	edit.Commit.Record["content"] = "correction"

	// Neither event spends its retry budget while the bridge profile is missing.
	for _, event := range []*JetstreamEvent{original, edit} {
		err := f.comments.HandleEvent(ctx, event)
		require.ErrorIs(t, err, ErrUnresolvedReference)
		require.ErrorIs(t, err, errRedriveDeferred, event.Commit.Operation)
	}
	_, err := f.db.ExecContext(ctx, "UPDATE users SET origin='lemmy.world',origin_username='writer' WHERE did=$1", bhAuthor)
	require.NoError(t, err)

	// Once the origin is known, waiting for the create is an ordinary bounded retry.
	editErr := f.comments.HandleEvent(ctx, edit)
	require.ErrorIs(t, editErr, ErrUnresolvedReference)
	require.NotErrorIs(t, editErr, errRedriveDeferred)
	require.NoError(t, f.comments.HandleEvent(ctx, original))
	require.NoError(t, f.comments.HandleEvent(ctx, edit))
	var content string
	require.NoError(t, f.db.QueryRowContext(ctx, "SELECT content FROM comments WHERE uri=$1", abhCommentURI(0)).Scan(&content))
	assert.Equal(t, "correction", content)
}

func TestServerBanEventPostChanges(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testkit.DB(t)
	f := newPV2Fixture(t, db)
	WithPostServerBanAuthority(fixtures.InstanceDID())(f.consumer)
	now := time.Now().UnixMicro()
	revs := increasingTIDs(t, 3)
	for i, key := range []string{"edited", "accepted"} {
		require.NoError(t, f.consumer.HandleEvent(ctx, pv2Event(pv2Author, "create", key, revs[i], "bafyrei"+key, now, pv2Record(pv2Community, "old title", "post"))))
	}
	lift := fixtures.ServerBanAuthor(t, db, pv2Author)
	require.NoError(t, f.consumer.HandleEvent(ctx, pv2Event(pv2Author, "update", "edited", revs[2], "bafyreinew", now+1, pv2Record(pv2Community, "new title", "post"))))
	accepted := pv2URI(pv2Author, "accepted")
	require.NoError(t, f.consumer.HandleEvent(ctx, acceptanceEvent(pv2Community, accepted, "bafyreiaccepted", testkit.TID(), now+2)))
	lift()
	_, _, _, title, _ := readPV2Post(t, db, pv2URI(pv2Author, "edited"))
	assert.Equal(t, "new title", title)
	admission, err := f.admissions.Get(ctx, pv2Community, accepted)
	require.NoError(t, err)
	assert.Equal(t, posts.AdmissionStatusAccepted, admission.Status)
}

func TestServerBanEventPostReplay(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testkit.DB(t)
	f := newPV2Fixture(t, db)
	consumer := postMentionConsumer(db, f, postgres.NewNotificationRepository(db), WithPostServerBanAuthority(fixtures.InstanceDID()))
	handles, recipients := postMentionRecipients(t, db, 1)
	createdAt := activatedCommentNotificationTime(t, db, ctx)
	for _, op := range []string{"create", "update"} {
		lift := fixtures.ServerBanAuthor(t, db, pv2Author)
		event := pv2Event(pv2Author, op, testkit.TID(), testkit.TID(), "bafyreirefused", time.Now().UnixMicro(), postMentionRecord(t, createdAt, handles, recipients))
		require.NoError(t, consumer.HandleEvent(ctx, event))
		lift()
		require.NoError(t, consumer.HandleEvent(ctx, event))
		uri := pv2URI(pv2Author, event.Commit.RKey)
		assert.Empty(t, postMentionRows(t, db, uri), op)
		assert.Zero(t, countRows(t, db, "SELECT count(*) FROM community_post_admissions WHERE post_uri=$1 AND redrivable", uri), op)
	}
}

func TestServerBanEventAcceptanceReplay(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testkit.DB(t)
	f := newRealRepoFixture(t, db)
	consumer := newRealPostMentionConsumer(db, f, postgres.NewNotificationRepository(db), nil)
	WithPostServerBanAuthority(fixtures.InstanceDID())(consumer)
	handles, recipients := postMentionRecipients(t, db, 1)
	body := postMentionRecord(t, activatedCommentNotificationTime(t, db, ctx), handles, recipients)
	body["community"] = accCommunity
	record := f.author.CreateRecord(t, PostV2Collection, body)
	acceptance := acceptanceEvent(accCommunity, record.URI, record.CID, testkit.TID(), time.Now().UnixMicro())
	lift := fixtures.ServerBanAuthor(t, db, f.author.DID)
	require.NoError(t, consumer.HandleEvent(ctx, acceptance))
	lift()
	require.NoError(t, consumer.HandleEvent(ctx, acceptance))
	assert.Empty(t, postMentionRows(t, db, record.URI))
	assert.Zero(t, countRows(t, db, "SELECT count(*) FROM community_post_admissions WHERE post_uri=$1", record.URI))
}

// The two events have different revision gates but describe the same subject.
func TestServerBanEventPostCrossDelivery(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"author", "acceptance", "reversed acceptances"} {
		t.Run(first, func(t *testing.T) {
			ctx := t.Context()
			db := testkit.DB(t)
			f := newRealRepoFixture(t, db)
			consumer := newRealPostMentionConsumer(db, f, postgres.NewNotificationRepository(db), nil)
			WithPostServerBanAuthority(fixtures.InstanceDID())(consumer)
			handles, recipients := postMentionRecipients(t, db, 1)
			body := postMentionRecord(t, activatedCommentNotificationTime(t, db, ctx), handles, recipients)
			body["community"] = accCommunity
			record := f.author.CreateRecord(t, PostV2Collection, body)
			now := time.Now().UnixMicro()
			author := pv2Event(f.author.DID, "create", record.RKey, revA, record.CID, now, body)
			acceptance := acceptanceEvent(accCommunity, record.URI, record.CID, revA, now)
			before, after := author, acceptance
			if first != "author" {
				before, after = acceptance, author
			}
			lift := fixtures.ServerBanAuthor(t, db, f.author.DID)
			if first == "reversed acceptances" {
				later := acceptanceEvent(accCommunity, record.URI, "bafysecondversion", revB, now+1)
				require.NoError(t, consumer.HandleEvent(ctx, later))
			}
			require.NoError(t, consumer.HandleEvent(ctx, before))
			if first == "reversed acceptances" {
				var rev string
				require.NoError(t, db.QueryRowContext(ctx, "SELECT rev FROM jetstream_record_revs WHERE record_uri=$1", commitRecordURI(accCommunity, acceptance.Commit)).Scan(&rev))
				assert.Equal(t, revB, rev)
			}
			lift()
			require.NoError(t, consumer.HandleEvent(ctx, after))
			assert.Empty(t, postMentionRows(t, db, record.URI))
			assert.Zero(t, countRows(t, db, "SELECT count(*) FROM community_post_admissions WHERE post_uri=$1", record.URI))

			body["title"] = "new eligible revision"
			updated := f.author.PutRecord(t, PostV2Collection, record.RKey, body)
			require.NotEqual(t, record.CID, updated.CID)
			require.NoError(t, consumer.HandleEvent(ctx, pv2Event(f.author.DID, "update", record.RKey, revB, updated.CID, now+1, body)))
			require.NoError(t, consumer.HandleEvent(ctx, acceptanceEvent(accCommunity, updated.URI, updated.CID, revC, now+2)))
			admission, err := f.admissions.Get(ctx, accCommunity, updated.URI)
			require.NoError(t, err)
			assert.Equal(t, posts.AdmissionStatusAccepted, admission.Status)
		})
	}
}

func TestServerBanEventResurrectionProfileCount(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newCommentNotificationRepairFixture(t, false, true)
	WithCommentAccountBanAuthority(fixtures.InstanceDID())(f.consumer)
	reader := postgres.NewUserRepository(f.db)
	before, err := reader.GetProfileStats(ctx, revTestCommenter)
	require.NoError(t, err)
	const replies = "SELECT reply_count FROM comments WHERE uri=$1"
	expected := countRows(t, f.db, replies, f.firstParentURI)
	require.Positive(t, expected)
	lift := fixtures.ServerBanAuthor(t, f.db, revTestCommenter)
	require.NoError(t, f.consumer.HandleEvent(ctx, f.recreatedEvent(t, f.firstParentURI, f.firstParentCID)))
	lift()
	after, err := reader.GetProfileStats(ctx, revTestCommenter)
	require.NoError(t, err)
	assert.Equal(t, before.CommentCount, after.CommentCount)
	assert.Equal(t, expected, countRows(t, f.db, replies, f.firstParentURI))
}

func TestServerBanEventConcurrentCreateEdit(t *testing.T) {
	t.Parallel()
	f := newServerBanEventThread(t)
	ctx := t.Context()
	now := time.Now()
	edit := abhCommentEvent(0, revB, now.UnixMicro(), now.UTC().Format(time.RFC3339Nano))
	edit.Commit.Operation = "update"
	edit.Commit.CID = "bafyreinedit"
	edit.Commit.Record["content"] = "new content"
	// Hold the gate until the edit observes the missing row. Commit the
	// redriven create and its gate together before the edit reads that gate.
	tx, err := f.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "LOCK TABLE jetstream_record_revs IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	won, err := tryAdvanceRecordRev(ctx, tx, abhCommentURI(0), revA)
	require.NoError(t, err)
	require.True(t, won)
	_, err = tx.ExecContext(ctx, `INSERT INTO comments (uri,cid,rkey,commenter_did,root_uri,root_cid,parent_uri,parent_cid,content,created_at)
 VALUES ($1,'bafyreiabhcomment0','abhcomment0',$2,$3,$4,$3,$4,'old content',now())`, abhCommentURI(0), bhAuthor, abhRootURI(0), abhRootCID(0))
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- f.comments.HandleEvent(ctx, edit) }()
	testkit.WaitFor(t, 3*time.Second, func() (bool, error) {
		var waiting bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND relation='jetstream_record_revs'::regclass AND NOT granted)`).Scan(&waiting)
		return waiting, err
	}, testkit.WithDescription("comment edit waiting on the revision gate"))
	require.NoError(t, tx.Commit())
	if err := <-done; err != nil {
		require.ErrorIs(t, err, ErrUnresolvedReference)
		require.NoError(t, f.comments.HandleEvent(ctx, edit))
	}
	var content string
	require.NoError(t, f.db.QueryRowContext(ctx, "SELECT content FROM comments WHERE uri=$1", abhCommentURI(0)).Scan(&content))
	assert.Equal(t, "new content", content)
}

func TestServerBanEventVoteRecount(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newServerBanEventThread(t)
	now := time.Now().UnixMicro()
	require.NoError(t, f.votes.HandleEvent(ctx, bhUpvoteEvent(bhOther, "eligible", revA, now, abhRootURI(0), abhRootCID(0))))
	lift := fixtures.ServerBanAuthor(t, f.db, bhAuthor)
	require.NoError(t, f.votes.HandleEvent(ctx, bhVoteEvent(bhAuthor, "refused", revA, now, "down", abhRootURI(0), abhRootCID(0))))
	lift()
	const query = "SELECT upvote_count, downvote_count, score FROM posts WHERE uri=$1"
	require.Equal(t, subjectCounts{Upvotes: 1, Score: 1}, readSubjectCounts(t, f.db, query, abhRootURI(0)))
	require.NoError(t, postgres.NewUserRepository(f.db).Delete(ctx, bhOther))
	assert.Equal(t, subjectCounts{}, readSubjectCounts(t, f.db, query, abhRootURI(0)))
}

func TestServerBanEventTerminalEdit(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"erased commenter", "deleted root"} {
		t.Run(reason, func(t *testing.T) {
			ctx := t.Context()
			f := newAccountBanHideFixture(t)
			if reason == "erased commenter" {
				require.NoError(t, postgres.NewUserRepository(f.db).Delete(ctx, bhAuthor))
			} else {
				_, err := f.db.ExecContext(ctx, "INSERT INTO deleted_community_post_roots(root_uri) VALUES ($1)", abhRootURI(0))
				require.NoError(t, err)
			}
			now := time.Now()
			edit := abhCommentEvent(0, revB, now.UnixMicro(), now.UTC().Format(time.RFC3339Nano))
			edit.Commit.Operation = "update"
			require.NoError(t, f.comments.HandleEvent(ctx, edit), "permanent absence must not enqueue the edit for redrive")
		})
	}
}

func TestServerBanEventStaleAcceptance(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), testkit.DB(t)
	f := newAccFixture(t, db, WithPostServerBanAuthority(fixtures.InstanceDID()))
	uri := abhRootURI(0)
	now := time.Now().UnixMicro()
	lift := fixtures.ServerBanAuthor(t, db, accAuthor)
	require.NoError(t, f.consumer.HandleEvent(ctx, acceptanceEvent(accCommunity, uri, "bafysecondversion", revB, now+1)))
	lift()
	require.NoError(t, f.consumer.HandleEvent(ctx, pv2Event(accAuthor, "create", "abhroot0", revA, abhRootCID(0), now, pv2Record(accCommunity, "thread root", "root body"))))
	require.NoError(t, f.consumer.HandleEvent(ctx, acceptanceEvent(accCommunity, uri, abhRootCID(0), revA, now)))
	admission, err := f.admissions.Get(ctx, accCommunity, uri)
	require.NoError(t, err)
	assert.NotEqual(t, posts.AdmissionStatusAccepted, admission.Status)
	require.NoError(t, f.consumer.HandleEvent(ctx, acceptanceEvent(accCommunity, uri, abhRootCID(0), revC, now+2)))
	admission, err = f.admissions.Get(ctx, accCommunity, uri)
	require.NoError(t, err)
	assert.Equal(t, posts.AdmissionStatusAccepted, admission.Status)
}

func TestServerBanEventInvalidAcceptance(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), testkit.DB(t)
	f := newRealRepoFixture(t, db)
	WithPostServerBanAuthority(fixtures.InstanceDID())(f.consumer)
	resolver := &mockIdentityResolverForUser{identities: map[string]*identity.Identity{f.author.DID: {DID: f.author.DID, Handle: "writer.bridge.test", PDSURL: "https://bridge.test"}}}
	f.consumer.userService = users.NewUserService(postgres.NewUserRepository(db), resolver, untrustedPDS, nil, "", users.WithUncachedIdentityResolver(resolver))
	fixtures.ServerBan(t, db, fixtures.InstanceDID(), "pds", "peopleandplanet.id")
	record := f.publish(t, accCommunity, "original")
	for _, uri := range []string{bhCommentURI(f.author.DID, "other"), record.URI} {
		err := f.consumer.HandleEvent(ctx, acceptanceEvent(accCommunity, uri, "bafyincorrect", revA, time.Now().UnixMicro()))
		assert.ErrorIs(t, err, ErrPermanentEvent)
		assert.Zero(t, countRows(t, db, "SELECT COUNT(*) FROM users WHERE did=$1", f.author.DID), uri)
	}
}

func TestServerBanEventLateRoot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newAccountBanHideFixture(t)
	now := time.Now()
	lift := fixtures.ServerBanAuthor(t, f.db, bhAuthor)
	require.NoError(t, f.comments.HandleEvent(ctx, abhCommentEvent(0, revA, now.UnixMicro(), now.UTC().Format(time.RFC3339Nano))))
	lift()
	require.Equal(t, 1, countRows(t, f.db, "SELECT COUNT(*) FROM comments WHERE uri=$1 AND count_exclusion IS NOT NULL", abhCommentURI(0)))
	require.NoError(t, f.posts.consumer.HandleEvent(ctx, pv2Event(accAuthor, "create", "abhroot0", revA, abhRootCID(0), now.UnixMicro(), pv2Record(accCommunity, "thread root", "root body"))))
	assert.Zero(t, countRows(t, f.db, "SELECT comment_count FROM posts WHERE uri=$1", abhRootURI(0)))
}

func TestServerBanEventErasedPost(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newAccountBanHideFixture(t)
	WithPostServerBanAuthority(fixtures.InstanceDID())(f.posts.consumer)
	fixtures.ServerBanAuthor(t, f.db, bhAuthor)
	require.NoError(t, f.posts.consumer.HandleEvent(ctx, pv2Event(bhAuthor, "create", "refused", revA, "bafyrefused", time.Now().UnixMicro(), pv2Record(accCommunity, "refused", "post body"))))
	const query = "SELECT COUNT(*) FROM server_refused_post_versions WHERE post_uri=$1"
	uri := pv2URI(bhAuthor, "refused")
	require.Equal(t, 1, countRows(t, f.db, query, uri))
	require.NoError(t, postgres.NewUserRepository(f.db).Delete(ctx, bhAuthor))
	assert.Zero(t, countRows(t, f.db, query, uri))
}
