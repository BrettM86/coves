//go:build integration

package oauth

import (
	"database/sql"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"Coves/tests/testkit"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func loginExpiry(t *testing.T, db *sql.DB, web *savesCaller) time.Time {
	t.Helper()
	var expiry time.Time
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT expires_at FROM oauth_sessions WHERE did=$1 AND session_id=$2`, web.DID.String(), web.SessionID).Scan(&expiry))
	return expiry
}

func TestSavesCustodyRefresh(t *testing.T) {
	for _, mode := range []string{"ordinary", "obsolete disclosure", "private", "narrowed", "rejected", "outage", "nonce"} {
		t.Run(mode, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			f := newSavesFixture(t)
			f.TokenScope = loginBase + " " + savesNormalizedScope
			provider := installSavesCycleProvider(t, f)
			provider.combinedScope = f.TokenScope
			if mode == "narrowed" {
				provider.narrowAt = 1
			}
			answer := withdrawalTokenEndpoint(f)
			if mode == "nonce" {
				installNonceChallenge(f)
			}
			in := newSavesCycleInstance(t, f, db)
			in.Ordinary.sessionTTL = 2 * time.Second
			web := in.finishWeb(t, in.beginLogin(t, false))
			expiry := loginExpiry(t, db, web)
			in.Ordinary.sessionTTL = 3 * time.Second
			switch mode {
			case "ordinary":
				require.NoError(t, in.refreshLogin(t, web))
				renewed := loginExpiry(t, db, web)
				require.True(t, renewed.After(expiry))
				awaitSessionExpiry(t, db, expiry)
				n, err := in.Private.DisconnectLapsedSavesEnrollments(ctx, expiry)
				require.NoError(t, err)
				require.Zero(t, n)
				require.NoError(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
				expiry = renewed
			case "obsolete disclosure":
				require.NoError(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
				in.Handler = NewOAuthHandler(in.Client, NewMobileAwareStoreWrapper(in.Ordinary), WithSavesAuthorization(SavesAuthorizationConfig{
					Scopes: []string{"atproto", savesScope}, ConsentVersion: savesVersion + "-next", Store: in.Private,
				}))
				require.ErrorIs(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID), ErrSavesNotAuthorized)
				require.NoError(t, in.refreshLogin(t, web))
				require.True(t, loginExpiry(t, db, web).After(expiry))
				in.ordinaryLogin(t, web)
			case "private":
				require.NoError(t, in.Handler.RevalidateSavesGrants(ctx))
				require.Equal(t, expiry, loginExpiry(t, db, web))
			case "narrowed":
				require.NoError(t, in.refreshLogin(t, web))
				require.True(t, loginExpiry(t, db, web).After(expiry))
				in.noEnrollment(t, web.SessionID)
			case "rejected":
				provider.rejectNextRefresh()
				require.ErrorIs(t, in.refreshLogin(t, web), ErrRefreshRejected)
			case "outage":
				answer(http.StatusServiceUnavailable, `{"error":"temporarily_unavailable"}`)
				require.Error(t, in.refreshLogin(t, web))
			case "nonce":
				require.NoError(t, RunSessionOperation(ctx, in.Client.ClientApp, web.DID, web.SessionID, func(s *indigooauth.ClientSession) error {
					r, err := http.NewRequestWithContext(ctx, http.MethodGet, s.Data.HostURL+"/xrpc/com.atproto.server.getSession", nil)
					if err != nil {
						return err
					}
					resp, err := s.DoWithAuth(s.Client, r, "com.atproto.server.getSession")
					if err != nil {
						return err
					}
					return resp.Body.Close()
				}))
				require.Equal(t, "challenge", in.ordinaryLogin(t, web).DPoPHostNonce)
			}
			awaitSessionExpiry(t, db, expiry)
			sweep := in.Private.DisconnectLapsedSavesEnrollments
			n, err := sweep(ctx, expiry.Add(-time.Microsecond))
			require.NoError(t, err)
			require.Zero(t, n, "do not shorten the authorized lifetime")
			n, err = sweep(ctx, expiry)
			require.NoError(t, err)
			require.Equal(t, 1, n, "only a successful scoped ordinary refresh can renew custody")
		})
	}
}

func installNonceChallenge(f *savesFixture) {
	inner := f.server.Config.Handler
	var challenged atomic.Bool
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/xrpc/com.atproto.server.getSession" {
			inner.ServeHTTP(w, r)
			return
		}
		if !challenged.Swap(true) {
			w.Header().Set("WWW-Authenticate", `DPoP error="use_dpop_nonce"`)
			w.Header().Set("DPoP-Nonce", "challenge")
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
}

func TestSavesCustodySessions(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	f := newSavesFixture(t)
	f.TokenScope = loginBase + " " + savesNormalizedScope
	resource := installDiscoveryResource(f, false)
	in := newSavesCycleInstance(t, f, db)
	login := func(ttl time.Duration) *savesCaller {
		in.Ordinary.sessionTTL = ttl
		return in.finishWeb(t, in.beginLogin(t, false))
	}
	short := login(2 * time.Second)
	work := discoveryDue(t, in)
	require.Len(t, work, 1)
	long := login(4 * time.Second)
	expiry := loginExpiry(t, db, long)
	awaitSessionExpiry(t, db, loginExpiry(t, db, short))
	require.Error(t, in.Handler.CheckSavesPermission(ctx, short.DID, short.SessionID))
	assert.Error(t, in.Handler.WithSavesGrant(ctx, work[0], discoveryGetSpaceThrough))
	assert.Zero(t, len(resource.calls()), "expired work cannot dispatch before cleanup")
	before := f.TokenRequests()
	assert.Error(t, savesCycleResourceCall(ctx, in, short.DID, work[0].GrantSessionID))
	assert.Equal(t, before, f.TokenRequests(), "expired work cannot refresh before cleanup")
	require.NoError(t, in.Handler.CheckSavesPermission(ctx, long.DID, long.SessionID))
	require.NoError(t, in.Private.LogoutSession(ctx, long.DID, long.SessionID))
	returning := login(time.Second)
	require.NoError(t, in.Handler.CheckSavesPermission(ctx, returning.DID, returning.SessionID))
	require.Equal(t, work[0].Generation, savesStoreRead(t, in.Private, returning.SessionID).Generation)
	require.True(t, loginExpiry(t, db, returning).Before(expiry))
	f.mu.Lock()
	f.TokenScope = loginBase
	f.mu.Unlock()
	base := login(time.Hour)
	require.Error(t, in.Handler.CheckSavesPermission(ctx, base.DID, base.SessionID))
	awaitSessionExpiry(t, db, expiry)
	n, err := in.Private.DisconnectLapsedSavesEnrollments(ctx, expiry.Add(-time.Microsecond))
	require.NoError(t, err)
	require.Zero(t, n, "shorter renewal cannot shrink the longest authorized deadline")
	n, err = in.Private.DisconnectLapsedSavesEnrollments(ctx, expiry)
	require.NoError(t, err)
	require.Equal(t, 1, n, "the longer unscoped login cannot retain Saves")
	in.ordinaryLogin(t, base)
}

func TestSavesCustodyDelayedChallenge(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	f := newSavesFixture(t)
	f.TokenScope = loginBase + " " + savesNormalizedScope
	inner := f.server.Config.Handler
	started, release := make(chan struct{}, 1), make(chan struct{})
	var challenged atomic.Bool
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/xrpc/com.atproto.space.getSpace" {
			inner.ServeHTTP(w, r)
			return
		}
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			challenged.Store(true)
			w.Header().Set("WWW-Authenticate", `DPoP error="invalid_token"`)
			w.WriteHeader(http.StatusUnauthorized)
		case <-r.Context().Done():
		}
	})
	in := newSavesCycleInstance(t, f, db)
	in.Ordinary.sessionTTL = 2 * time.Second
	web := in.finishWeb(t, in.beginLogin(t, false))
	expiry := loginExpiry(t, db, web)
	work := discoveryDue(t, in)
	require.Len(t, work, 1)
	before := f.TokenRequests()
	done := make(chan error, 1)
	go func() { done <- in.Handler.WithSavesGrant(ctx, work[0], discoveryGetSpaceThrough) }()
	select {
	case <-started:
		require.True(t, withdrawalNow(t, db).Before(expiry))
	case err := <-done:
		t.Fatalf("private request ended before challenge: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("private request never reached provider")
	}
	awaitSessionExpiry(t, db, expiry)
	close(release)
	assert.Error(t, <-done)
	require.True(t, challenged.Load())
	assert.Equal(t, before, f.TokenRequests(), "a challenge after expiry cannot spend the refresh token")
}

func TestSavesCustodyRenewalOverlapsSweep(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	f := newSavesFixture(t)
	f.TokenScope = loginBase + " " + savesNormalizedScope
	provider := installSavesCycleProvider(t, f)
	provider.combinedScope = f.TokenScope
	in := newSavesCycleInstance(t, f, db)
	in.Ordinary.sessionTTL = 2 * time.Second
	web := in.finishWeb(t, in.beginLogin(t, false))
	expiry := loginExpiry(t, db, web)
	in.Ordinary.sessionTTL = time.Hour

	// Hold the final credential write so the renewed deadlines are uncommitted
	// when the sweep reads the previous grant and tries to withdraw it.
	blocker, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	var pid int
	require.NoError(t, blocker.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM saves_login_sessions
		WHERE did=$1 AND session_id=$2 FOR UPDATE`, web.DID.String(), web.SessionID).Scan(&pid))
	refresh := make(chan error, 1)
	go func() { refresh <- in.refreshLogin(t, web) }()
	awaitBlocked := func(blockingPID int) int {
		t.Helper()
		var waiting int
		require.Eventually(t, func() bool {
			return db.QueryRowContext(ctx, `SELECT pid FROM pg_stat_activity WHERE datname=current_database()
				AND $1=ANY(pg_blocking_pids(pid))`, blockingPID).Scan(&waiting) == nil
		}, 3*time.Second, 10*time.Millisecond)
		return waiting
	}
	renewalPID := awaitBlocked(pid)
	require.True(t, withdrawalNow(t, db).Before(expiry))
	awaitSessionExpiry(t, db, expiry)
	var withdrawn int
	sweep := make(chan error, 1)
	go func() {
		var sweepErr error
		withdrawn, sweepErr = in.Private.DisconnectLapsedSavesEnrollments(ctx, expiry)
		sweep <- sweepErr
	}()
	awaitBlocked(renewalPID)
	require.NoError(t, blocker.Rollback())
	require.NoError(t, <-refresh)
	require.NoError(t, <-sweep)
	assert.Zero(t, withdrawn)
	pending, _ := withdrawalPending(t, in.Private)
	assert.Empty(t, pending)
	assert.NoError(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
}

