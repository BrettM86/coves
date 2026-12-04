//go:build integration

package jetstream

import (
	"context"
	"testing"
	"time"

	"Coves/internal/core/posts"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each Jetstream feed stamps its own time_us, so an edit carrying a NEWER repo
// rev can arrive with an OLDER time_us than the edit already applied. Rev is
// the ordering authority: the newer-rev edit must win.

func TestPostV2_NewerRevUpdateWithOlderTimeUS_Applies(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	f := newPV2Fixture(t, db)
	ctx := context.Background()
	base := time.Now().UnixMicro()
	revs := increasingTIDs(t, 3)
	const rkey = "pv2revovertime"
	uri := pv2URI(pv2Author, rkey)

	require.NoError(t, f.consumer.HandleEvent(ctx, pv2Event(
		pv2Author, "create", rkey, revs[0], "bafyreirevovertimev0", base,
		pv2Record(pv2Community, "title v0", "content v0"),
	)))
	require.NoError(t, f.consumer.HandleEvent(ctx, pv2Event(
		pv2Author, "update", rkey, revs[1], "bafyreirevovertimev1", base+5_000_000,
		pv2Record(pv2Community, "title v1", "content v1"),
	)))
	require.NoError(t, f.consumer.HandleEvent(ctx, pv2Event(
		pv2Author, "update", rkey, revs[2], "bafyreirevovertimev2", base+2_000_000,
		pv2Record(pv2Community, "title v2", "content v2"),
	)))

	row := readPostV2MechanismRow(t, db, uri)
	assert.Equal(t, "content v2", row.Content)
	assert.Equal(t, "title v2", row.Title)
	assert.Equal(t, "bafyreirevovertimev2", row.CID)

	// The watermark only moves forward: a rev-less stale redrive stamped
	// between the two edits must still lose to the applied state.
	var indexedAt time.Time
	require.NoError(t, db.QueryRow(`SELECT indexed_at FROM posts WHERE uri = $1`, uri).Scan(&indexedAt))
	assert.WithinDuration(t, time.UnixMicro(base+5_000_000), indexedAt, time.Millisecond,
		"a rev-bearing update with an older time_us must not move indexed_at backwards")
	require.NoError(t, f.consumer.HandleEvent(ctx, pv2Event(
		pv2Author, "update", rkey, "", "bafyreirevovertimestale", base+3_000_000,
		pv2Record(pv2Community, "title stale", "content stale"),
	)))
	row = readPostV2MechanismRow(t, db, uri)
	assert.Equal(t, "content v2", row.Content, "a rev-less redrive older than the watermark must be skipped")
}

func TestCommentConsumer_NewerRevUpdateWithOlderTimeUS_Applies(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)

	_, postURI, postCID := setupRevFixtures(t, db)
	cc := NewCommentEventConsumer(postgres.NewCommentRepository(db), db)
	ctx := context.Background()
	base := time.Now().UnixMicro()
	commentURI := "at://" + revTestCommenter + "/" + CommentCollection + "/revovertime"

	event := func(op, rev, cid, content string, timeUS int64) *JetstreamEvent {
		return revCommitEvent(revTestCommenter, CommentCollection, op, "revovertime", rev, cid,
			timeUS, revCommentRecord(content, postURI, postCID, postURI, postCID))
	}

	require.NoError(t, cc.HandleEvent(ctx, event("create", revA, "bafyreicommentrotv0", "comment v0", base)))
	require.NoError(t, cc.HandleEvent(ctx, event("update", revB, "bafyreicommentrotv1", "comment v1", base+5_000_000)))
	require.NoError(t, cc.HandleEvent(ctx, event("update", revC, "bafyreicommentrotv2", "comment v2", base+2_000_000)))

	var content, cid string
	var indexedAt time.Time
	require.NoError(t, db.QueryRow(`SELECT content, cid, indexed_at FROM comments WHERE uri=$1`, commentURI).Scan(&content, &cid, &indexedAt))
	assert.Equal(t, "comment v2", content)
	assert.Equal(t, "bafyreicommentrotv2", cid)
	assert.WithinDuration(t, time.UnixMicro(base+5_000_000), indexedAt, time.Millisecond,
		"a rev-bearing update with an older time_us must not move indexed_at backwards")

	require.NoError(t, cc.HandleEvent(ctx, event("update", "", "bafyreicommentrotstale", "comment stale", base+3_000_000)))
	require.NoError(t, db.QueryRow(`SELECT content FROM comments WHERE uri=$1`, commentURI).Scan(&content))
	assert.Equal(t, "comment v2", content, "a rev-less redrive older than the watermark must be skipped")
}

