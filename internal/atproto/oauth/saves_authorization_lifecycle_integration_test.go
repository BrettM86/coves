//go:build integration

package oauth

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/tests/testkit"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Two candidates of one session activated together on independent
// connections leave exactly one active grant, and the other's grant is gone.
func TestSavesAuthorizationLifecycleConcurrentCandidatesLeaveOneActiveGrant(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	first, second := newSavesCycleInstance(t, f, db), newSavesCycleInstance(t, f, db)
	phone := first.session(t, savesOwnerDID, "ordinary-phone")
	phone.Cookie = false
	a := historicalCandidate(t, first.Private, phone, "one")
	b := historicalCandidate(t, first.Private, phone, "two")

	release := holdSavesLifecycleRow(t, db, `SELECT 1 FROM oauth_sessions WHERE did = $1 AND session_id = $2 FOR UPDATE`, savesOwnerDID, phone.SessionID)
	var firstErr, secondErr error
	savesCycleTogether(func(done <-chan struct{}) { awaitSavesLockWaiters(t, db, 2, done); release() },
		func() { firstErr = activateHistorical(t.Context(), first.Handler, a) },
		func() { secondErr = activateHistorical(t.Context(), second.Handler, b) })
	for _, err := range []error{firstErr, secondErr} {
		if err != nil {
			assert.ErrorIs(t, err, ErrSavesAuthorizationConflict)
		}
	}

	assert.Equal(t, map[SavesPhase]int{SavesPhaseActive: 1}, savesCycleLivePhases(t, first, savesOwnerDID, ""), "one session keeps one active grant")
	assert.Equal(t, 1, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_grant_sessions`), "the superseded candidate's grant is removed")
	assert.NoError(t, first.Handler.CheckSavesPermission(context.Background(), phone.DID, phone.SessionID))
}

// Disconnect and logout retire by metadata alone: an unreadable subject
// cannot block them, and retirement keeps no private action data.
func TestSavesAuthorizationLifecycleWithdrawalIgnoresUnreadableSubjects(t *testing.T) {
	for _, tc := range []string{"disconnect", "logout"} {
		t.Run(tc, func(t *testing.T) {
			db := testkit.DB(t)
			f := newSavesFixture(t)
			installSavesCycleProvider(t, f)
			first, second := newSavesCycleInstance(t, f, db), newSavesCycleInstance(t, f, db)
			caller := first.session(t, savesOwnerDID, "ordinary-web")
			first.grant(t, caller)
			pending := historicalPending(t, first.Private, caller).State
			_, err := db.Exec(`UPDATE saves_authorizations SET sealed_subject = '\x00' WHERE state = $1`, pending)
			require.NoError(t, err)

			if tc == "disconnect" {
				require.NoError(t, withdrawalConfirm(t.Context(), second))
			} else {
				response := second.post(caller, (*OAuthHandler).HandleLogout, "/oauth/logout", nil)
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			}
			assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_authorizations WHERE phase <> 'retired'`))
			assert.Zero(t, savesLifecycleCount(t, db,
				`SELECT count(*) FROM saves_authorizations WHERE action <> '' OR sealed_subject IS NOT NULL OR client_binding <> '' OR redemption_hash <> ''`),
				"retired records keep no subject, return binding or redemption")
			assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_grant_sessions`))
			assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_auth_requests`))
			assert.ErrorIs(t, first.Handler.CheckSavesPermission(context.Background(), syntax.DID(savesOwnerDID), caller.SessionID), ErrSavesNotAuthorized)
		})
	}
}

