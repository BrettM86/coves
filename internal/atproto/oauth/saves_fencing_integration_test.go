//go:build integration

package oauth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/require"

	"Coves/tests/testkit"
)

type restartBeforePersistence struct {
	historicalStore
	restart func()
}

func (s restartBeforePersistence) StageSavesCandidate(ctx context.Context, a SavesAuthorization, grant indigooauth.ClientSessionData) error {
	s.restart()
	return s.historicalStore.StageSavesCandidate(ctx, a, grant)
}

func (s restartBeforePersistence) SaveSession(ctx context.Context, grant indigooauth.ClientSessionData) error {
	s.restart()
	return s.historicalStore.SaveSession(ctx, grant)
}

func TestWithdrawalOverlappingStartup(t *testing.T) {
	for _, mode := range []string{"exchange", "refresh"} {
		t.Run(mode, func(t *testing.T) {
			db := testkit.DB(t)
			f := newSavesFixture(t)
			in := newSavesCycleInstance(t, f, db)
			web := in.session(t, savesOwnerDID, "web")
			if mode == "refresh" {
				in.grant(t, web)
			}
			var restarted *OAuthHandler
			in.Handler.saves.store = restartBeforePersistence{in.Private, func() {
				restarted = newSavesCycleInstance(t, f, db).Handler
			}}
			if mode == "exchange" {
				in.grant(t, web)
			} else {
				require.NoError(t, in.Handler.RevalidateSavesGrants(t.Context()))
			}
			require.NotNil(t, restarted)
			require.ErrorIs(t, restarted.CheckSavesPermission(t.Context(), web.DID, web.SessionID), ErrSavesReconnect)
			before := f.TokenRequests()
			require.NoError(t, restarted.CheckDueSavesGrants(t.Context()))
			require.Equal(t, before+1, f.TokenRequests())
		})
	}
}

func TestWithdrawalRetainedReplacementLapse(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	answer := withdrawalTokenEndpoint(f)
	in := newSavesCycleInstance(t, f, db)
	web := in.session(t, savesOwnerDID, "web")
	in.grant(t, web)
	_, err := db.Exec(`UPDATE saves_authorizations SET lost_at=now()-interval '29 days',failed_checks=1`)
	require.NoError(t, err)
	candidate := historicalCandidate(t, in.Private, web, "replacement")
	restarted := newSavesCycleInstance(t, f, db)
	// The retained candidate predates startup. Its grant is unverified,
	// so its failed validation does not change ordinary custody.
	candidate.verification = 0
	require.NoError(t, activateHistorical(t.Context(), restarted.Handler, candidate))
	answer(400, `{"error":"invalid_grant"}`)
	require.Error(t, restarted.Handler.CheckDueSavesGrants(t.Context()))
	_, err = db.Exec(`UPDATE saves_authorizations SET lost_at=lost_at-interval '2 days'`)
	require.NoError(t, err)
	n, err := in.Private.DisconnectLapsedSavesEnrollments(t.Context(), time.Time{})
	require.NoError(t, err)
	require.Zero(t, n, "an old loss does not expire the ordinary session")
}

func TestWithdrawalAfterReenrollment(t *testing.T) {
	in := newSavesCycleInstance(t, newSavesFixture(t), testkit.DB(t))
	web := in.session(t, savesOwnerDID, "web")
	in.grant(t, web)
	old, err := in.Private.SavesFence(t.Context(), web.DID, savesOrigin, web.SessionID)
	require.NoError(t, err)
	require.NoError(t, withdrawalConfirm(t.Context(), in))
	in.grant(t, web)
	// Background confirmation of the stale target is a successful no-op.
	require.NoError(t, in.Private.DisconnectSavesEnrollment(t.Context(), web.DID, savesOrigin, old.incarnation, old.Generation))
	require.NoError(t, in.Handler.CheckSavesPermission(t.Context(), web.DID, web.SessionID))
	jobs, err := in.Private.PendingSavesErasures(t.Context())
	require.NoError(t, err)
	require.Len(t, jobs, 1)
}

