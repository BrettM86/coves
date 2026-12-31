//go:build integration

package postgres_test

import (
	"testing"
	"time"

	"Coves/internal/atproto/oauth"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

func TestWithdrawalDeletionRetryAfterReinstatement(t *testing.T) {
	ctx := t.Context()
	db := testkit.DB(t)
	repo := postgres.NewUserRepository(db)
	const did = "did:plc:reinstatedsavesowner0000"
	seed := func(state string) {
		_, err := repo.Create(ctx, &users.User{DID: did, Handle: "returning.test", PDSURL: "https://test.pds"})
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO saves_enrollment_fences(owner_did,origin) VALUES ($1,'https://coves.test')`, did)
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO saves_catalogue(owner_did,origin,incarnation,generation)
			SELECT owner_did,origin,incarnation,generation FROM saves_enrollment_fences WHERE owner_did=$1`, did)
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO saves_authorizations(state,phase,owner_did,session_id,origin,purpose,consent_version,
			generation,session_epoch,action,consented_at,expires_at,grant_session_id)
			VALUES ($1,'active',$2,'web','https://coves.test','saves','v1',1,1,'',NOW(),NOW(),$1)`, state, did)
		require.NoError(t, err)
	}
	seed("first")
	var original, current string
	require.NoError(t, db.QueryRow(`SELECT incarnation FROM saves_enrollment_fences WHERE owner_did=$1`, did).Scan(&original))
	require.NoError(t, repo.Delete(ctx, did))
	var retained int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM saves_catalogue WHERE owner_did=$1`, did).Scan(&retained))
	require.Zero(t, retained)
	store := oauth.NewPostgresSavesAuthorizationStore(db, nil)
	pending, err := store.PendingSavesErasures(ctx)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	cleared, err := repo.(users.ErasureMarkerStore).ReinstateAccount(ctx, did)
	require.NoError(t, err)
	require.True(t, cleared)
	seed("second")
	var cooling bool
	require.NoError(t, db.QueryRow(`SELECT retry_after>clock_timestamp() FROM saves_broker_recovery
		WHERE owner_did=$1 AND origin='https://coves.test'`, did).Scan(&cooling))
	require.True(t, cooling, "a new incarnation must not bypass withdrawal cooldown")
	require.NoError(t, store.DisconnectSavesEnrollment(ctx, did, "https://coves.test", original, 1))
	active, err := store.GetSavesAuthorization(ctx, "second")
	require.NoError(t, err)
	require.Equal(t, oauth.SavesPhaseActive, active.Phase)
	require.NoError(t, db.QueryRow(`SELECT incarnation FROM saves_enrollment_fences WHERE owner_did=$1`, did).Scan(&current))
	require.NoError(t, store.DisconnectSavesEnrollment(ctx, did, "https://coves.test", current, 1))
	require.NoError(t, store.RetrySavesErasureAt(ctx, pending[0], time.Now()))
	restarted := oauth.NewPostgresSavesAuthorizationStore(db, nil)
	queued, err := restarted.PendingSavesErasures(ctx)
	require.NoError(t, err)
	require.Len(t, queued, 2)
	require.Equal(t, 1, queued[0].Attempts)
	require.NoError(t, restarted.EraseSaves(ctx, pending[0]))
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM saves_catalogue WHERE owner_did=$1`, did).Scan(&retained))
	require.Equal(t, 1, retained)
	_, err = restarted.GetSavesAuthorization(ctx, "second")
	require.NoError(t, err, "the second generation-one retirement belongs to a separate erasure")

	// Stop account deletion after its cascade, before it deletes grants. A
	// concurrent eraser must wait here without holding the retired grant.
	_, err = db.Exec(`CREATE FUNCTION hold_cascade() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_advisory_xact_lock(61006); RETURN OLD; END $$;
		CREATE TRIGGER hold_cascade AFTER DELETE ON saves_catalogue FOR EACH ROW EXECUTE FUNCTION hold_cascade()`)
	require.NoError(t, err)
	barrier, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = barrier.Rollback() }()
	var pid int
	require.NoError(t, barrier.QueryRow(`SELECT pg_backend_pid() FROM pg_advisory_xact_lock(61006)`).Scan(&pid))
	waiter := func(blocker int) int {
		var waiting int
		require.Eventually(t, func() bool {
			return barrier.QueryRowContext(ctx, `SELECT pid FROM pg_locks WHERE NOT granted
				AND $1=ANY(pg_blocking_pids(pid))`, blocker).Scan(&waiting) == nil
		}, 5*time.Second, 10*time.Millisecond)
		return waiting
	}
	deleted, erased := make(chan error, 1), make(chan error, 1)
	go func() { deleted <- repo.Delete(ctx, did) }()
	deleting := waiter(pid)
	go func() { erased <- restarted.EraseSaves(ctx, queued[1]) }()
	waiter(deleting)
	require.NoError(t, barrier.Commit())
	deleteErr, eraseErr := <-deleted, <-erased
	require.NoError(t, deleteErr)
	require.NoError(t, eraseErr)
}
