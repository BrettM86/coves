//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"encoding/base64"
	"net/url"
	"testing"
	"time"

	"Coves/internal/core/discover"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Discover Hot viewer sessions: every successful Discover Hot request by a
// signed-in viewer moves that viewer's row in discover_hot_viewer_sessions at
// database now. Failed and anonymous requests write nothing.
//
// Times are bracketed by SELECT now() before and after the request (separate
// autocommit statements), so a value written at the request's now() falls in
// [before, after]. Relations between stored values are asserted exactly.

// discoverHotSession is one discover_hot_viewer_sessions row.
type discoverHotSession struct {
	sessionStart, lastRequestAt, previousSessionEnd time.Time
}

// discoverHotSessionViewer creates a fresh signed-in viewer for one test.
func discoverHotSessionViewer(t *testing.T, db *sql.DB, prefix string) string {
	t.Helper()

	id := testkit.UniqueIDWithPrefix(t, prefix)
	did := "did:plc:" + id
	createTestUser(t, db, id+".test", did)
	return did
}

// seedDiscoverHotSession sets the viewer's row to the given offsets before
// database now (SQL interval literals such as '10 minutes') and returns the
// stored row as read back.
func seedDiscoverHotSession(t *testing.T, db *sql.DB, viewerDID, sessionStartAgo, lastRequestAgo, previousEndAgo string) discoverHotSession {
	t.Helper()

	_, err := db.ExecContext(context.Background(), `
		INSERT INTO discover_hot_viewer_sessions (viewer_did, session_start, last_request_at, previous_session_end)
		VALUES ($1, now() - $2::interval, now() - $3::interval, now() - $4::interval)
		ON CONFLICT (viewer_did) DO UPDATE SET
			session_start = EXCLUDED.session_start,
			last_request_at = EXCLUDED.last_request_at,
			previous_session_end = EXCLUDED.previous_session_end
	`, viewerDID, sessionStartAgo, lastRequestAgo, previousEndAgo)
	require.NoErrorf(t, err, "seeding the Discover Hot session of %s", viewerDID)

	row, ok := readDiscoverHotSession(t, db, viewerDID)
	require.Truef(t, ok, "the seeded session of %s reads back", viewerDID)
	return row
}

// readDiscoverHotSession returns the viewer's row and whether one exists.
func readDiscoverHotSession(t *testing.T, db *sql.DB, viewerDID string) (discoverHotSession, bool) {
	t.Helper()

	var row discoverHotSession
	err := db.QueryRowContext(context.Background(), `
		SELECT session_start, last_request_at, previous_session_end
		FROM discover_hot_viewer_sessions
		WHERE viewer_did = $1
	`, viewerDID).Scan(&row.sessionStart, &row.lastRequestAt, &row.previousSessionEnd)
	if err == sql.ErrNoRows {
		return discoverHotSession{}, false
	}
	require.NoErrorf(t, err, "reading the Discover Hot session of %s", viewerDID)
	return row, true
}

// databaseNow is the database's now() in its own autocommit statement.
func databaseNow(t *testing.T, db *sql.DB) time.Time {
	t.Helper()

	var now time.Time
	require.NoError(t, db.QueryRowContext(context.Background(), `SELECT now()`).Scan(&now))
	return now
}

// assertWithinBracket asserts before <= got <= after.
func assertWithinBracket(t *testing.T, got, before, after time.Time, label string) {
	t.Helper()

	assert.Falsef(t, got.Before(before), "%s %s is before the request bracket [%s, %s]", label, got, before, after)
	assert.Falsef(t, got.After(after), "%s %s is after the request bracket [%s, %s]", label, got, before, after)
}

// assertSameTime asserts two stored instants are equal.
func assertSameTime(t *testing.T, want, got time.Time, label string) {
	t.Helper()

	assert.Truef(t, want.Equal(got), "%s: want %s, got %s", label, want, got)
}

// assertDiscoverHotSessionUnchanged asserts the viewer's row still holds want.
func assertDiscoverHotSessionUnchanged(t *testing.T, db *sql.DB, viewerDID string, want discoverHotSession, label string) {
	t.Helper()

	got, ok := readDiscoverHotSession(t, db, viewerDID)
	require.Truef(t, ok, "%s: the session row still exists", label)
	assertSameTime(t, want.sessionStart, got.sessionStart, label+": session_start")
	assertSameTime(t, want.lastRequestAt, got.lastRequestAt, label+": last_request_at")
	assertSameTime(t, want.previousSessionEnd, got.previousSessionEnd, label+": previous_session_end")
}

// firstVisitCreditedRank is the base rank of a score-0 post with no hosted
// bonus whose whole age is credited: 1 / (0 + 2)^0.33 (python3).
const firstVisitCreditedRank = 0.7955364837549187

// firstVisitCreditedRankTolerance is relative. The first-visit window ends at
// the request's session_start while the snapshot's ranking time is the build's
// own clock reading; they may differ by milliseconds, and 1e-3 admits a
// difference of about twenty seconds. A build that gave no credit stores
// 1 / 7^0.33 ≈ 0.53 for this 5 h-old post.
const firstVisitCreditedRankTolerance = 1e-3