func TestWithdrawalUnlockPrivacy(t *testing.T) {
	in := newSavesCycleInstance(t, newSavesFixture(t), testkit.DB(t))
	var logs bytes.Buffer
	previous := slog.Default()
	defer slog.SetDefault(previous)
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	store := savesGrantStore{handler: in.Handler}
	err := store.coordinate(t.Context(), savesOwnerDID, "private-grant", func(ctx context.Context) error {
		_, err := in.Ordinary.sessionDatabase(ctx).ExecContext(ctx, `SELECT pg_advisory_unlock_all()`)
		return err
	})
	require.NoError(t, err)
	require.Contains(t, logs.String(), "failed to release")
	require.NotContains(t, logs.String(), savesOwnerDID)
	require.NotContains(t, logs.String(), hashSavesSecret("private-grant"))
}

func TestWithdrawalRetainedCandidate(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	in := newSavesCycleInstance(t, f, db)
	web := in.session(t, savesOwnerDID, "web")
	candidate := historicalCandidate(t, in.Private, web, "retained")
	restarted := newSavesCycleInstance(t, f, db)
	require.NoError(t, activateHistorical(t.Context(), restarted.Handler, candidate))
	h := restarted.Handler
	require.ErrorIs(t, h.CheckSavesPermission(t.Context(), web.DID, web.SessionID), ErrSavesNotAuthorized)
	before := f.TokenRequests()
	require.NoError(t, h.CheckDueSavesGrants(t.Context()))
	require.Equal(t, before+1, f.TokenRequests())
	require.NoError(t, h.CheckSavesPermission(t.Context(), web.DID, web.SessionID))
}

func TestWithdrawalVerificationExpiry(t *testing.T) {
	for _, mode := range []string{"stale", "renewed", "failed", "retired"} {
		t.Run(mode, func(t *testing.T) {
			db := testkit.DB(t)
			f := newSavesFixture(t)
			in := newSavesCycleInstance(t, f, db)
			web := in.session(t, savesOwnerDID, "web")
			grant := in.grant(t, web)
			peer := in.grant(t, in.session(t, savesOwnerDID, "peer"))
			_, err := db.Exec(`UPDATE saves_authorizations SET checked_at=clock_timestamp()-interval '31 days' WHERE grant_session_id<>$1 OR NOT $2`, peer, mode == "renewed")
			require.NoError(t, err)
			ctx := t.Context()
			if mode == "failed" {
				require.NoError(t, in.Private.RecordSavesCheck(ctx, savesCycleGrantRecord(t, in, web.DID, grant).State, 0))
			}
			if mode == "retired" {
				require.NoError(t, in.Private.LogoutSession(ctx, web.DID, web.SessionID))
			}
			h := newSavesCycleInstance(t, f, db).Handler
			if mode == "renewed" {
				require.NoError(t, h.RevalidateSavesGrants(ctx))
				require.NoError(t, h.CheckSavesPermission(ctx, web.DID, web.SessionID))
				return
			}
			require.Error(t, h.CheckSavesPermission(ctx, web.DID, web.SessionID))
			n, err := in.Private.DisconnectLapsedSavesEnrollments(ctx, time.Now())
			require.NoError(t, err)
			require.Zero(t, n, "stale verification is not ordinary expiry")
			require.NoError(t, h.RevalidateSavesGrants(ctx))
			require.NoError(t, h.CheckSavesPermission(ctx, web.DID, "peer"))
		})
	}
}