func TestSavesInterruptedLogoutIsAtomic(t *testing.T) {
	for _, web := range []bool{true, false} {
		db := testkit.DB(t)
		f := newSavesFixture(t)
		installSavesCycleProvider(t, f)
		in := newSavesCycleInstance(t, f, db)
		caller := in.session(t, savesOwnerDID, "logout")
		caller.Cookie = web
		grant := in.grant(t, caller)
		_, err := db.Exec(`CREATE FUNCTION interrupt_logout() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'interrupted'; END $$;
		CREATE TRIGGER interrupt_logout BEFORE DELETE ON saves_grant_sessions FOR EACH ROW EXECUTE FUNCTION interrupt_logout()`)
		require.NoError(t, err)
		res := in.post(caller, (*OAuthHandler).HandleLogout, "/oauth/logout", nil)
		require.Equal(t, http.StatusServiceUnavailable, res.Code)
		restart := newSavesCycleInstance(t, f, db)
		_, err = restart.Ordinary.GetSession(t.Context(), caller.DID, caller.SessionID)
		assert.NoError(t, err, "retirement failure must roll back ordinary logout")
		_, err = restart.Private.GetSession(t.Context(), caller.DID, grant)
		require.NoError(t, err)
		_, err = db.Exec(`DROP TRIGGER interrupt_logout ON saves_grant_sessions`)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, restart.post(caller, (*OAuthHandler).HandleLogout, "/oauth/logout", nil).Code)
		assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM oauth_sessions`))
		assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_grant_sessions`))
	}
}

func TestSavesFirstStartDuringLogout(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	in := newSavesCycleInstance(t, f, db)
	caller := in.session(t, savesOwnerDID, "first")
	// Pause after the retirement scan, before DELETE locks the ordinary row.
	_, err := db.Exec(`CREATE FUNCTION pause_logout() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN PERFORM pg_advisory_xact_lock(4751); RETURN NULL; END $$;
	CREATE TRIGGER pause_logout BEFORE DELETE ON oauth_sessions FOR EACH STATEMENT EXECUTE FUNCTION pause_logout()`)
	require.NoError(t, err)
	release := holdSavesLifecycleRow(t, db, `SELECT 1 FROM pg_advisory_xact_lock(4751)`)
	logout := make(chan error, 1)
	go func() { logout <- in.Private.LogoutSession(t.Context(), caller.DID, caller.SessionID) }()
	require.True(t, awaitSavesLockWaiters(t, db, 1, nil))
	done := make(chan struct{})
	var saveErr error
	go func() {
		defer close(done)
		saveErr = writeDelayedPending(t.Context(), in.Private, caller)
	}()
	awaitSavesLockWaiters(t, db, 2, done)
	release()
	<-done
	require.NoError(t, <-logout)
	assert.Error(t, saveErr)
	assert.Empty(t, savesCycleLivePhases(t, in, savesOwnerDID, ""))
	assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_auth_requests`))
	assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_grant_sessions`))
}

func writeDelayedPending(ctx context.Context, store *PostgresSavesAuthorizationStore, caller *savesCaller) error {
	a := savesStoreRecord("delayed", SavesPhasePending)
	a.SessionID, a.Origin = caller.SessionID, savesOrigin
	return store.SaveSavesStart(ctx, a, indigooauth.AuthRequestData{State: a.State, AccountDID: &a.OwnerDID})
}

func TestSavesPendingWriteRollsBackFirstStart(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	in := newSavesCycleInstance(t, f, db)
	caller := in.session(t, savesOwnerDID, "first")
	_, err := db.ExecContext(t.Context(), `CREATE FUNCTION fail_request() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN RAISE EXCEPTION 'request write failed'; END $$;
	CREATE TRIGGER fail_request BEFORE INSERT ON saves_login_requests FOR EACH ROW EXECUTE FUNCTION fail_request()`)
	require.NoError(t, err)
	res := httptest.NewRecorder()
	in.Handler.HandleLogin(res, httptest.NewRequest(http.MethodGet, "/oauth/login?handle="+savesOwnerHandle, nil))
	par, _ := f.PARs()
	require.Len(t, par, 1)
	require.Contains(t, par[0], savesScope)
	assert.Contains(t, res.Header().Get("Location"), "/login?error=")
	assert.NotContains(t, res.Header().Get("Location"), "https://example.com/authorize")
	assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_login_requests`))
	assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM oauth_requests`))
	assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_authorizations`))
	assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_session_fences`))
	_, err = in.Ordinary.GetSession(t.Context(), caller.DID, caller.SessionID)
	require.NoError(t, err)
}