// B2: a viewer with no session row gets one on their first successful
// (terminal) page, with the 12 h first-visit away window, and the snapshot that
// request builds already ranks with that window.
func TestDiscoverRepo_HotFirstVisitCreatesSessionAndCreditsTheBuild(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	viewer := discoverHotSessionViewer(t, db, "dhsfirst")
	author := discoverHotSessionViewer(t, db, "dhsfirstauthor")
	community := federatedCommunity(t, db, "dhsfirst")
	createdAt := time.Now().Add(-5 * time.Hour).Truncate(time.Second)
	uri := seedDistinguishableBonusPost(t, db, community, author, 0, createdAt, func(string) bool { return true })
	repository := NewDiscoverRepository(db, hostedBonusCursorSecret).(*postgresDiscoverRepo)

	_, exists := readDiscoverHotSession(t, db, viewer)
	require.False(t, exists, "fixture: the viewer has no session row yet")

	before := databaseNow(t, db)
	page, cursor := readDiscoverHotRoot(t, repository, viewer, 10)
	after := databaseNow(t, db)
	require.Equal(t, []string{uri}, page)
	require.Nil(t, cursor, "the measured page is terminal")

	row, exists := readDiscoverHotSession(t, db, viewer)
	require.True(t, exists, "a successful first visit creates the viewer's session row")
	assertWithinBracket(t, row.sessionStart, before, after, "session_start")
	assertSameTime(t, row.sessionStart, row.lastRequestAt, "last_request_at equals session_start on a first visit")
	assertSameTime(t, row.sessionStart.Add(-12*time.Hour), row.previousSessionEnd,
		"previous_session_end is 12 h before session_start on a first visit")

	snapshot := readPersistedDiscoverHotSnapshot(t, db, viewer)
	assertSameTime(t, snapshot.rankingTime, row.sessionStart, "session_start is the build's ranking time")
	assertSameTime(t, snapshot.rankingTime, row.lastRequestAt, "last_request_at is the build's ranking time")
	require.Contains(t, snapshot.baseRanks, uri)
	assert.InEpsilon(t, firstVisitCreditedRank, snapshot.baseRanks[uri], firstVisitCreditedRankTolerance,
		"the first-visit window credits the 5 h-old post's whole age at build")
}

// B3: the session transitions at a successful request, on the first page and
// on a cursor page, on a nonterminal page and on a terminal one.
func TestDiscoverRepo_HotSessionTransitions(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	// Three candidates: limit 2 is a nonterminal first page, limit 10 a
	// terminal one, and page 2 at limit 2 is terminal.
	seedDiscoverHotSnapshotCandidates(t, db, "session-transitions", []int{300, 200, 100})
	repository := NewDiscoverRepository(db, "session-transitions-secret").(*postgresDiscoverRepo)
	ctx := context.Background()

	type expectation int
	const (
		lastRequestMoves expectation = iota
		unchanged
		newSession
	)
	for _, row := range []struct {
		name        string
		lastRequest string
		cursorPage  bool
		limit       int
		terminal    bool
		want        expectation
	}{
		{name: "10 minutes since the last request continues the session", lastRequest: "10 minutes", limit: 2, terminal: false, want: lastRequestMoves},
		{name: "30 seconds since the last request writes nothing", lastRequest: "30 seconds", limit: 10, terminal: true, want: unchanged},
		{name: "31 minutes since the last request starts a new session", lastRequest: "31 minutes", limit: 10, terminal: true, want: newSession},
		{name: "a cursor page continues the session", lastRequest: "10 minutes", cursorPage: true, limit: 2, terminal: true, want: lastRequestMoves},
	} {
		t.Run(row.name, func(t *testing.T) {
			viewer := discoverHotSessionViewer(t, db, "dhstrans")
			request := discoverHotTestRequest{ViewerDID: viewer, Limit: row.limit}
			if row.cursorPage {
				// Page 1 writes the row itself; the reseed below replaces it.
				_, cursor := readDiscoverHotRoot(t, repository, viewer, row.limit)
				require.NotNil(t, cursor, "fixture: page 1 continues")
				request.Cursor = cursor
			}
			seeded := seedDiscoverHotSession(t, db, viewer, "2 hours", row.lastRequest, "5 hours")

			before := databaseNow(t, db)
			_, next, err := getDiscoverHotViaGenerator(ctx, repository, request)
			after := databaseNow(t, db)
			require.NoError(t, err)
			require.Equalf(t, row.terminal, next == nil, "the measured page is terminal=%v", row.terminal)

			switch row.want {
			case unchanged:
				assertDiscoverHotSessionUnchanged(t, db, viewer, seeded, "within the 1-minute throttle")
			case lastRequestMoves:
				got, ok := readDiscoverHotSession(t, db, viewer)
				require.True(t, ok)
				assertWithinBracket(t, got.lastRequestAt, before, after, "last_request_at")
				assertSameTime(t, seeded.sessionStart, got.sessionStart, "session_start is unchanged")
				assertSameTime(t, seeded.previousSessionEnd, got.previousSessionEnd, "previous_session_end is unchanged")
			case newSession:
				got, ok := readDiscoverHotSession(t, db, viewer)
				require.True(t, ok)
				assertSameTime(t, seeded.lastRequestAt, got.previousSessionEnd,
					"previous_session_end is the old last_request_at")
				assertWithinBracket(t, got.sessionStart, before, after, "session_start")
				assertSameTime(t, got.sessionStart, got.lastRequestAt, "last_request_at equals the new session_start")
			}
		})
	}
}