func TestWithdrawalFastWorker(t *testing.T) {
	db := testkit.DB(t)
	in := newSavesCycleInstance(t, newSavesFixture(t), db)
	in.grant(t, in.session(t, savesOwnerDID, "web"))
	_, err := db.Exec(`UPDATE saves_authorizations SET lost_at=clock_timestamp()-interval '30 days'+interval '1 minute', failed_checks=1`)
	require.NoError(t, err)
	n, err := in.Private.DisconnectLapsedSavesEnrollments(t.Context(), withdrawalNow(t, db).Add(time.Hour))
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestWithdrawalBackgroundAfterCleanup(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{true: "failure", false: "success"}[fail], func(t *testing.T) {
			db := testkit.DB(t)
			f := newSavesFixture(t)
			answer := withdrawalTokenEndpoint(f)
			in := newSavesCycleInstance(t, f, db)
			in.grant(t, in.session(t, savesOwnerDID, "web"))
			ctx := t.Context()
			_, err := db.Exec(`UPDATE oauth_sessions SET expires_at=now()-interval '1 minute'; UPDATE saves_authorizations SET checked_at=now()-interval '65 minutes'`)
			require.NoError(t, err)
			n, err := in.Ordinary.CleanupExpiredSessions(ctx)
			require.NoError(t, err)
			require.EqualValues(t, 1, n)
			n, err = in.Private.CleanupExpiredSavesAuthorizations(ctx, time.Hour)
			require.NoError(t, err)
			require.Positive(t, n)
			if fail {
				answer(503, `{}`)
			}
			err = in.Handler.CheckDueSavesGrants(ctx)
			if fail {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			checks, err := in.Private.SavesGrantChecks(ctx, savesOrigin)
			require.NoError(t, err)
			require.Len(t, checks, 1)
			require.Equal(t, !fail, in.Handler.usableSavesGrant(checks[0]))
			require.False(t, in.Handler.checkDue(checks[0]))
			var lost bool
			require.NoError(t, db.QueryRow(`SELECT lost_at IS NOT NULL FROM saves_authorizations`).Scan(&lost))
			require.Equal(t, fail, lost)
		})
	}
}

func TestWithdrawalLoadedDispatch(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	p := installSavesCycleProvider(t, f)
	in := newSavesCycleInstance(t, f, db)
	web := in.session(t, savesOwnerDID, "web")
	grant := in.grant(t, web)
	ctx := t.Context()
	err := RunSessionOperation(ctx, in.Handler.savesClientApp(in.Private), web.DID, grant, func(s *indigooauth.ClientSession) error {
		require.NoError(t, withdrawalConfirm(t.Context(), in))
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Data.HostURL+"/xrpc/com.atproto.space.listRecords", nil)
		require.NoError(t, err)
		res, err := s.DoWithAuth(s.Client, req, "com.atproto.space.listRecords")
		if res != nil {
			_ = res.Body.Close()
		}
		return err
	})
	require.Error(t, err)
	require.Empty(t, p.resourceCalls())
}

func TestWithdrawalScheduledRenewal(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	in := newSavesCycleInstance(t, f, db)
	web := in.session(t, savesOwnerDID, "web")
	in.grant(t, web)
	ctx := t.Context()
	_, err := db.Exec(`UPDATE saves_authorizations SET checked_at=clock_timestamp()+interval '5 seconds'`)
	require.NoError(t, err)
	h := newSavesCycleInstance(t, f, db).Handler
	require.ErrorIs(t, h.CheckSavesPermission(ctx, web.DID, web.SessionID), ErrSavesNotAuthorized)
	before := f.TokenRequests()
	require.NoError(t, h.CheckDueSavesGrants(ctx))
	require.Equal(t, before+1, f.TokenRequests())
	require.NoError(t, h.CheckSavesPermission(ctx, web.DID, web.SessionID))
	_, err = db.Exec(`UPDATE saves_authorizations SET checked_at=clock_timestamp()-interval '5 seconds'`)
	require.NoError(t, err)
	require.NoError(t, h.CheckSavesPermission(ctx, web.DID, web.SessionID))
	_, err = db.Exec(`UPDATE saves_authorizations SET checked_at=clock_timestamp()-interval '61 minutes'`)
	require.NoError(t, err)
	require.ErrorIs(t, h.CheckSavesPermission(ctx, web.DID, web.SessionID), ErrSavesNotAuthorized)
	require.NoError(t, h.CheckDueSavesGrants(ctx))
	require.Equal(t, before+2, f.TokenRequests())
	require.NoError(t, h.CheckSavesPermission(ctx, web.DID, web.SessionID))
}

