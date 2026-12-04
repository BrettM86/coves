//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/users"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// covesProfileRecordSession is one oauth_sessions row seeded for a candidate.
type covesProfileRecordSession struct {
	sessionID string
	createdAt time.Time
	updatedAt time.Time
	expiresAt time.Time
}

// covesProfileRecordUser is one users row seeded for the candidate queries.
type covesProfileRecordUser struct {
	did         string
	createdAt   time.Time
	indexSource string
	origin      sql.NullString
	seenAt      sql.NullTime
	aggregator  bool
	sessions    []covesProfileRecordSession
}

var (
	covesProfileRecordFuture = time.Date(2099, time.January, 1, 0, 0, 0, 0, time.UTC)
	covesProfileRecordPast   = time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)
)

// covesProfileRecordLiveSession is an unexpired session updated at updatedAt.
func covesProfileRecordLiveSession(sessionID string, updatedAt time.Time) covesProfileRecordSession {
	return covesProfileRecordSession{
		sessionID: sessionID,
		createdAt: time.Date(2025, time.June, 1, 0, 0, 0, 0, time.UTC),
		updatedAt: updatedAt,
		expiresAt: covesProfileRecordFuture,
	}
}

func seedCovesProfileRecordUsers(t *testing.T, db *sql.DB, rows []covesProfileRecordUser) {
	t.Helper()
	ctx := context.Background()
	for _, row := range rows {
		_, err := db.ExecContext(ctx, `INSERT INTO users (did, handle, pds_url, created_at, index_source, origin, coves_profile_record_seen_at)
			VALUES ($1, $2, 'https://pds.profile-record.test', $3, $4, $5, $6)`,
			row.did, row.did[len("did:plc:"):]+".profile-record.test", row.createdAt, row.indexSource, row.origin, row.seenAt)
		require.NoError(t, err, "seeding users row %s", row.did)
		if row.aggregator {
			_, err = db.ExecContext(ctx, `INSERT INTO aggregators (did, display_name, record_uri, record_cid) VALUES ($1, 'Profile record aggregator', $2, 'bafyaggregator')`,
				row.did, "at://"+row.did+"/social.coves.aggregator.service/self")
			require.NoError(t, err, "seeding aggregators row %s", row.did)
		}
		for _, session := range row.sessions {
			_, err = db.ExecContext(ctx, `INSERT INTO oauth_sessions (did, handle, pds_url, access_token, refresh_token, dpop_private_jwk, auth_server_iss, expires_at, session_id, created_at, updated_at)
				VALUES ($1, 'session.profile-record.test', 'https://pds.profile-record.test', 'access', 'refresh', '{}', 'https://auth.profile-record.test', $2, $3, $4, $5)`,
				row.did, session.expiresAt, session.sessionID, session.createdAt, session.updatedAt)
			require.NoError(t, err, "seeding oauth_sessions row %s/%s", row.did, session.sessionID)
		}
	}
}