func TestSavesCustodyDisclosureRollback(t *testing.T) {
	ctx, db := t.Context(), testkit.DB(t)
	f := newSavesFixture(t)
	f.TokenScope = loginBase + " " + savesNormalizedScope
	provider := installSavesCycleProvider(t, f)
	provider.combinedScope = f.TokenScope
	in := newSavesCycleInstance(t, f, db)
	in.Ordinary.sessionTTL = 2 * time.Second
	web := in.finishWeb(t, in.beginLogin(t, false))
	expiry := loginExpiry(t, db, web)
	old := savesStoreRead(t, in.Private, web.SessionID)
	require.NoError(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))

	// A replica with a new disclosure can extend only the ordinary session.
	next := newSavesCycleInstance(t, f, db)
	next.Ordinary.sessionTTL = time.Hour
	next.Handler = NewOAuthHandler(next.Client, NewMobileAwareStoreWrapper(next.Ordinary), WithSavesAuthorization(SavesAuthorizationConfig{
		Scopes: []string{"atproto", savesScope}, ConsentVersion: savesVersion + "-next", Store: next.Private,
	}))
	require.ErrorIs(t, next.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID), ErrSavesNotAuthorized)
	require.NoError(t, next.refreshLogin(t, web))
	require.True(t, loginExpiry(t, db, web).After(expiry))
	awaitSessionExpiry(t, db, expiry)

	// Route back to the original disclosure before cleanup has run.
	in.Ordinary.sessionTTL = time.Hour
	in.ordinaryLogin(t, web)
	assert.Error(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
	require.NoError(t, in.refreshLogin(t, web))
	in.ordinaryLogin(t, web)
	assert.Error(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID), "ordinary refresh must not revive expired custody")
	assert.Empty(t, discoveryDue(t, in))
	for range 2 {
		_, err := in.Private.DisconnectLapsedSavesEnrollments(ctx, time.Time{})
		require.NoError(t, err)
	}
	in.ordinaryLogin(t, web)
	pending, _ := withdrawalPending(t, in.Private)
	require.Equal(t, []withdrawalErasure{{savesOwnerDID, savesOrigin, old.Generation}}, pending)
}