func TestWithdrawalStartupMarkerUnavailable(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	in := newSavesCycleInstance(t, f, db)
	web := in.session(t, savesOwnerDID, "web")
	in.grant(t, web)
	ctx := t.Context()
	_, err := db.Exec(`ALTER SEQUENCE saves_verification_order RENAME TO unavailable_order`)
	require.NoError(t, err)
	h := newSavesCycleInstance(t, f, db).Handler
	require.ErrorIs(t, h.CheckSavesPermission(ctx, web.DID, web.SessionID), ErrSavesNotAuthorized)
	require.Error(t, h.CheckDueSavesGrants(ctx))
	_, err = db.Exec(`ALTER SEQUENCE unavailable_order RENAME TO saves_verification_order`)
	require.NoError(t, err)
	require.NoError(t, h.CheckDueSavesGrants(ctx))
	require.NoError(t, h.CheckSavesPermission(ctx, web.DID, web.SessionID))
}

func TestWithdrawalOldLossBeforeSessionExpiry(t *testing.T) {
	for _, mode := range []string{"alone", "peer", "replacement", "logout"} {
		t.Run(mode, func(t *testing.T) {
			db := testkit.DB(t)
			f := newSavesFixture(t)
			in := newSavesCycleInstance(t, f, db)
			web := in.session(t, savesOwnerDID, "web")
			grant := in.grant(t, web)
			ctx := t.Context()
			if mode == "logout" {
				require.NoError(t, in.Private.LogoutSession(ctx, web.DID, web.SessionID))
				_, err := db.Exec(`UPDATE saves_authorizations SET lost_at=lost_at-interval '31 days'`)
				require.NoError(t, err)
				n, err := in.Private.DisconnectLapsedSavesEnrollments(ctx, time.Time{})
				require.NoError(t, err)
				require.Zero(t, n)
				return
			}
			if mode == "peer" {
				in.grant(t, in.session(t, savesOwnerDID, "peer"))
			}
			_, err := db.Exec(`UPDATE saves_authorizations SET lost_at=clock_timestamp()-interval '31 days',failed_checks=1 WHERE grant_session_id=$1`, grant)
			require.NoError(t, err)
			if mode == "replacement" {
				candidate := historicalCandidate(t, in.Private, web, "replacement")
				require.NoError(t, activateHistorical(ctx, in.Handler, candidate))
			} else {
				h := newSavesCycleInstance(t, f, db).Handler
				require.NoError(t, h.RevalidateSavesGrants(ctx))
				require.NoError(t, h.CheckSavesPermission(ctx, web.DID, web.SessionID))
			}
			n, err := in.Private.DisconnectLapsedSavesEnrollments(ctx, time.Now())
			require.NoError(t, err)
			require.Zero(t, n)
		})
	}
}