// ExerciseSavesErasure accepts the actual repository deletion from oauth_test
// because postgres depends on oauth.
func ExerciseSavesErasure(t *testing.T, erase func(*sql.DB, string) error) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	in := newSavesCycleInstance(t, f, db)
	caller := in.session(t, savesOwnerDID, "erased")
	ctx := t.Context()
	// Block compensating deletion to simulate interruption after a stray insert.
	_, err := db.Exec(`CREATE FUNCTION interrupt_cleanup() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN RAISE EXCEPTION 'interrupted'; END $$;
	CREATE TRIGGER interrupt_cleanup BEFORE DELETE ON saves_auth_requests FOR EACH ROW EXECUTE FUNCTION interrupt_cleanup()`)
	require.NoError(t, err)
	var eraseErr, pendingErr error
	err = RunSessionOperation(ctx, in.Client.ClientApp, caller.DID, caller.SessionID, func(session *indigooauth.ClientSession) error {
		eraseErr = erase(db, savesOwnerDID)
		pendingErr = writeDelayedPending(ctx, in.Private, caller)
		session.Data.RefreshToken = "rotated"
		session.PersistSessionCallback(ctx, session.Data)
		return nil
	})
	require.NoError(t, eraseErr)
	require.Equal(t, 1, savesLifecycleCount(t, db, `SELECT count(*) FROM deleted_accounts WHERE did=$1`, savesOwnerDID))
	assert.Error(t, pendingErr)
	assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_auth_requests`))
	assert.ErrorIs(t, err, ErrSessionNotFound, "late ordinary refresh must fail")
	assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM oauth_sessions`))
	// A fresh sign-in may create a session before reinstatement clears the marker.
	caller = in.session(t, savesOwnerDID, "returning")
	_, err = in.Private.SavesFence(ctx, caller.DID, savesOrigin, caller.SessionID)
	assert.Error(t, err)
	assert.Error(t, in.Private.DisconnectSavesEnrollment(ctx, caller.DID, savesOrigin, "", 1))
	assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_enrollment_fences`))
	assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_session_fences`))
}

func TestSavesDelayedMetadataAfterErasure(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	in := newSavesCycleInstance(t, f, db)
	caller := in.session(t, savesOwnerDID, "erased")
	_, err := db.Exec(`DELETE FROM oauth_sessions WHERE did = $1`, savesOwnerDID)
	require.NoError(t, err)
	require.NoError(t, in.Private.DisconnectSavesEnrollment(t.Context(), caller.DID, savesOrigin, "", 1))
	_, err = in.Private.SavesFence(t.Context(), caller.DID, savesOrigin, caller.SessionID)
	assert.Error(t, err)
	assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_enrollment_fences`))
	assert.Zero(t, savesLifecycleCount(t, db, `SELECT count(*) FROM saves_session_fences`))
}

func TestSavesExpiryDuringFenceWait(t *testing.T) {
	for _, table := range []string{"oauth_sessions", "saves_authorizations"} {
		t.Run(table, func(t *testing.T) {
			db := testkit.DB(t)
			store := NewPostgresSavesAuthorizationStore(db, credentialciphertest.Fixed())
			savesStorePrepare(t, db, store)
			grant := savesStoreStage(t, store, "expiry")
			active := savesStoreActivation(savesStoreRead(t, store, grant.SessionID))
			release := holdSavesLifecycleRow(t, db, `SELECT 1 FROM saves_session_fences FOR UPDATE`)
			done := make(chan error, 1)
			go func() {
				done <- store.UpdateSavesAuthorization(t.Context(), SavesPhaseCandidate, active, func() bool { return true })
			}()
			require.Eventually(t, func() bool {
				return savesLifecycleCount(t, db, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%FROM saves_session_fences%'`) > 0
			}, 5*time.Second, 10*time.Millisecond)
			_, err := db.Exec(`UPDATE ` + table + ` SET expires_at = clock_timestamp()`)
			require.NoError(t, err)
			release()
			assert.ErrorIs(t, <-done, ErrSavesAuthorizationConflict)
		})
	}
}

func savesLifecycleCount(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var count int
	require.NoError(t, db.QueryRow(query, args...).Scan(&count))
	return count
}

// holdSavesLifecycleRow runs a locking query in its own transaction and holds
// its locks until the returned release (or test cleanup).
func holdSavesLifecycleRow(t *testing.T, db *sql.DB, query string, args ...any) (release func()) {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	var found int
	require.NoError(t, tx.QueryRow(query, args...).Scan(&found))
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback() }) }
	t.Cleanup(release)
	return release
}