func TestSavesCustodyLateRenewal(t *testing.T) {
	for _, mode := range []string{"approval before sweep", "refresh before sweep", "refresh across sweep"} {
		t.Run(mode, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			f := newSavesFixture(t)
			f.TokenScope = loginBase + " " + savesNormalizedScope
			provider := installSavesCycleProvider(t, f)
			provider.combinedScope = f.TokenScope
			in := newSavesCycleInstance(t, f, db)
			in.Ordinary.sessionTTL = 2 * time.Second
			web := in.finishWeb(t, in.beginLogin(t, false))
			expiry := loginExpiry(t, db, web)
			old := savesStoreRead(t, in.Private, web.SessionID)
			in.Ordinary.sessionTTL = time.Hour
			if mode != "approval before sweep" {
				provider.holdNextRefresh()
				defer provider.releaseRefresh()
				// The ordinary operation may fail or continue without Saves.
				// Neither ordering may renew the expired enrollment.
				done := make(chan struct{})
				go func() { defer close(done); _ = in.refreshLogin(t, web) }()
				provider.awaitHeldRefresh(t)
				awaitSessionExpiry(t, db, expiry)
				if mode == "refresh before sweep" {
					provider.releaseRefresh()
					<-done
					assert.Error(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
				}
				_, err := in.Private.DisconnectLapsedSavesEnrollments(ctx, time.Time{})
				provider.releaseRefresh()
				<-done
				require.NoError(t, err)
				assert.Error(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
			} else {
				require.NoError(t, in.Private.LogoutSession(ctx, web.DID, web.SessionID))
				awaitSessionExpiry(t, db, expiry)
				fresh := in.finishWeb(t, in.beginLogin(t, false))
				in.ordinaryLogin(t, fresh)
				if in.Handler.CheckSavesPermission(ctx, fresh.DID, fresh.SessionID) == nil {
					assert.Greater(t, savesStoreRead(t, in.Private, fresh.SessionID).Generation, old.Generation)
				}
				_, err := in.Private.DisconnectLapsedSavesEnrollments(ctx, time.Time{})
				require.NoError(t, err)
			}
			pending, _ := withdrawalPending(t, in.Private)
			require.Equal(t, []withdrawalErasure{{savesOwnerDID, savesOrigin, old.Generation}}, pending)
		})
	}
}