func TestWithdrawalRefreshUncertainty(t *testing.T) {
	for _, mode := range []string{"truncated", "persist", "subject", "delete", "narrowed"} {
		t.Run(mode, func(t *testing.T) {
			db := testkit.DB(t)
			f := newSavesFixture(t)
			answer := withdrawalTokenEndpoint(f)
			in := newSavesCycleInstance(t, f, db)
			web := in.session(t, savesOwnerDID, "web")
			grant := in.grant(t, web)
			ctx := t.Context()
			peer := in.session(t, savesOwnerDID, "peer")
			peerGrant := in.grant(t, peer)
			before, err := in.Private.GetSession(ctx, web.DID, grant)
			require.NoError(t, err)
			switch mode {
			case "narrowed":
				f.mu.Lock()
				f.TokenScope = "atproto"
				f.mu.Unlock()
			case "truncated":
				answer(200, `{"access_token":`)
			case "delete":
				answer(400, `{"error":"invalid_grant"}`)
				_, err := db.Exec(`CREATE FUNCTION refuse_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'delete'; END $$; CREATE TRIGGER refuse_delete BEFORE DELETE ON saves_grant_sessions FOR EACH ROW EXECUTE FUNCTION refuse_delete()`)
				require.NoError(t, err)
			case "persist":
				_, err := db.Exec(`CREATE FUNCTION refuse_rotation() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'rotation'; END $$; CREATE TRIGGER refuse_rotation BEFORE UPDATE ON saves_grant_sessions FOR EACH ROW EXECUTE FUNCTION refuse_rotation()`)
				require.NoError(t, err)
			case "subject":
				f.mu.Lock()
				f.TokenSub = savesModeratorDID
				f.mu.Unlock()
			}
			err = RunSessionOperation(ctx, in.Handler.savesClientApp(in.Private), web.DID, grant, func(s *indigooauth.ClientSession) error { _, err := s.RefreshTokens(ctx); return err })
			require.Error(t, err)
			if mode == "delete" {
				require.ErrorIs(t, err, ErrRefreshRejected)
				_, err := db.Exec(`DROP TRIGGER refuse_delete ON saves_grant_sessions`)
				require.NoError(t, err)
			}
			after, err := in.Private.GetSession(ctx, web.DID, grant)
			if mode == "narrowed" {
				require.ErrorIs(t, err, ErrSessionNotFound)
			} else {
				require.NoError(t, err)
				require.Equal(t, before, after)
			}
			err = in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID)
			require.ErrorIs(t, err, ErrSavesNotAuthorized)
			require.ErrorIs(t, err, ErrSavesReconnect)
			resourceErr := errors.New("unrelated resource failure")
			require.ErrorIs(t, RunSessionOperation(ctx, in.Handler.savesClientApp(in.Private), peer.DID, peerGrant, func(*indigooauth.ClientSession) error { return resourceErr }), resourceErr)
			require.NoError(t, in.Handler.CheckSavesPermission(ctx, peer.DID, peer.SessionID))
			require.NoError(t, withdrawalConfirm(t.Context(), in))
			require.NotErrorIs(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID), ErrSavesReconnect)
		})
	}
}

func TestWithdrawalShortCycle(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	in := newSavesCycleInstance(t, f, db)
	web := in.session(t, savesOwnerDID, "web")
	in.grant(t, web)
	h := newSavesCycleInstance(t, f, db).Handler
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	before := f.TokenRequests()
	require.NoError(t, h.CheckDueSavesGrants(ctx))
	require.Equal(t, before, f.TokenRequests())
}

func TestWithdrawalPendingPAR(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	f.TokenScope = loginBase + " " + savesNormalizedScope
	in := newSavesCycleInstance(t, f, db)
	web := in.session(t, savesOwnerDID, "web")
	in.grant(t, web)
	other := newSavesCycleInstance(t, f, db)
	var withdrawalErr error
	wait := holdPARs(t, f, 1, func() { withdrawalErr = withdrawalConfirm(t.Context(), other) })
	done := make(chan struct{})
	start := httptest.NewRecorder()
	go func() {
		defer close(done)
		in.Handler.HandleLogin(start, httptest.NewRequest(http.MethodGet, savesOrigin+"/oauth/login?handle="+savesOwnerHandle+"&redirect=/saved", nil))
	}()
	wait()
	<-done
	require.NoError(t, withdrawalErr)
	require.Equal(t, http.StatusFound, start.Code)
	f.mu.Lock()
	state := f.parState
	f.mu.Unlock()
	late := in.finishWeb(t, pendingLogin{state, start.Result().Cookies()})
	in.noEnrollment(t, late.SessionID)
	fresh := in.finishWeb(t, in.beginLogin(t, false))
	require.NoError(t, in.Handler.CheckSavesPermission(t.Context(), fresh.DID, fresh.SessionID))
}