// covesProfileRecordRows is the shared fixture. DIDs sort in the order listed.
func covesProfileRecordRows() []covesProfileRecordUser {
	return []covesProfileRecordUser{
		{
			// Two unexpired interactive sessions: sess-new was updated last
			// although sess-old was created later. The apikey session and the
			// expired session were updated later still and must not be chosen.
			did:         "did:plc:cpra-eligible",
			createdAt:   time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC),
			indexSource: "account",
			sessions: []covesProfileRecordSession{
				{sessionID: "sess-new", createdAt: time.Date(2025, time.December, 1, 0, 0, 0, 0, time.UTC), updatedAt: time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC), expiresAt: covesProfileRecordFuture},
				{sessionID: "sess-old", createdAt: time.Date(2026, time.January, 15, 0, 0, 0, 0, time.UTC), updatedAt: time.Date(2026, time.January, 20, 0, 0, 0, 0, time.UTC), expiresAt: covesProfileRecordFuture},
				{sessionID: "apikey", createdAt: time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC), updatedAt: time.Date(2026, time.March, 2, 0, 0, 0, 0, time.UTC), expiresAt: covesProfileRecordFuture},
				{sessionID: "sess-expired", createdAt: time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC), updatedAt: time.Date(2026, time.March, 3, 0, 0, 0, 0, time.UTC), expiresAt: covesProfileRecordPast},
			},
		},
		{
			did:         "did:plc:cprb-seen",
			createdAt:   time.Date(2025, time.January, 3, 0, 0, 0, 0, time.UTC),
			indexSource: "account",
			seenAt:      sql.NullTime{Time: time.Date(2026, time.March, 3, 3, 3, 3, 0, time.UTC), Valid: true},
			sessions:    []covesProfileRecordSession{covesProfileRecordLiveSession("sess-b", time.Date(2026, time.February, 2, 0, 0, 0, 0, time.UTC))},
		},
		{
			did:         "did:plc:cprc-hydration",
			createdAt:   time.Date(2025, time.January, 4, 0, 0, 0, 0, time.UTC),
			indexSource: "author_hydration",
			sessions:    []covesProfileRecordSession{covesProfileRecordLiveSession("sess-c", time.Date(2026, time.February, 3, 0, 0, 0, 0, time.UTC))},
		},
		{
			did:         "did:plc:cprd-bridged",
			createdAt:   time.Date(2025, time.January, 5, 0, 0, 0, 0, time.UTC),
			indexSource: "account",
			origin:      sql.NullString{String: "lemmy", Valid: true},
			sessions:    []covesProfileRecordSession{covesProfileRecordLiveSession("sess-d", time.Date(2026, time.February, 4, 0, 0, 0, 0, time.UTC))},
		},
		{
			did:         "did:plc:cpre-empty-origin",
			createdAt:   time.Date(2025, time.January, 6, 7, 8, 9, 0, time.UTC),
			indexSource: "account",
			origin:      sql.NullString{String: "", Valid: true},
			sessions:    []covesProfileRecordSession{covesProfileRecordLiveSession("sess-e", time.Date(2026, time.February, 5, 0, 0, 0, 0, time.UTC))},
		},
		{
			did:         "did:plc:cprf-aggregator",
			createdAt:   time.Date(2025, time.January, 7, 0, 0, 0, 0, time.UTC),
			indexSource: "account",
			aggregator:  true,
			sessions:    []covesProfileRecordSession{covesProfileRecordLiveSession("sess-f", time.Date(2026, time.February, 6, 0, 0, 0, 0, time.UTC))},
		},
		{
			did:         "did:plc:cprg-apikey-only",
			createdAt:   time.Date(2025, time.January, 8, 0, 0, 0, 0, time.UTC),
			indexSource: "account",
			sessions:    []covesProfileRecordSession{covesProfileRecordLiveSession("apikey", time.Date(2026, time.February, 7, 0, 0, 0, 0, time.UTC))},
		},
		{
			did:         "did:plc:cprh-expired-only",
			createdAt:   time.Date(2025, time.January, 9, 0, 0, 0, 0, time.UTC),
			indexSource: "account",
			sessions: []covesProfileRecordSession{{
				sessionID: "sess-h", createdAt: time.Date(2025, time.June, 1, 0, 0, 0, 0, time.UTC),
				updatedAt: time.Date(2026, time.February, 8, 0, 0, 0, 0, time.UTC), expiresAt: covesProfileRecordPast,
			}},
		},
		{
			did:         "did:plc:cpri-no-session",
			createdAt:   time.Date(2025, time.January, 10, 0, 0, 0, 0, time.UTC),
			indexSource: "account",
		},
	}
}

func newCovesProfileRecordRepo(t *testing.T) (users.CovesProfileRecordRepository, *sql.DB) {
	t.Helper()
	db := testkit.DB(t)
	repo, ok := NewUserRepository(db).(users.CovesProfileRecordRepository)
	require.True(t, ok, "the postgres user repository implements users.CovesProfileRecordRepository")
	return repo, db
}