// A row indexed without a rev has no gate row, so the rev gate cannot order
// the first rev-bearing event against it. The time guard must still reject a
// replay older than the indexed state.

func TestPostV2_FetchIndexedPost_OlderRevBearingReplayIsSkipped(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()
	f := newRealRepoFixture(t, db)

	// The acceptance arrives first, so the direct fetch indexes the current
	// version with no rev and a wall-clock watermark.
	record := f.publish(t, accCommunity, "the version the acceptance pinned")
	require.NoError(t, f.consumer.HandleEvent(ctx,
		acceptanceEvent(accCommunity, record.URI, record.CID, testkit.TID(), time.Now().UnixMicro())))
	admission, err := f.admissions.Get(ctx, accCommunity, record.URI)
	require.NoError(t, err)
	require.NotNil(t, admission)
	require.Equal(t, posts.AdmissionStatusAccepted, admission.Status, "fixture: the fetch must apply the acceptance")

	// A replayed copy of an earlier edit (cursor rewind or dead-letter redrive)
	// carries its original, older time_us.
	require.NoError(t, f.consumer.HandleEvent(ctx, pv2Event(
		f.author.DID, "update", record.RKey, testkit.TID(), "bafyreifetchedstalereplay",
		time.Now().Add(-time.Hour).UnixMicro(),
		pv2Record(accCommunity, "an earlier version", "earlier body"),
	)))

	_, _, storedCID, _, _ := readPV2Post(t, db, record.URI)
	assert.Equal(t, record.CID, storedCID, "an older replay must not revert the fetched version")
	admission, err = f.admissions.Get(ctx, accCommunity, record.URI)
	require.NoError(t, err)
	require.NotNil(t, admission)
	assert.Equal(t, posts.AdmissionStatusAccepted, admission.Status,
		"an older replay must not flip the accepted post to pending re-acceptance")
}

func TestCommentConsumer_GatelessRow_OlderRevBearingReplayIsSkipped(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)

	_, postURI, postCID := setupRevFixtures(t, db)
	cc := NewCommentEventConsumer(postgres.NewCommentRepository(db), db)
	ctx := context.Background()
	base := time.Now().UnixMicro()
	commentURI := "at://" + revTestCommenter + "/" + CommentCollection + "/gatelessrow"

	event := func(op, rev, cid, content string, timeUS int64) *JetstreamEvent {
		return revCommitEvent(revTestCommenter, CommentCollection, op, "gatelessrow", rev, cid,
			timeUS, revCommentRecord(content, postURI, postCID, postURI, postCID))
	}

	// Indexed without a rev, so no gate row exists.
	require.NoError(t, cc.HandleEvent(ctx, event("create", "", "bafyreigatelessv1", "comment v1", base+5_000_000)))
	require.NoError(t, cc.HandleEvent(ctx, event("update", revA, "bafyreigatelessv0", "comment v0", base)))

	var content, cid string
	require.NoError(t, db.QueryRow(`SELECT content, cid FROM comments WHERE uri=$1`, commentURI).Scan(&content, &cid))
	assert.Equal(t, "comment v1", content, "an older replay must not revert a row that has no gate row")
	assert.Equal(t, "bafyreigatelessv1", cid)
}