// B3: the 30-minute session gap and the 1-minute write throttle hold exactly
// at their boundaries, and last_request_at never moves backwards. Each request
// instant is the seeded last_request_at plus an offset, so it is exact to the
// microsecond that timestamptz stores.
func TestRecordDiscoverHotSession_GapAndThrottleBoundaries(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()

	type expectation int
	const (
		lastRequestMoves expectation = iota
		unchanged
		newSession
	)
	for _, row := range []struct {
		name             string
		sinceLastRequest time.Duration
		want             expectation
	}{
		{name: "exactly 30 minutes since the last request continues the session", sinceLastRequest: 30 * time.Minute, want: lastRequestMoves},
		{name: "30 minutes and 1 microsecond since the last request starts a new session", sinceLastRequest: 30*time.Minute + time.Microsecond, want: newSession},
		{name: "59.999 seconds since the last request writes nothing", sinceLastRequest: 59999 * time.Millisecond, want: unchanged},
		{name: "exactly 1 minute since the last request moves last_request_at", sinceLastRequest: time.Minute, want: lastRequestMoves},
		{name: "a request 2 minutes before the last request writes nothing", sinceLastRequest: -2 * time.Minute, want: unchanged},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()

			viewer := discoverHotSessionViewer(t, db, "dhsbound")
			seeded := seedDiscoverHotSession(t, db, viewer, "2 hours", "40 minutes", "5 hours")
			at := seeded.lastRequestAt.Add(row.sinceLastRequest).Truncate(time.Microsecond)

			window, err := discoverHotSessionWindow(ctx, db, viewer, at)
			require.NoError(t, err)

			tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			require.NoError(t, recordDiscoverHotSession(ctx, tx, viewer, at))
			require.NoError(t, tx.Commit())

			switch row.want {
			case unchanged:
				assertDiscoverHotSessionUnchanged(t, db, viewer, seeded, row.name)
			case lastRequestMoves:
				got, ok := readDiscoverHotSession(t, db, viewer)
				require.True(t, ok)
				assertSameTime(t, at, got.lastRequestAt, "last_request_at is the request instant")
				assertSameTime(t, seeded.sessionStart, got.sessionStart, "session_start is unchanged")
				assertSameTime(t, seeded.previousSessionEnd, got.previousSessionEnd, "previous_session_end is unchanged")
			case newSession:
				got, ok := readDiscoverHotSession(t, db, viewer)
				require.True(t, ok)
				assertSameTime(t, at, got.sessionStart, "session_start is the request instant")
				assertSameTime(t, at, got.lastRequestAt, "last_request_at is the request instant")
				assertSameTime(t, seeded.lastRequestAt, got.previousSessionEnd, "previous_session_end is the old last_request_at")
			}

			// The build's projected window is the window the write commits.
			committed, ok := readDiscoverHotSession(t, db, viewer)
			require.True(t, ok)
			assertSameTime(t, committed.previousSessionEnd, window.Start, "the projected window starts at the committed previous_session_end")
			assertSameTime(t, committed.sessionStart, window.End, "the projected window ends at the committed session_start")
		})
	}
}