func TestUserRepo_ListCovesProfileRecordCandidates(t *testing.T) {
	t.Parallel()
	repo, db := newCovesProfileRecordRepo(t)
	seedCovesProfileRecordUsers(t, db, covesProfileRecordRows())
	ctx := context.Background()

	want := []users.CovesProfileRecordCandidate{
		{DID: "did:plc:cpra-eligible", SessionID: "sess-new", CreatedAt: time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC), Exclusion: users.CovesProfileRecordEligible},
		{DID: "did:plc:cprb-seen", SessionID: "sess-b", CreatedAt: time.Date(2025, time.January, 3, 0, 0, 0, 0, time.UTC), Exclusion: users.CovesProfileRecordAlreadySeen},
		{DID: "did:plc:cprc-hydration", SessionID: "sess-c", CreatedAt: time.Date(2025, time.January, 4, 0, 0, 0, 0, time.UTC), Exclusion: users.CovesProfileRecordAuthorHydration},
		{DID: "did:plc:cprd-bridged", SessionID: "sess-d", CreatedAt: time.Date(2025, time.January, 5, 0, 0, 0, 0, time.UTC), Exclusion: users.CovesProfileRecordBridged},
		{DID: "did:plc:cpre-empty-origin", SessionID: "sess-e", CreatedAt: time.Date(2025, time.January, 6, 7, 8, 9, 0, time.UTC), Exclusion: users.CovesProfileRecordEligible},
		{DID: "did:plc:cprf-aggregator", SessionID: "sess-f", CreatedAt: time.Date(2025, time.January, 7, 0, 0, 0, 0, time.UTC), Exclusion: users.CovesProfileRecordAggregator},
	}

	t.Run("one page holds exactly the signed-in users", func(t *testing.T) {
		got, err := repo.ListCovesProfileRecordCandidates(ctx, "", 100)
		require.NoError(t, err)
		assertCovesProfileRecordCandidates(t, want, got)
	})

	t.Run("pages of two are DID-ordered, disjoint and cover the set", func(t *testing.T) {
		pages := [][]users.CovesProfileRecordCandidate{want[0:2], want[2:4], want[4:6], {}}
		after := ""
		for i, wantPage := range pages {
			got, err := repo.ListCovesProfileRecordCandidates(ctx, after, 2)
			require.NoError(t, err, "page %d", i)
			assertCovesProfileRecordCandidates(t, wantPage, got)
			if len(got) > 0 {
				after = got[len(got)-1].DID
			}
		}
	})

	t.Run("afterDID is exclusive", func(t *testing.T) {
		got, err := repo.ListCovesProfileRecordCandidates(ctx, "did:plc:cprd-bridged", 100)
		require.NoError(t, err)
		assertCovesProfileRecordCandidates(t, want[4:6], got)
	})
}

func TestUserRepo_GetCovesProfileRecordCandidate(t *testing.T) {
	t.Parallel()
	repo, db := newCovesProfileRecordRepo(t)
	seedCovesProfileRecordUsers(t, db, covesProfileRecordRows())
	ctx := context.Background()

	cases := []struct {
		did       string
		createdAt time.Time
		exclusion users.CovesProfileRecordExclusion
	}{
		{"did:plc:cpra-eligible", time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC), users.CovesProfileRecordEligible},
		{"did:plc:cprb-seen", time.Date(2025, time.January, 3, 0, 0, 0, 0, time.UTC), users.CovesProfileRecordAlreadySeen},
		{"did:plc:cprc-hydration", time.Date(2025, time.January, 4, 0, 0, 0, 0, time.UTC), users.CovesProfileRecordAuthorHydration},
		{"did:plc:cprd-bridged", time.Date(2025, time.January, 5, 0, 0, 0, 0, time.UTC), users.CovesProfileRecordBridged},
		{"did:plc:cpre-empty-origin", time.Date(2025, time.January, 6, 7, 8, 9, 0, time.UTC), users.CovesProfileRecordEligible},
		// Sign-in does not apply the aggregator exclusion: it targets the
		// aggregator's API-key sessions, which never reach sign-in.
		{"did:plc:cprf-aggregator", time.Date(2025, time.January, 7, 0, 0, 0, 0, time.UTC), users.CovesProfileRecordEligible},
		// Get is session-independent.
		{"did:plc:cprg-apikey-only", time.Date(2025, time.January, 8, 0, 0, 0, 0, time.UTC), users.CovesProfileRecordEligible},
		{"did:plc:cprh-expired-only", time.Date(2025, time.January, 9, 0, 0, 0, 0, time.UTC), users.CovesProfileRecordEligible},
		{"did:plc:cpri-no-session", time.Date(2025, time.January, 10, 0, 0, 0, 0, time.UTC), users.CovesProfileRecordEligible},
	}
	for _, tc := range cases {
		t.Run(tc.did, func(t *testing.T) {
			got, err := repo.GetCovesProfileRecordCandidate(ctx, tc.did)
			require.NoError(t, err)
			require.NotNil(t, got, "candidate for %s", tc.did)
			assert.Equal(t, tc.did, got.DID)
			assert.Equal(t, "", got.SessionID, "Get leaves SessionID empty")
			assert.True(t, got.CreatedAt.Equal(tc.createdAt), "CreatedAt = %v, want %v", got.CreatedAt, tc.createdAt)
			assert.Equal(t, tc.exclusion, got.Exclusion)
		})
	}

	t.Run("unknown DID", func(t *testing.T) {
		got, err := repo.GetCovesProfileRecordCandidate(ctx, "did:plc:cprz-unknown")
		require.ErrorIs(t, err, users.ErrUserNotFound)
		assert.Nil(t, got)
	})
}

