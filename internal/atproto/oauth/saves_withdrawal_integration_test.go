//go:build integration

package oauth

import (
	"context"
	"database/sql"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"Coves/internal/core/saves"
	"Coves/tests/testkit"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const withdrawalOwner = syntax.DID(savesOwnerDID)

// withdrawalPeers enrolls the peers a withdrawal must leave alone: another
// owner on this origin and the same owner on another origin.
type withdrawalPeers struct {
	moderator  *savesCaller
	otherState string
}

func withdrawalEnrollPeers(t *testing.T, f *savesFixture, db *sql.DB, in *savesCycleInstance) withdrawalPeers {
	t.Helper()
	moderator := in.session(t, savesModeratorDID, "moderator-web")
	f.mu.Lock()
	f.TokenSub = savesModeratorDID
	f.TokenScope = "atproto " + strings.ReplaceAll(savesNormalizedScope, savesOwnerDID, savesModeratorDID)
	f.mu.Unlock()
	in.grant(t, moderator)
	f.mu.Lock()
	f.TokenSub, f.TokenScope = savesOwnerDID, "atproto "+savesNormalizedScope
	f.mu.Unlock()

	savesStorePrepare(t, db, in.Private)
	other := savesStoreStage(t, in.Private, "withdrawal-other-origin")
	candidate, err := in.Private.GetSavesAuthorization(context.Background(), other.SessionID)
	require.NoError(t, err)
	require.NoError(t, in.Private.UpdateSavesAuthorization(context.Background(), SavesPhaseCandidate, savesStoreActivation(*candidate), func() bool { return true }))
	return withdrawalPeers{moderator: moderator, otherState: other.SessionID}
}

func (p withdrawalPeers) assertIntact(t *testing.T, in *savesCycleInstance) {
	t.Helper()
	ctx := context.Background()
	assert.NoError(t, in.Handler.CheckSavesPermission(ctx, p.moderator.DID, p.moderator.SessionID), "another owner keeps access")
	other, err := in.Private.GetSavesAuthorization(ctx, p.otherState)
	require.NoError(t, err)
	assert.Equal(t, SavesPhaseActive, other.Phase, "the owner's enrollment on another origin stays active")
	assert.True(t, savesCycleGrantStored(t, in, withdrawalOwner, p.otherState), "the other origin keeps its grant")
}

// withdrawalErasure is a queued erasure without its bookkeeping.
type withdrawalErasure struct {
	Owner, Origin string
	Generation    int64
}

func withdrawalPending(t *testing.T, store *PostgresSavesAuthorizationStore) ([]withdrawalErasure, []saves.Erasure) {
	t.Helper()
	pending, err := store.PendingSavesErasures(context.Background())
	require.NoError(t, err)
	var projected []withdrawalErasure
	for _, erasure := range pending {
		projected = append(projected, withdrawalErasure{erasure.OwnerDID, erasure.Origin, erasure.Generation})
	}
	return projected, pending
}

// withdrawalSignOut removes every ordinary session of the owner, as when no
// login remains.
func withdrawalSignOut(t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.Exec(`DELETE FROM oauth_sessions WHERE did = $1`, withdrawalOwner.String())
	require.NoError(t, err)
}

func withdrawalConfirm(ctx context.Context, in *savesCycleInstance) error {
	var incarnation string
	var generation int64
	if err := in.Private.db.QueryRowContext(ctx, `SELECT incarnation,generation FROM saves_enrollment_fences WHERE owner_did=$1 AND origin=$2`, withdrawalOwner, savesOrigin).Scan(&incarnation, &generation); err != nil {
		return err
	}
	return in.Private.DisconnectSavesEnrollment(ctx, withdrawalOwner, savesOrigin, incarnation, generation)
}

// Withdrawal after the owner's grant expired, and a system
// withdrawal for a confirmed revocation of all saves access or Space deletion
// with no ordinary login left, both fence the old generation and queue its
// erasure. Peers on other owners and origins keep their access, and
// reconnecting needs fresh consent under a new generation.
func TestWithdrawalFencesAndQueuesOldGeneration(t *testing.T) {
	cases := []struct {
		name     string
		withdraw func(t *testing.T, db *sql.DB, in *savesCycleInstance, provider *savesCycleProvider, web *savesCaller, grant string)
	}{
		{"confirmed revocation with an expired grant", func(t *testing.T, _ *sql.DB, in *savesCycleInstance, provider *savesCycleProvider, web *savesCaller, grant string) {
			provider.rejectNextRefresh()
			require.ErrorIs(t, savesCycleResourceCall(context.Background(), in, withdrawalOwner, grant), ErrRefreshRejected)
			require.NoError(t, withdrawalConfirm(t.Context(), in))
		}},
		{"system withdrawal without an ordinary login", func(t *testing.T, db *sql.DB, in *savesCycleInstance, _ *savesCycleProvider, _ *savesCaller, _ string) {
			withdrawalSignOut(t, db)
			require.NoError(t, withdrawalConfirm(context.Background(), in))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := testkit.DB(t)
			f := newSavesFixture(t)
			provider := installSavesCycleProvider(t, f)
			in := newSavesCycleInstance(t, f, db)
			web := in.session(t, savesOwnerDID, "ordinary-web")
			grant := in.grant(t, web)
			oldGeneration := savesCycleGrantRecord(t, in, withdrawalOwner, grant).Generation
			peers := withdrawalEnrollPeers(t, f, db, in)

			tc.withdraw(t, db, in, provider, web, grant)

			restarted := newSavesCycleInstance(t, f, db)
			pending, _ := withdrawalPending(t, restarted.Private)
			assert.Equal(t, []withdrawalErasure{{savesOwnerDID, savesOrigin, oldGeneration}}, pending,
				"exactly the old generation on this origin is queued for erasure")
			records, err := restarted.Private.ListSavesAuthorizations(ctx, withdrawalOwner)
			require.NoError(t, err)
			for _, record := range records {
				if record.Origin == savesOrigin {
					assert.Equal(t, SavesPhaseRetired, record.Phase, "nothing on this origin stays live")
				}
			}
			assert.False(t, savesCycleGrantStored(t, restarted, withdrawalOwner, grant), "the old grant cannot be used or delegated")
			peers.assertIntact(t, in)

			returning := in.session(t, savesOwnerDID, "ordinary-return")
			fresh := in.grant(t, returning)
			assert.Greater(t, savesCycleGrantRecord(t, in, withdrawalOwner, fresh).Generation, oldGeneration,
				"reconnecting takes fresh consent under a new generation")
		})
	}
}

// withdrawalFailNewSavesTables makes every write to a saves table added after
// the authorization tables fail, which is where the durable erasure queue
// lives, and returns a function that removes the fault.
func withdrawalFailNewSavesTables(t *testing.T, db *sql.DB) (restore func()) {
	t.Helper()
	rows, err := db.Query(`SELECT tablename FROM pg_tables WHERE schemaname = current_schema() AND tablename LIKE 'saves\_%'
		AND tablename NOT IN ('saves_auth_requests', 'saves_grant_sessions', 'saves_enrollment_fences', 'saves_session_fences', 'saves_authorizations')`)
	require.NoError(t, err)
	var tables []string
	for rows.Next() {
		var table string
		require.NoError(t, rows.Scan(&table))
		tables = append(tables, table)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.NotEmpty(t, tables, "erasure work is queued durably in PostgreSQL")
	_, err = db.Exec(`CREATE FUNCTION withdrawal_fail_enqueue() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'erasure queue unavailable'; END $$`)
	require.NoError(t, err)
	for _, table := range tables {
		_, err := db.Exec(`CREATE TRIGGER withdrawal_fail_enqueue BEFORE INSERT OR UPDATE ON ` + pq.QuoteIdentifier(table) +
			` FOR EACH ROW EXECUTE FUNCTION withdrawal_fail_enqueue()`)
		require.NoError(t, err)
	}
	return func() {
		for _, table := range tables {
			_, err := db.Exec(`DROP TRIGGER withdrawal_fail_enqueue ON ` + pq.QuoteIdentifier(table))
			require.NoError(t, err)
		}
	}
}

// When the erasure cannot be queued, the withdrawal rolls back entirely: the
// grant keeps working and the generation does not move, so a retry queues the
// same generation.
func TestWithdrawalEnqueueFailureRollsBackFencing(t *testing.T) {
	ctx := context.Background()
	db := testkit.DB(t)
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	in := newSavesCycleInstance(t, f, db)
	web := in.session(t, savesOwnerDID, "ordinary-web")
	grant := in.grant(t, web)
	oldGeneration := savesCycleGrantRecord(t, in, withdrawalOwner, grant).Generation

	restore := withdrawalFailNewSavesTables(t, db)
	assert.Error(t, withdrawalConfirm(ctx, in), "a withdrawal whose erasure cannot be queued fails")
	restore()

	assert.NoError(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID), "the failed withdrawal retired nothing")
	pending, _ := withdrawalPending(t, in.Private)
	assert.Empty(t, pending, "the failed withdrawal queued nothing")
	require.NoError(t, withdrawalConfirm(ctx, in))
	pending, _ = withdrawalPending(t, in.Private)
	assert.Equal(t, []withdrawalErasure{{savesOwnerDID, savesOrigin, oldGeneration}}, pending,
		"the failed withdrawal did not advance the generation")
}

func withdrawalNow(t *testing.T, db *sql.DB) time.Time {
	t.Helper()
	var now time.Time
	require.NoError(t, db.QueryRow(`SELECT clock_timestamp()`).Scan(&now))
	return now
}

func awaitSessionExpiry(t *testing.T, db *sql.DB, expiry time.Time) {
	t.Helper()
	deadline := time.After(8 * time.Second)
	for withdrawalNow(t, db).Before(expiry) {
		select {
		case <-deadline:
			t.Fatal("ordinary session did not expire")
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func TestWithdrawalLapsedEnrollmentDisconnectsAfterRestart(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	f := newSavesFixture(t)
	f.TokenScope = loginBase + " " + savesNormalizedScope
	in := newSavesCycleInstance(t, f, db)
	in.Ordinary.sessionTTL = 2 * time.Second
	web := in.finishWeb(t, in.beginLogin(t, false))
	expiry := loginExpiry(t, db, web)
	require.NoError(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
	require.Equal(t, http.StatusOK, in.post(web, (*OAuthHandler).HandleLogout, "/oauth/logout", nil).Code)
	var credentials bool
	require.NoError(t, db.QueryRow(`SELECT EXISTS(SELECT FROM oauth_sessions UNION ALL SELECT FROM saves_login_sessions UNION ALL SELECT FROM saves_grant_sessions)`).Scan(&credentials))
	require.False(t, credentials)
	in.noEnrollment(t, web.SessionID)
	in.Ordinary.sessionTTL = time.Hour
	peers := withdrawalEnrollPeers(t, f, db, in)
	restart := newSavesCycleInstance(t, f, db)
	sweep := restart.Private.DisconnectLapsedSavesEnrollments
	awaitSessionExpiry(t, db, expiry)
	n, err := sweep(ctx, expiry.Add(-time.Microsecond))
	require.NoError(t, err)
	require.Zero(t, n)
	pending, _ := withdrawalPending(t, in.Private)
	require.Empty(t, pending)
	restore := withdrawalFailNewSavesTables(t, db)
	_, err = sweep(ctx, expiry)
	assert.Error(t, err, "lapse must queue erasure atomically")
	restore()
	n, err = sweep(ctx, expiry)
	require.NoError(t, err)
	require.Equal(t, 1, n, "no grace after the logged-out session's deadline")
	n, err = sweep(ctx, time.Time{})
	require.NoError(t, err)
	require.Zero(t, n)
	pending, _ = withdrawalPending(t, in.Private)
	require.Equal(t, []withdrawalErasure{{savesOwnerDID, savesOrigin, 1}}, pending)
	peers.assertIntact(t, in)
}

// Disconnecting again while an erasure is unfinished keeps its original
// deadline.
func TestWithdrawalRepeatedDisconnectKeepsErasureDeadline(t *testing.T) {
	ctx := context.Background()
	db := testkit.DB(t)
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	in := newSavesCycleInstance(t, f, db)
	in.grant(t, in.session(t, savesOwnerDID, "ordinary-web"))
	require.NoError(t, withdrawalConfirm(ctx, in))
	_, first := withdrawalPending(t, in.Private)
	require.Len(t, first, 1)

	require.NoError(t, withdrawalConfirm(ctx, in))
	_, again := withdrawalPending(t, in.Private)
	require.NotEmpty(t, again)
	earliest := slices.MinFunc(again, func(a, b saves.Erasure) int { return a.RequestedAt.Compare(b.RequestedAt) })
	assert.True(t, earliest.RequestedAt.Equal(first[0].RequestedAt), "the original erasure deadline stands: %s, then %s",
		first[0].RequestedAt, earliest.RequestedAt)
}

// An erasure interrupted mid-way stays queued across a restart; its retry
// removes only the retired generation's private data, leaving the owner's
// fresh generation and other origin alone.
func TestWithdrawalInterruptedErasureRetriesOnlyRetiredData(t *testing.T) {
	ctx := context.Background()
	db := testkit.DB(t)
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	in := newSavesCycleInstance(t, f, db)
	web := in.session(t, savesOwnerDID, "ordinary-web")
	oldGeneration := savesCycleGrantRecord(t, in, withdrawalOwner, in.grant(t, web)).Generation
	peers := withdrawalEnrollPeers(t, f, db, in)
	require.NoError(t, withdrawalConfirm(ctx, in))
	returning := in.session(t, savesOwnerDID, "ordinary-return")
	fresh := in.grant(t, returning)

	_, err := db.Exec(`CREATE FUNCTION withdrawal_interrupt_erasure() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'interrupted'; END $$;
		CREATE TRIGGER withdrawal_interrupt_erasure BEFORE DELETE ON saves_authorizations
		FOR EACH ROW EXECUTE FUNCTION withdrawal_interrupt_erasure()`)
	require.NoError(t, err)
	_, pending := withdrawalPending(t, in.Private)
	require.Len(t, pending, 1)
	assert.Error(t, in.Private.EraseSaves(ctx, pending[0]), "the interrupted erasure fails")
	_, err = db.Exec(`DROP TRIGGER withdrawal_interrupt_erasure ON saves_authorizations`)
	require.NoError(t, err)

	restarted := newSavesCycleInstance(t, f, db)
	projected, pending := withdrawalPending(t, restarted.Private)
	require.Equal(t, []withdrawalErasure{{savesOwnerDID, savesOrigin, oldGeneration}}, projected, "the interrupted erasure survives the restart")
	require.NoError(t, restarted.Private.EraseSaves(ctx, pending[0]))
	projected, _ = withdrawalPending(t, restarted.Private)
	assert.Empty(t, projected, "the retried erasure is finished")

	records, err := restarted.Private.ListSavesAuthorizations(ctx, withdrawalOwner)
	require.NoError(t, err)
	for _, record := range records {
		assert.False(t, record.Origin == savesOrigin && record.Generation == oldGeneration,
			"the retired generation's authorization %s is erased", record.State)
	}
	assert.Equal(t, SavesPhaseActive, savesCycleGrantRecord(t, restarted, withdrawalOwner, fresh).Phase, "the fresh generation is untouched")
	assert.NoError(t, in.Handler.CheckSavesPermission(ctx, returning.DID, returning.SessionID))
	peers.assertIntact(t, in)
}