func TestWithdrawalDelayedConfirmation(t *testing.T) {
	for _, change := range []string{`generation=generation+1`, `incarnation=gen_random_uuid()`} {
		t.Run(change, func(t *testing.T) {
			db := testkit.DB(t)
			f := newSavesFixture(t)
			in := newSavesCycleInstance(t, f, db)
			web := in.session(t, savesOwnerDID, "web")
			in.grant(t, web)
			ctx := t.Context()
			tx, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			_, err = tx.Exec(`UPDATE saves_enrollment_fences SET ` + change)
			require.NoError(t, err)
			done := make(chan error, 1)
			go func() { done <- withdrawalConfirm(ctx, in) }()
			awaitSavesLockWaiters(t, db, 1, nil)
			require.NoError(t, tx.Commit())
			require.NoError(t, <-done)
			var generation int
			require.NoError(t, db.QueryRow(`SELECT generation FROM saves_enrollment_fences`).Scan(&generation))
			want := 1
			if change == "generation=generation+1" {
				want++
			}
			require.Equal(t, want, generation)
		})
	}
}

func TestWithdrawalConcurrentChecks(t *testing.T) {
	for _, mode := range []string{"cancel", "concurrent", "rejection"} {
		t.Run(mode, func(t *testing.T) {
			db := testkit.DB(t)
			f := newSavesFixture(t)
			p := installSavesCycleProvider(t, f)
			in := newSavesCycleInstance(t, f, db)
			web := in.session(t, savesOwnerDID, "web")
			grant := in.grant(t, web)
			a := newSavesCycleInstance(t, f, db)
			b := newSavesCycleInstance(t, f, db)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 2)
			if mode == "rejection" {
				release := holdSavesAuthorizationRow(t, db, savesCycleGrantRecord(t, in, web.DID, grant).State)
				p.rejectNextRefresh()
				go func() { done <- savesCycleResourceCall(ctx, in, web.DID, grant) }()
				awaitSavesLockWaiters(t, db, 1, nil)
				_, err := db.Exec(`SELECT FROM saves_grant_sessions WHERE session_id=$1 FOR UPDATE NOWAIT`, grant)
				require.NoError(t, err, "rejection must not lock credentials before authorization")
				fence, err := a.Private.SavesFence(ctx, web.DID, savesOrigin, web.SessionID)
				require.NoError(t, err)
				go func() {
					done <- a.Private.DisconnectSavesEnrollment(ctx, web.DID, savesOrigin, fence.incarnation, fence.Generation)
				}()
				awaitSavesLockWaiters(t, db, 2, nil)
				release()
				first, second := <-done, <-done
				if first == nil {
					first, second = second, first
				}
				require.ErrorIs(t, first, ErrRefreshRejected)
				require.NoError(t, second)
				return
			}
			p.holdNextRefresh()
			defer p.releaseRefresh()
			go func() { done <- a.Handler.CheckDueSavesGrants(ctx) }()
			p.awaitHeldRefresh(t)
			if mode == "cancel" {
				cancel()
				require.Error(t, <-done)
				require.Zero(t, savesCycleGrantRecord(t, in, web.DID, grant).FailedChecks)
				return
			}
			go func() { done <- b.Handler.CheckDueSavesGrants(ctx) }()
			awaitSavesLockWaiters(t, db, 1, nil)
			p.releaseRefresh()
			require.NoError(t, <-done)
			require.NoError(t, <-done)
			p.mu.Lock()
			defer p.mu.Unlock()
			require.Equal(t, 1, p.refreshes)
		})
	}
}