func TestUserRepo_MarkCovesProfileRecordSeen_KeepsFirstValue(t *testing.T) {
	t.Parallel()
	repo, db := newCovesProfileRecordRepo(t)
	seedCovesProfileRecordUsers(t, db, covesProfileRecordRows())
	ctx := context.Background()
	did := "did:plc:cpri-no-session"

	readSeen := func() sql.NullTime {
		t.Helper()
		var seen sql.NullTime
		require.NoError(t, db.QueryRowContext(ctx, `SELECT coves_profile_record_seen_at FROM users WHERE did = $1`, did).Scan(&seen))
		return seen
	}
	require.False(t, readSeen().Valid, "precondition: seen_at starts NULL")

	first := time.Date(2026, time.April, 5, 6, 7, 8, 0, time.UTC)
	require.NoError(t, repo.MarkCovesProfileRecordSeen(ctx, did, first))
	seen := readSeen()
	require.True(t, seen.Valid, "seen_at set by the first mark")
	assert.True(t, seen.Time.Equal(first), "seen_at = %v, want %v", seen.Time, first)

	later := time.Date(2026, time.May, 6, 7, 8, 9, 0, time.UTC)
	require.NoError(t, repo.MarkCovesProfileRecordSeen(ctx, did, later))
	seen = readSeen()
	require.True(t, seen.Valid, "seen_at still set after the second mark")
	assert.True(t, seen.Time.Equal(first), "seen_at after second mark = %v, want the first value %v", seen.Time, first)
}

func TestUserRepo_ClearCovesProfileRecordSeen(t *testing.T) {
	t.Parallel()
	repo, db := newCovesProfileRecordRepo(t)
	seedCovesProfileRecordUsers(t, db, covesProfileRecordRows())
	ctx := context.Background()
	did := "did:plc:cprb-seen"
	before, err := repo.GetCovesProfileRecordCandidate(ctx, did)
	require.NoError(t, err)
	require.Equal(t, users.CovesProfileRecordAlreadySeen, before.Exclusion, "precondition: the user starts seen")

	require.NoError(t, repo.ClearCovesProfileRecordSeen(ctx, did))

	var seen sql.NullTime
	require.NoError(t, db.QueryRowContext(ctx, `SELECT coves_profile_record_seen_at FROM users WHERE did = $1`, did).Scan(&seen))
	assert.False(t, seen.Valid, "seen_at cleared, got %v", seen)
	candidate, err := repo.GetCovesProfileRecordCandidate(ctx, did)
	require.NoError(t, err)
	assert.Equal(t, users.CovesProfileRecordEligible, candidate.Exclusion, "a cleared user is eligible again")

	err = repo.ClearCovesProfileRecordSeen(ctx, "did:plc:cpr-unknown-user")
	require.ErrorIs(t, err, users.ErrUserNotFound)
}

func assertCovesProfileRecordCandidates(t *testing.T, want, got []users.CovesProfileRecordCandidate) {
	t.Helper()
	gotDIDs := make([]string, 0, len(got))
	for _, candidate := range got {
		gotDIDs = append(gotDIDs, candidate.DID)
	}
	wantDIDs := make([]string, 0, len(want))
	for _, candidate := range want {
		wantDIDs = append(wantDIDs, candidate.DID)
	}
	require.Equal(t, wantDIDs, gotDIDs, "candidate DIDs in order")
	for i := range want {
		assert.Equal(t, want[i].SessionID, got[i].SessionID, "%s SessionID", want[i].DID)
		assert.True(t, got[i].CreatedAt.Equal(want[i].CreatedAt), "%s CreatedAt = %v, want %v", want[i].DID, got[i].CreatedAt, want[i].CreatedAt)
		assert.Equal(t, want[i].Exclusion, got[i].Exclusion, "%s Exclusion", want[i].DID)
	}
}
