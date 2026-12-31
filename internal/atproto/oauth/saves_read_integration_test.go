//go:build integration

package oauth

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"Coves/internal/core/saves"
	"Coves/internal/db/postgres/savesindex"
	"Coves/tests/testkit"
)

func TestSavedProjectionEnrollment(t *testing.T) {
	ctx := t.Context()
	db := testkit.DB(t)
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	in := newSavesCycleInstance(t, f, db)
	h := in.Handler
	web := in.session(t, savesOwnerDID, "web")
	in.grant(t, web)
	due := discoveryDue(t, in)
	require.Len(t, due, 1)
	w, err := h.SavesReadGrant(ctx, web.DID, web.SessionID)
	require.NoError(t, err)
	require.Equal(t, due[0], w)
	setPilot(t, h, "delayed")
	member, absent, err := h.SavesReadState(ctx, w)
	require.NoError(t, err)
	require.False(t, member)
	require.True(t, absent.Delayed)
	setPilot(t, h, "on")
	require.NoError(t, h.RecordSavesSpace(ctx, w, discoverySpaceURI))
	check := func(state string) saves.Progress {
		t.Helper()
		known, p, err := h.SavesReadState(ctx, w)
		require.NoError(t, err)
		require.True(t, known)
		require.Equal(t, state, p.Status().State)
		return p
	}
	check("syncing")
	_, err = db.ExecContext(ctx, `INSERT INTO saves_stream_checkpoints VALUES ($1,'read-archive',0)`, w.Origin)
	require.NoError(t, err)
	verify := func(archive string) {
		t.Helper()
		var verified int64
		err := db.QueryRowContext(ctx, `INSERT INTO saves_stream_recovery(owner_did,origin,incarnation,generation,archive_id,target,verified,hidden,pending,retry_at,verified_issues)
 VALUES ($1,$2,$3,$4,$5,0,nextval('saves_verification_order'),false,false,now()+interval '1 hour','clear') RETURNING verified`, savesOwnerDID, w.Origin, w.Incarnation, w.Generation, archive).Scan(&verified)
		require.NoError(t, err)
		check("syncing")
		_, err = db.ExecContext(ctx, `UPDATE saves_archive_admissions SET backfill_verified=true WHERE origin=$1 AND archive_id=$2`, w.Origin, archive)
		require.NoError(t, err)
		require.Equal(t, verified, check("ready").Verification)
	}
	verify("read-archive")
	setPilot(t, h, "delayed")
	require.True(t, check("delayed").Status().Visible)
	_, err = db.ExecContext(ctx, `INSERT INTO saves_broker_recovery VALUES ($1,$2,now()+interval '5 minutes')`, savesOwnerDID, w.Origin)
	require.NoError(t, err)
	require.False(t, check("syncing").Status().Visible)
	setPilot(t, h, "on")
	_, err = db.ExecContext(ctx, `SELECT saves_replace_verified_archive($1,'read-archive','replacement')`, w.Origin)
	require.NoError(t, err)
	check("syncing")
	_, err = db.ExecContext(ctx, `UPDATE saves_broker_recovery SET retry_after=now()-interval '1 second' WHERE owner_did=$1 AND origin=$2`, savesOwnerDID, w.Origin)
	require.NoError(t, err)
	check("syncing")
	// Updating the marker also fenced the replacement. Clear only that fence.
	_, err = db.ExecContext(ctx, `SELECT saves_replace_verified_archive($1,'replacement','after-expiry')`, w.Origin)
	require.NoError(t, err)
	check("syncing")
	verify("after-expiry")
	var expired bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT retry_after<clock_timestamp() FROM saves_broker_recovery WHERE owner_did=$1 AND origin=$2`, savesOwnerDID, w.Origin).Scan(&expired))
	require.True(t, expired)
}

func TestSavedProjectionGroups(t *testing.T) {
	ctx := t.Context()
	s := newStreamFixture(t)
	w := s.owner
	const legacy = "at://did:web:posts.example/social.coves.community.post/old"
	comment := "at://did:web:" + strings.Repeat("z", 1500) + "/social.coves.community.comment/reply"
	early := time.Date(2025, 1, 1, 12, 0, 0, 123000, time.UTC)
	late := early.Add(time.Hour)
	var seq uint64
	fold := func(work SavesGrantWork, op, key, subject string, date time.Time) {
		t.Helper()
		seq++
		tx, err := s.db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		issue, err := savesindex.Fold(ctx, tx, work, saves.Change{Operation: op, Cursor: seq, Space: saves.SpaceURI(work.OwnerDID), Writer: work.OwnerDID.String(), Collection: "social.coves.feed.bookmark", Key: key, CID: streamCID, Subject: subject, SavedAt: date})
		require.NoError(t, err)
		require.Empty(t, issue)
		require.NoError(t, tx.Commit())
	}
	old, other, site := w, w, w
	old.Generation++
	other.Incarnation = "91cdcefc-52ec-43fc-b101-50252d8d80f8"
	site.Origin = "https://other.example"
	_, err := s.db.ExecContext(ctx, `INSERT INTO saves_enrollment_fences(owner_did,origin) VALUES ($1,$2)`, savesOwnerDID, site.Origin)
	require.NoError(t, err)
	for _, foreign := range []SavesGrantWork{old, other, site} {
		_, err = s.db.ExecContext(ctx, `INSERT INTO saves_catalogue VALUES ($1,$2,$3,$4)`, savesOwnerDID, foreign.Origin, foreign.Incarnation, foreign.Generation)
		require.NoError(t, err)
		fold(foreign, "create", "3l2rf77f6ww27", streamSubject, early.Add(-time.Hour))
	}
	// Keep even the incarnation identical so scoping by incarnation alone cannot pass.
	peer := w
	peer.OwnerDID = s.peer.OwnerDID
	_, err = s.db.ExecContext(ctx, `INSERT INTO saves_catalogue VALUES ($1,$2,$3,$4)`, peer.OwnerDID.String(), peer.Origin, peer.Incarnation, peer.Generation)
	require.NoError(t, err)
	fold(peer, "create", "3l2rf77f6ww26", streamSubject, late)
	fold(w, "create", streamKey, streamSubject, early)
	fold(w, "create", streamOther, streamSubject, late)
	fold(w, "create", "3l2rf77f6ww24", legacy, early)
	fold(w, "create", "3l2rf77f6ww25", comment, early)
	read := func(filter string, limit int, pos saves.Position, want ...string) ([]saves.Group, saves.Position) {
		t.Helper()
		groups, next, err := savesindex.Groups(ctx, s.db, w, filter, limit, pos)
		require.NoError(t, err)
		require.Len(t, groups, len(want))
		for i, subject := range want {
			require.Equal(t, subject, groups[i].Subject)
		}
		return groups, next
	}
	_, first := read("all", 1, saves.Position{}, comment)
	require.NotZero(t, first)
	groups, second := read("all", 1, first, streamSubject)
	require.NotZero(t, second)
	require.True(t, groups[0].SavedAt.Equal(early))
	require.ElementsMatch(t, []saves.Identity{{Key: streamKey, CID: streamCID}, {Key: streamOther, CID: streamCID}}, groups[0].Identities)
	_, end := read("all", 1, second, legacy)
	require.Zero(t, end)
	_, end = read("posts", 2, saves.Position{}, streamSubject, legacy)
	require.Zero(t, end)
	_, end = read("comments", 1, saves.Position{}, comment)
	require.Zero(t, end)
	fold(w, "delete", streamKey, "", time.Time{})
	groups, _ = read("all", 3, saves.Position{}, streamSubject, comment, legacy)
	require.True(t, groups[0].SavedAt.Equal(late))
	require.Equal(t, []saves.Identity{{Key: streamOther, CID: streamCID}}, groups[0].Identities)
	fold(w, "delete", "3l2rf77f6ww25", "", time.Time{})
	_, _, err = savesindex.Groups(ctx, s.db, w, "all", 1, first)
	require.ErrorIs(t, err, saves.ErrInvalidCursor)
}