// B4: a failed request leaves an update-eligible row untouched, and an
// anonymous request writes no row.
func TestDiscoverRepo_HotFailedAndAnonymousRequestsWriteNoSession(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("invalid cursor", func(t *testing.T) {
		t.Parallel()

		db := testkit.DB(t)
		seedDiscoverHotSnapshotCandidates(t, db, "session-invalid-cursor", []int{300, 200, 100})
		repository := NewDiscoverRepository(db, "session-invalid-cursor-secret").(*postgresDiscoverRepo)
		viewer := discoverHotSessionViewer(t, db, "dhsinvalid")

		_, cursor := readDiscoverHotRoot(t, repository, viewer, 2)
		require.NotNil(t, cursor, "fixture: page 1 continues")
		decoded, err := base64.StdEncoding.DecodeString(*cursor)
		require.NoError(t, err)
		decoded[len(decoded)-1] ^= 0x01
		tampered := base64.StdEncoding.EncodeToString(decoded)
		seeded := seedDiscoverHotSession(t, db, viewer, "2 hours", "10 minutes", "5 hours")

		feed, next, err := getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{
			ViewerDID: viewer, Limit: 2, Cursor: &tampered,
		})
		require.ErrorIs(t, err, discover.ErrInvalidCursor)
		assert.Empty(t, feed)
		assert.Nil(t, next)
		assertDiscoverHotSessionUnchanged(t, db, viewer, seeded, "after an InvalidCursor rejection")
	})

	t.Run("exhausted snapshot build budget", func(t *testing.T) {
		t.Parallel()

		db := testkit.DB(t)
		seedDiscoverHotSnapshotCandidates(t, db, "session-build-budget", []int{300, 200, 100})
		viewer := discoverHotSessionViewer(t, db, "dhsbudget")

		// The anonymous build spends this database's one build per minute.
		_, _, err := getDiscoverHotViaGenerator(ctx, newRateLimitedDiscoverHotRepository(db, "session-build-budget-secret", 1),
			discoverHotTestRequest{Limit: 10})
		require.NoError(t, err, "fixture: the anonymous build spends the budget")
		seeded := seedDiscoverHotSession(t, db, viewer, "2 hours", "10 minutes", "5 hours")

		feed, next, err := getDiscoverHotViaGenerator(ctx, newRateLimitedDiscoverHotRepository(db, "session-build-budget-secret", 1),
			discoverHotTestRequest{ViewerDID: viewer, Limit: 10})
		require.ErrorIs(t, err, discover.ErrDiscoverUnavailable)
		assert.Empty(t, feed)
		assert.Nil(t, next)
		assertDiscoverHotSessionUnchanged(t, db, viewer, seeded, "after a DiscoverUnavailable refusal")
	})

	t.Run("anonymous", func(t *testing.T) {
		t.Parallel()

		db := testkit.DB(t)
		expected := seedDiscoverHotSnapshotCandidates(t, db, "session-anonymous", []int{300, 200, 100})
		repository := NewDiscoverRepository(db, "session-anonymous-secret").(*postgresDiscoverRepo)

		page, _ := readDiscoverHotRoot(t, repository, "", 10)
		require.Equal(t, expected, page)

		var anonymousRows int
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT count(*) FROM discover_hot_viewer_sessions WHERE viewer_did = ''`).Scan(&anonymousRows))
		assert.Zero(t, anonymousRows, "an anonymous request writes no session row")
	})
}

// B8: each Discover Hot entry path records the signed-in viewer's session.
func TestGetFeedDiscoverHot_EntryPathsRecordViewerSession(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	viewers := []string{"did:plc:dhswirefeed", "did:plc:dhswirediscohot", "did:plc:dhswirediscodef"}
	seedDiscoverHotPathsFixture(t, db, time.Now().Add(-4*time.Hour).Truncate(time.Second), viewers...)
	h := newGetFeedHarness(t, db, 0, viewers...)

	for _, row := range []struct {
		name   string
		path   string
		params url.Values
		viewer string
	}{
		{name: "getFeed feed=discover-hot", path: getFeedPath, params: url.Values{"scope": {"all"}, "feed": {h.discoverHotFeedURI()}}, viewer: viewers[0]},
		{name: "getDiscover sort=hot", path: getDiscoverPath, params: url.Values{"sort": {"hot"}}, viewer: viewers[1]},
		{name: "getDiscover with no sort", path: getDiscoverPath, params: url.Values{}, viewer: viewers[2]},
	} {
		t.Run(row.name, func(t *testing.T) {
			_, exists := readDiscoverHotSession(t, db, row.viewer)
			require.False(t, exists, "fixture: a fresh viewer has no session row")

			h.getFeedPage(t, row.path, row.params, row.viewer)

			_, exists = readDiscoverHotSession(t, db, row.viewer)
			assert.Truef(t, exists, "%s records the viewer's session", row.name)
		})
	}
}

// discoverHotAwayCreditCap is the most away credit a post can receive.
const discoverHotAwayCreditCap = 12 * time.Hour

// expectedAwayCredit is the part of a post's life, [createdAt, rankingTime],
// that falls inside the away window [previousSessionEnd, sessionStart],
// capped at 12 h. It is computed from timestamps read back from the database.
func expectedAwayCredit(createdAt, rankingTime time.Time, session discoverHotSession) time.Duration {
	start, end := createdAt, rankingTime
	if session.previousSessionEnd.After(start) {
		start = session.previousSessionEnd
	}
	if session.sessionStart.Before(end) {
		end = session.sessionStart
	}
	credit := end.Sub(start)
	if credit < 0 {
		return 0
	}
	if credit > discoverHotAwayCreditCap {
		return discoverHotAwayCreditCap
	}
	return credit
}

// B5: a signed-in viewer's snapshot ranks every non-negative post with the
// away credit of the viewer's stored session window, the same credit again on
// a rebuild later in the session; an anonymous snapshot gives no credit.
func TestDiscoverRepo_HotBuildAppliesTheViewersAwayCredit(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	viewer := discoverHotSessionViewer(t, db, "dhscredit")
	author := discoverHotSessionViewer(t, db, "dhscreditauthor")
	community := federatedCommunity(t, db, "dhscredit")
	repository := NewDiscoverRepository(db, hostedBonusCursorSecret).(*postgresDiscoverRepo)

	// A 6 h absence that ended 10 minutes ago; the viewer is in session.
	session := seedDiscoverHotSession(t, db, viewer, "10 minutes", "1 minute", "6 hours 10 minutes")
	now := time.Now().Truncate(time.Second)
	noBonus := func(string) bool { return true }

	type post struct {
		name      string
		score     int
		createdAt time.Time
		uri       string
	}
	posts := []*post{
		{name: "created before the absence", score: 0, createdAt: now.Add(-8 * time.Hour)},
		{name: "created during the absence", score: 5, createdAt: now.Add(-4 * time.Hour)},
		{name: "created after session_start", score: 3, createdAt: now.Add(-5 * time.Minute)},
	}
	for _, p := range posts {
		p.uri = seedDistinguishableBonusPost(t, db, community, author, p.score, p.createdAt, noBonus)
	}

	// Fixture: the window credits the first two posts enough to move their
	// rank, and the third not at all.
	require.Equal(t, 6*time.Hour, expectedAwayCredit(posts[0].createdAt, now, session),
		"fixture: the pre-absence post is credited the whole absence")
	require.Greater(t, expectedAwayCredit(posts[1].createdAt, now, session), 3*time.Hour,
		"fixture: the in-absence post is credited most of its life")
	require.Zero(t, expectedAwayCredit(posts[2].createdAt, now, session),
		"fixture: the post created after session_start gets no credit")

	assertCredited := func(t *testing.T, snapshot persistedDiscoverHotSnapshot, window discoverHotSession, label string) {
		t.Helper()
		for _, p := range posts {
			require.Containsf(t, snapshot.baseRanks, p.uri, "%s: %s is a candidate", label, p.name)
			credit := expectedAwayCredit(p.createdAt, snapshot.rankingTime, window)
			want := discover.DiscoverHotRank(p.score, p.createdAt.Add(credit), snapshot.rankingTime,
				neutralCommunityAdjustment, 0, discover.DiscoverHotAwayWindow{})
			if credit > 0 {
				uncredited := discover.DiscoverHotRank(p.score, p.createdAt, snapshot.rankingTime,
					neutralCommunityAdjustment, 0, discover.DiscoverHotAwayWindow{})
				require.Greaterf(t, want/uncredited, 1.01,
					"fixture: %s's credit of %s must move its rank measurably", p.name, credit)
			}
			assert.InEpsilonf(t, want, snapshot.baseRanks[p.uri], hostedBonusRankTolerance,
				"%s: %s is ranked with an away credit of %s", label, p.name, credit)
		}
	}

	page, _ := readDiscoverHotRoot(t, repository, viewer, 10)
	require.ElementsMatch(t, []string{posts[0].uri, posts[1].uri, posts[2].uri}, page)
	first := readPersistedDiscoverHotSnapshot(t, db, viewer)
	assertCredited(t, first, session, "first build")

	// Age the first snapshot out of the 30 s reuse window so the next request
	// in the same session builds again.
	_, err := db.ExecContext(ctx, `
		UPDATE discover_hot_snapshots SET created_at = created_at - interval '1 minute' WHERE id = $1
	`, first.id)
	require.NoError(t, err)

	page, _ = readDiscoverHotRoot(t, repository, viewer, 10)
	require.ElementsMatch(t, []string{posts[0].uri, posts[1].uri, posts[2].uri}, page)
	second := readPersistedDiscoverHotSnapshot(t, db, viewer)
	require.NotEqual(t, first.id, second.id, "fixture: the second request builds a new snapshot")
	assertCredited(t, second, session, "rebuild in the same session")

	page, _ = readDiscoverHotRoot(t, repository, "", 10)
	require.ElementsMatch(t, []string{posts[0].uri, posts[1].uri, posts[2].uri}, page)
	anonymous := readPersistedDiscoverHotSnapshot(t, db, "")
	for _, p := range posts {
		require.Contains(t, anonymous.baseRanks, p.uri)
		want := discover.DiscoverHotRank(p.score, p.createdAt, anonymous.rankingTime,
			neutralCommunityAdjustment, 0, discover.DiscoverHotAwayWindow{})
		assert.InEpsilonf(t, want, anonymous.baseRanks[p.uri], hostedBonusRankTolerance,
			"anonymous: %s gets no away credit", p.name)
	}
}

// B7: erasing a viewer deletes that viewer's session row and no other.
func TestUserRepo_Delete_RemovesOnlyTheErasedViewersDiscoverHotSession(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	erased := discoverHotSessionViewer(t, db, "dhserase")
	kept := discoverHotSessionViewer(t, db, "dhskeep")
	seedDiscoverHotSession(t, db, erased, "2 hours", "10 minutes", "5 hours")
	keptSession := seedDiscoverHotSession(t, db, kept, "3 hours", "20 minutes", "6 hours")

	require.NoError(t, NewUserRepository(db).Delete(context.Background(), erased))

	_, exists := readDiscoverHotSession(t, db, erased)
	assert.False(t, exists, "erasing a viewer deletes their Discover Hot session row")
	assertDiscoverHotSessionUnchanged(t, db, kept, keptSession, "another viewer's session after the erasure")
}

// B7: a viewer with a committed erasure marker is served Discover Hot but
// gets no session row, from the page that builds the snapshot, from a cursor
// page, or from a first page that reuses the snapshot. Guard: passes for any
// writer that honours the marker.
func TestDiscoverRepo_HotWritesNoSessionForAnErasedViewer(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := testkit.DB(t)
	expected := seedDiscoverHotSnapshotCandidates(t, db, "session-erased-viewer", []int{300, 200, 100})
	repository := NewDiscoverRepository(db, "session-erased-viewer-secret").(*postgresDiscoverRepo)
	viewer := "did:plc:" + testkit.UniqueIDWithPrefix(t, "dhserased")
	_, err := db.ExecContext(ctx, `INSERT INTO deleted_accounts (did) VALUES ($1)`, viewer)
	require.NoError(t, err)

	page, cursor := readDiscoverHotRoot(t, repository, viewer, 2)
	require.Equal(t, expected[:2], page)
	require.NotNil(t, cursor, "fixture: page 1 continues")
	_, exists := readDiscoverHotSession(t, db, viewer)
	assert.False(t, exists, "the page that builds the snapshot writes no session row for an erased viewer")

	feed, next, err := getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{
		ViewerDID: viewer, Limit: 2, Cursor: cursor,
	})
	require.NoError(t, err)
	require.Equal(t, expected[2:], discoverURIs(feed))
	assert.Nil(t, next, "fixture: page 2 is terminal")
	_, exists = readDiscoverHotSession(t, db, viewer)
	assert.False(t, exists, "a cursor page writes no session row for an erased viewer")

	page, _ = readDiscoverHotRoot(t, repository, viewer, 10)
	require.Equal(t, expected, page)
	require.Equal(t, 1, countDiscoverHotSnapshots(t, db, viewer), "fixture: the second first page reuses the snapshot")
	_, exists = readDiscoverHotSession(t, db, viewer)
	assert.False(t, exists, "a first page that reuses the snapshot writes no session row for an erased viewer")
}

// sessionTransitionCreditTolerance bounds how far the credit a build used may
// sit from the credit computed from the row read back afterwards. The window
// end is the request's session_start while the snapshot's ranking time is the
// build's own clock reading; the two can differ by the length of the request.
const sessionTransitionCreditTolerance = 5 * time.Second

// B9: a request that starts a new session builds its snapshot with the window
// of the new session, not the stale stored one, and a page that fails after
// the build writes no session transition.
func TestDiscoverRepo_HotBuildRanksWithTheTransitionedSessionWindow(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	noBonus := func(string) bool { return true }

	// The stored row is 7 h past its last request, so this request starts a
	// new session with the away window [last_request_at, now]. The stale stored
	// window [now-20h, now-19h] would credit these posts differently.
	const (
		staleSessionStartAgo = "19 hours"
		lastRequestAgo       = "7 hours"
		stalePreviousEndAgo  = "20 hours"
	)

	t.Run("the build ranks with the new session's window and the page commits it", func(t *testing.T) {
		t.Parallel()

		db := testkit.DB(t)
		viewer := discoverHotSessionViewer(t, db, "dhsorder")
		author := discoverHotSessionViewer(t, db, "dhsorderauthor")
		community := federatedCommunity(t, db, "dhsorder")
		repository := NewDiscoverRepository(db, hostedBonusCursorSecret).(*postgresDiscoverRepo)

		now := time.Now().Truncate(time.Second)
		type post struct {
			name      string
			score     int
			createdAt time.Time
			uri       string
		}
		posts := []*post{
			{name: "created before the stale window", score: 0, createdAt: now.Add(-21 * time.Hour)},
			{name: "created between the stale window and the old last request", score: 4, createdAt: now.Add(-10 * time.Hour)},
			{name: "created after the old last request", score: 2, createdAt: now.Add(-3 * time.Hour)},
		}
		for _, p := range posts {
			p.uri = seedDistinguishableBonusPost(t, db, community, author, p.score, p.createdAt, noBonus)
		}
		seeded := seedDiscoverHotSession(t, db, viewer, staleSessionStartAgo, lastRequestAgo, stalePreviousEndAgo)

		before := databaseNow(t, db)
		page, cursor := readDiscoverHotRoot(t, repository, viewer, 2)
		after := databaseNow(t, db)
		require.Len(t, page, 2)
		require.NotNil(t, cursor, "fixture: the measured first page is nonterminal")

		row, exists := readDiscoverHotSession(t, db, viewer)
		require.True(t, exists)
		assertSameTime(t, seeded.lastRequestAt, row.previousSessionEnd,
			"previous_session_end is the old last_request_at")
		assertWithinBracket(t, row.sessionStart, before, after, "session_start")
		assertSameTime(t, row.sessionStart, row.lastRequestAt, "last_request_at equals the new session_start")

		snapshot := readPersistedDiscoverHotSnapshot(t, db, viewer)
		assertSameTime(t, snapshot.rankingTime, row.sessionStart, "session_start is the build's ranking time")
		assertSameTime(t, snapshot.rankingTime, row.lastRequestAt, "last_request_at is the build's ranking time")
		newWindow := discoverHotSession{previousSessionEnd: seeded.lastRequestAt, sessionStart: row.sessionStart}
		rankWithCredit := func(p *post, credit time.Duration) float64 {
			return discover.DiscoverHotRank(p.score, p.createdAt.Add(credit), snapshot.rankingTime,
				neutralCommunityAdjustment, 0, discover.DiscoverHotAwayWindow{})
		}
		for _, p := range posts {
			require.Containsf(t, snapshot.baseRanks, p.uri, "%s is a candidate", p.name)
			credit := expectedAwayCredit(p.createdAt, snapshot.rankingTime, newWindow)
			staleCredit := expectedAwayCredit(p.createdAt, snapshot.rankingTime, seeded)
			require.Greaterf(t, rankWithCredit(p, credit)/rankWithCredit(p, staleCredit), 1.01,
				"fixture: %s's new-session credit %s must rank measurably above its stale-window credit %s",
				p.name, credit, staleCredit)

			// Rank grows with credit, so a credit within the tolerance of the
			// expected one stores a rank between these two.
			low := rankWithCredit(p, credit-sessionTransitionCreditTolerance)
			high := rankWithCredit(p, credit+sessionTransitionCreditTolerance)
			got := snapshot.baseRanks[p.uri]
			assert.Truef(t, got >= low && got <= high,
				"%s is ranked with the new session's credit %s (±%s): want a rank in [%v, %v], got %v (stale-window credit %s ranks %v)",
				p.name, credit, sessionTransitionCreditTolerance, low, high, got, staleCredit, rankWithCredit(p, staleCredit))
		}
	})

	t.Run("a page that fails after the build leaves the row unchanged", func(t *testing.T) {
		t.Parallel()

		db := testkit.DB(t)
		seedDiscoverHotSnapshotCandidates(t, db, "session-checkpoint-full", []int{300, 200, 100})
		viewer := discoverHotSessionViewer(t, db, "dhscheckfull")
		newRepository := func() *postgresDiscoverRepo {
			repository := NewDiscoverRepository(db, "session-checkpoint-full-secret").(*postgresDiscoverRepo)
			repository.discoverHotStoredCheckpointLimit = 1
			return repository
		}

		// An anonymous nonterminal first page stores this database's one
		// allowed checkpoint.
		_, fillCursor, err := getDiscoverHotViaGenerator(ctx, newRepository(), discoverHotTestRequest{Limit: 1})
		require.NoError(t, err, "fixture: the anonymous page fills the checkpoint limit")
		require.NotNil(t, fillCursor, "fixture: the anonymous page is nonterminal")
		seeded := seedDiscoverHotSession(t, db, viewer, staleSessionStartAgo, lastRequestAgo, stalePreviousEndAgo)

		feed, next, err := getDiscoverHotViaGenerator(ctx, newRepository(), discoverHotTestRequest{ViewerDID: viewer, Limit: 1})
		require.ErrorIs(t, err, discover.ErrDiscoverUnavailable)
		assert.Empty(t, feed)
		assert.Nil(t, next)
		assertDiscoverHotSessionUnchanged(t, db, viewer, seeded, "after a checkpoint-limit refusal")
	})
}

// B9: when a first-page request overlaps another request by the same viewer,
// the session row the first page commits holds the window its snapshot ranked
// with. The other request (a cursor page) writes the row and holds it
// uncommitted while the first page builds, so the build projects from the row
// the other request has not yet replaced; the first page's write then waits on
// that row and runs after the other request commits. When the other request
// committed a newer session than the build ranked with, the newer session
// survives: the build's write never moves the window backwards.
func TestDiscoverRepo_HotOverlappingRequestCommitsTheWindowTheBuildRankedWith(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	noBonus := func(string) bool { return true }

	// The seeded row holds a 6 h absence that ended 1 hour ago.
	const (
		sessionStartAgo = "1 hour"
		previousEndAgo  = "7 hours"
	)
	for _, row := range []struct {
		name string
		// lastRequestAgo places the seeded last_request_at before the build.
		lastRequestAgo string
		// sinceLastRequest is the other request's instant after the seeded
		// last_request_at.
		sinceLastRequest time.Duration
		// buildStartsSession is whether the build projects a new session from
		// the seeded row.
		buildStartsSession bool
	}{
		{
			// The build, 30 min 20 s after the last request, starts a new
			// session; the other request, at 29 min 59 s, continues the old one
			// and lands within a minute before the build.
			name:               "the build starts a new session and the other request, just before it, continues the old one",
			lastRequestAgo:     "30 minutes 20 seconds",
			sinceLastRequest:   29*time.Minute + 59*time.Second,
			buildStartsSession: true,
		},
		{
			// The build, 29 min 40 s after the last request, continues the
			// session; the other request, at 30 min 1 s, lands after the build
			// and starts a new session from the row the build saw. That newer
			// session survives the build's write.
			name:               "the build continues the session and the other request, just after it, starts a new one",
			lastRequestAgo:     "29 minutes 40 seconds",
			sinceLastRequest:   30*time.Minute + time.Second,
			buildStartsSession: false,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()

			db := testkit.DB(t)
			viewer := discoverHotSessionViewer(t, db, "dhsoverlap")
			author := discoverHotSessionViewer(t, db, "dhsoverlapauthor")
			community := federatedCommunity(t, db, "dhsoverlap")
			createdAt := time.Now().Add(-8 * time.Hour).Truncate(time.Second)
			uri := seedDistinguishableBonusPost(t, db, community, author, 0, createdAt, noBonus)
			repository := NewDiscoverRepository(db, hostedBonusCursorSecret).(*postgresDiscoverRepo)
			repository.discoverHotWorkDeadline = 10 * time.Second

			seeded := seedDiscoverHotSession(t, db, viewer, sessionStartAgo, row.lastRequestAgo, previousEndAgo)
			otherAt := seeded.lastRequestAt.Add(row.sinceLastRequest).Truncate(time.Microsecond)

			// The other request writes the row and holds it uncommitted.
			otherTx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			require.NoError(t, err)
			defer func() { _ = otherTx.Rollback() }()
			var otherPID int
			require.NoError(t, otherTx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&otherPID))
			require.NoError(t, recordDiscoverHotSession(ctx, otherTx, viewer, otherAt))

			type pageResult struct {
				page []string
				err  error
			}
			results := make(chan pageResult, 1)
			go func() {
				feed, _, requestErr := getDiscoverHotViaGenerator(ctx, repository, discoverHotTestRequest{ViewerDID: viewer, Limit: 10})
				results <- pageResult{page: discoverURIs(feed), err: requestErr}
			}()

			testkit.WaitFor(t, 5*time.Second, func() (bool, error) {
				var waiting bool
				err := db.QueryRowContext(ctx, `
					SELECT EXISTS (
						SELECT 1 FROM pg_locks
						WHERE NOT granted AND $1 = ANY(pg_blocking_pids(pid))
					)
				`, otherPID).Scan(&waiting)
				return waiting, err
			}, testkit.WithDescription("the first page's session write waiting on the other request's row"))
			require.NoError(t, otherTx.Commit())

			result := <-results
			require.NoError(t, result.err)
			require.Equal(t, []string{uri}, result.page)

			snapshot := readPersistedDiscoverHotSnapshot(t, db, viewer)
			require.Equalf(t, row.buildStartsSession, snapshot.rankingTime.Sub(seeded.lastRequestAt) > discover.DiscoverHotSessionGap,
				"fixture: the build at %s starts a new session=%v from last_request_at %s",
				snapshot.rankingTime, row.buildStartsSession, seeded.lastRequestAt)

			// rankedWith is the window the build projected from the seeded row.
			rankedWith := seeded
			want := discoverHotSession{
				previousSessionEnd: seeded.lastRequestAt,
				sessionStart:       otherAt,
				lastRequestAt:      otherAt,
			}
			if row.buildStartsSession {
				require.Less(t, snapshot.rankingTime.Sub(otherAt), discover.DiscoverHotSessionWriteThrottle,
					"fixture: the build lands within the write throttle after the other request")
				want = discoverHotSession{
					previousSessionEnd: seeded.lastRequestAt,
					sessionStart:       snapshot.rankingTime,
					lastRequestAt:      snapshot.rankingTime,
				}
				rankedWith = want
			} else {
				require.True(t, otherAt.After(snapshot.rankingTime),
					"fixture: the other request's instant %s is after the build's ranking time %s", otherAt, snapshot.rankingTime)
			}

			committed, ok := readDiscoverHotSession(t, db, viewer)
			require.True(t, ok)
			assertSameTime(t, want.previousSessionEnd, committed.previousSessionEnd, "previous_session_end is the start of the newest session window")
			assertSameTime(t, want.sessionStart, committed.sessionStart, "session_start is the end of the newest session window")
			assertSameTime(t, want.lastRequestAt, committed.lastRequestAt, "last_request_at is the later of the two requests")

			// The snapshot's stored rank is the rank under the window the build
			// ranked with.
			credit := expectedAwayCredit(createdAt, snapshot.rankingTime, rankedWith)
			rank := discover.DiscoverHotRank(0, createdAt.Add(credit), snapshot.rankingTime,
				neutralCommunityAdjustment, 0, discover.DiscoverHotAwayWindow{})
			require.Contains(t, snapshot.baseRanks, uri)
			assert.InEpsilonf(t, rank, snapshot.baseRanks[uri], hostedBonusRankTolerance,
				"the snapshot ranks the 8 h-old post with the credit %s of the window it ranked with", credit)
		})
	}
}
