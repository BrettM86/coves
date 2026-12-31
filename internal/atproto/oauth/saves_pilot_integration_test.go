//go:build integration

package oauth

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"Coves/internal/core/saves"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setPilot(t *testing.T, h *OAuthHandler, contents string) {
	t.Helper()
	require.NoError(t, os.WriteFile(h.saves.pilotFile, []byte(contents), 0o600))
}

func TestSavesPilotPendingLogin(t *testing.T) {
	for _, stage := range []string{"/par", "/token", "mobile redemption", "expired code"} {
		t.Run(stage, func(t *testing.T) {
			f := newSavesFixture(t)
			f.TokenScope = loginBase + " " + savesNormalizedScope
			if stage == "/par" {
				// The replacement authorization requests only ordinary scopes.
				f.TokenScope = loginBase
			}
			in := newSavesCycleInstance(t, f, testkit.DB(t))
			inner := f.server.Config.Handler
			f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == stage {
					if err := os.WriteFile(in.Handler.saves.pilotFile, []byte("off"), 0o600); err != nil {
						t.Error(err)
					}
				}
				inner.ServeHTTP(w, r)
			})
			p := in.beginLogin(t, true)
			code := renderedDeepLink(t, f.Callback(in.Handler, p.state, nil, p.cookies)).Query().Get("code")
			require.NotEmpty(t, code)
			want := http.StatusOK
			switch stage {
			case "mobile redemption":
				setPilot(t, in.Handler, "delayed")
			case "expired code":
				_, err := in.Private.db.Exec(`UPDATE oauth_mobile_codes SET expires_at=now()`)
				require.NoError(t, err)
				want = http.StatusBadRequest
			}
			token := postMobileToken(in.Handler, "application/json", tokenBody(code, savesMobileVerifier))
			require.Equal(t, want, token.Code)
			setPilot(t, in.Handler, "on")
			in.noEnrollment(t, p.state)
			require.Empty(t, in.Handler.SavesDiscoveryWake())
		})
	}
}

func TestSavesPilotActivationWait(t *testing.T) {
	db := testkit.DB(t)
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	in := newSavesCycleInstance(t, f, db)
	web := in.session(t, savesOwnerDID, "web")
	original := in.grant(t, web)
	candidate := historicalCandidate(t, in.Private, web, "replacement")
	release := holdSavesAuthorizationRow(t, db, candidate.State)
	var activation error
	savesCycleTogether(func(done <-chan struct{}) {
		require.True(t, awaitSavesLockWaiters(t, db, 1, done))
		setPilot(t, in.Handler, "delayed")
		release()
	}, func() { activation = activateHistorical(t.Context(), in.Handler, candidate) })
	require.Error(t, activation)
	w, err := in.Handler.SavesReadGrant(t.Context(), web.DID, web.SessionID)
	require.NoError(t, err)
	require.Equal(t, original, w.GrantSessionID)
}

func TestSavesRefreshCutoff(t *testing.T) {
	for _, timing := range []string{"startup", "challenge", "dispatched"} {
		t.Run(timing, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			f := newSavesFixture(t)
			f.TokenScope = loginBase + " " + savesNormalizedScope
			provider := installSavesCycleProvider(t, f)
			provider.combinedScope = f.TokenScope
			in := newSavesCycleInstance(t, f, db)
			if timing == "challenge" {
				inner := f.server.Config.Handler
				f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/xrpc/com.atproto.space.getSpace" {
						if err := os.WriteFile(in.Handler.saves.pilotFile, []byte("off"), 0o600); err != nil {
							t.Error(err)
						}
						w.Header().Set("WWW-Authenticate", `DPoP error="invalid_token"`)
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					inner.ServeHTTP(w, r)
				})
			}
			web := in.finishWeb(t, in.beginLogin(t, false))
			calls := func() int {
				provider.mu.Lock()
				defer provider.mu.Unlock()
				return provider.refreshes
			}
			switch timing {
			case "startup":
				in = newSavesCycleInstance(t, f, db)
				setPilot(t, in.Handler, "off")
				// The return status of a paused pass is not the contract.
				_, _ = in.Handler.CheckSavesGrantCoverage(ctx)
				require.Zero(t, calls(), "startup spent a rotating token while off")
			case "challenge":
				work := discoveryDue(t, in)
				require.Len(t, work, 1)
				require.Error(t, in.Handler.WithSavesGrant(ctx, work[0], discoveryGetSpaceThrough))
				require.Equal(t, savesOff, in.Handler.saves.mode())
				require.Zero(t, calls(), "resource challenge spent a rotating token after cutoff")
			case "dispatched":
				provider.holdNextRefresh()
				defer provider.releaseRefresh()
				done := make(chan struct{})
				go func() {
					defer close(done)
					// The next refresh proves persistence regardless of the paused pass status.
					_ = in.Handler.RevalidateSavesGrants(ctx)
				}()
				provider.awaitHeldRefresh(t)
				setPilot(t, in.Handler, "off")
				provider.releaseRefresh()
				<-done
				require.Equal(t, 1, calls())
			}
			before := calls()
			require.NoError(t, in.refreshLogin(t, web), "ordinary rotation must still work while off")
			require.Equal(t, before+1, calls())
			setPilot(t, in.Handler, "on")
			if timing == "startup" {
				covered, err := in.Handler.CheckSavesGrantCoverage(ctx)
				require.NoError(t, err)
				require.True(t, covered)
			} else {
				require.NoError(t, in.Handler.RevalidateSavesGrants(ctx))
			}
			require.Equal(t, before+2, calls())
			require.NoError(t, in.Handler.CheckSavesPermission(ctx, web.DID, web.SessionID))
		})
	}
}

func TestSavesRecoveryCutoff(t *testing.T) {
	for _, phase := range []string{"stage", "publish"} {
		t.Run(phase, func(t *testing.T) {
			s := newRecoveryFixture(t)
			h, ctx := s.in.Handler, t.Context()
			s.process(t, s.owner, streamFrame(s.owner, 1, streamKey), "")
			require.NoError(t, s.recoveryChange(t, 4, "recover"))
			pending := func() SavesRecovery {
				t.Helper()
				jobs, err := h.PendingSavesRecovery(ctx)
				require.NoError(t, err)
				require.Len(t, jobs, 1)
				require.NoError(t, h.LoadSavesRecovery(ctx, &jobs[0]))
				return jobs[0]
			}
			job := pending()
			frames := []saves.Frame{streamFrame(s.owner, 3, streamOther)}
			tx, err := s.db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			if phase == "stage" {
				_, err = tx.ExecContext(ctx, `SELECT FROM saves_stream_recovery WHERE owner_did=$1 FOR UPDATE`, savesOwnerDID)
			} else {
				// Allow fold's read; block Publish's ledger insert after the old records were deleted.
				_, err = tx.ExecContext(ctx, `LOCK saves_record_keys IN SHARE MODE`)
			}
			require.NoError(t, err)
			savesCycleTogether(func(done <-chan struct{}) {
				require.True(t, awaitSavesLockWaiters(t, s.db, 1, done))
				setPilot(t, h, "off")
				require.NoError(t, tx.Rollback())
			}, func() {
				if phase == "stage" {
					err = h.StageSavesRecovery(ctx, &job, 3, frames)
				} else {
					err = h.CompleteSavesRecovery(ctx, job, 5, frames)
				}
			})
			assert.ErrorIs(t, err, ErrSavesPilotOff)
			s.records(t, s.owner, streamKey)
			setPilot(t, h, "on")
			job = pending()
			require.Zero(t, job.Shadow.Through)
			require.NoError(t, h.StageSavesRecovery(ctx, &job, 3, frames))
			require.NoError(t, h.CompleteSavesRecovery(ctx, pending(), 5, nil))
			s.records(t, s.owner, streamOther)
		})
	}
}

func TestSavesPilotQueuedFrame(t *testing.T) {
	for _, timing := range []string{"queued", "selected", "dispatch", "verified", "checkpoint", "recovery"} {
		t.Run(timing, func(t *testing.T) {
			s := newRecoveryFixture(t)
			ctx, h := t.Context(), s.in.Handler
			cutoff := func() { setPilot(t, h, "off") }
			if timing == "queued" {
				cutoff()
			}
			consumer := saves.Consumer{Verify: func(ctx context.Context, space string) (SavesGrantWork, string, error) {
				w, err := h.SavesStreamWork(ctx, space)
				if err == nil && w == s.owner {
					if timing == "selected" {
						cutoff()
					}
					err = h.WithSavesGrant(ctx, w, func(ctx context.Context, host string, send SavesResourceRequest) error {
						if timing == "dispatch" {
							cutoff()
						}
						return discoveryGetSpaceThrough(ctx, host, send)
					})
					if timing == "verified" {
						require.NoError(t, err)
						cutoff()
					}
				}
				return w, "com.atproto.personalspace.policy", err
			}, Apply: h.ApplySavesChange, Alert: func() { t.Error("stream stopped") }}
			frame := streamFrame(s.owner, 1, streamKey)
			var err error
			waiting := timing == "checkpoint" || timing == "recovery"
			if waiting {
				if timing == "recovery" {
					require.NoError(t, h.ScheduleSavesRecovery(ctx))
					jobs, err := h.PendingSavesRecovery(ctx)
					require.NoError(t, err)
					for _, job := range jobs {
						require.NoError(t, h.CompleteSavesRecovery(ctx, job, 1, nil))
					}
				}
				tx, beginErr := s.db.BeginTx(ctx, nil)
				require.NoError(t, beginErr)
				defer func() { _ = tx.Rollback() }()
				var cursor uint64
				if timing == "recovery" {
					// Recovery holds this row while publishing, not the checkpoint.
					require.NoError(t, tx.QueryRowContext(ctx, `SELECT target FROM saves_stream_recovery WHERE owner_did=$1 AND NOT pending FOR NO KEY UPDATE`, savesOwnerDID).Scan(&cursor))
				} else {
					require.NoError(t, tx.QueryRowContext(ctx, `SELECT cursor FROM saves_stream_checkpoints FOR UPDATE`).Scan(&cursor))
				}
				savesCycleTogether(func(done <-chan struct{}) {
					require.True(t, awaitSavesLockWaiters(t, s.db, 1, done))
					cutoff()
					require.NoError(t, tx.Rollback())
				}, func() { _, err = consumer.Process(ctx, "archive-a", frame) })
				s.progress(t, 1)
				s.records(t, s.owner)
			} else {
				_, err = consumer.Process(ctx, "archive-a", frame)
			}
			require.NoError(t, err)
			jobs, err := h.PendingSavesRecovery(ctx)
			require.NoError(t, err)
			require.Empty(t, jobs)
			// The cutoff applies to both accounts. Resume before the peer's frame.
			setPilot(t, h, "on")
			_, err = consumer.Process(ctx, "archive-a", streamFrame(s.peer, 2, streamKey))
			require.NoError(t, err)
			s.progress(t, 2)
			s.records(t, s.owner)
			s.records(t, s.peer, streamKey)
			jobs, err = h.PendingSavesRecovery(ctx)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			require.Equal(t, s.owner, jobs[0].Work)
			require.Zero(t, jobs[0].attempts)
			if waiting {
				require.NoError(t, h.CompleteSavesRecovery(ctx, jobs[0], 3, []saves.Frame{frame}))
				s.records(t, s.owner, streamKey)
				return
			}
			cutoff()
			if timing == "verified" {
				j := jobs[0]
				frames := []saves.Frame{streamFrame(s.owner, 1, streamKey)}
				err = h.StageSavesRecovery(ctx, &j, j.Through, frames)
				require.ErrorIs(t, err, ErrSavesPilotOff)
				err = h.CompleteSavesRecovery(ctx, jobs[0], 3, frames)
				require.ErrorIs(t, err, ErrSavesPilotOff)
				require.NoError(t, h.RetrySavesRecovery(ctx, jobs[0], err))
				s.records(t, s.owner)
			}
			err = h.WithSavesInventory(ctx, jobs[0].Work, discoveryGetSpaceThrough)
			require.Error(t, err)
			require.NoError(t, h.RetrySavesRecovery(ctx, jobs[0], err))
			require.Zero(t, savesLifecycleCount(t, s.db, `SELECT attempts FROM saves_stream_recovery WHERE owner_did=$1`, savesOwnerDID))
		})
	}
}

func TestSavesPilotInventoryDispatch(t *testing.T) {
	s := newRecoveryFixture(t)
	h, ctx := s.in.Handler, t.Context()
	require.NoError(t, s.recoveryChange(t, 5, "recover"))
	jobs, err := h.PendingSavesRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	j := jobs[0]
	j.Inventory = saves.InventoryProgress{Cursor: "page-two", Matched: map[string]string{streamKey: streamCID}}
	require.NoError(t, h.RetrySavesRecovery(ctx, j, saves.ErrWaiting))
	var retryAt time.Time
	var sealed []byte
	require.NoError(t, s.db.QueryRow(`UPDATE saves_stream_recovery SET retry_at=now() WHERE owner_did=$1 RETURNING retry_at,sealed_inventory`, savesOwnerDID).Scan(&retryAt, &sealed))
	require.NotEmpty(t, sealed)
	err = h.WithSavesInventory(ctx, j.Work, func(ctx context.Context, host string, send SavesResourceRequest) error {
		setPilot(t, h, "off")
		return discoveryGetSpaceThrough(ctx, host, send)
	})
	require.ErrorIs(t, err, saves.ErrScopeRetry)
	require.ErrorIs(t, err, ErrSavesPilotOff)
	require.NoError(t, h.RetrySavesRecovery(ctx, j, err))
	require.Equal(t, 1, savesLifecycleCount(t, s.db, `SELECT count(*) FROM saves_stream_recovery
		WHERE owner_did=$1 AND attempts=$2 AND retry_at=$3 AND sealed_inventory=$4`, savesOwnerDID, j.attempts, retryAt, sealed))
}

func TestSavesPilotHealthSQL(t *testing.T) {
	s := newRecoveryFixture(t)
	ctx := t.Context()
	require.NoError(t, s.in.Handler.ScheduleSavesRecovery(ctx))
	_, err := s.db.Exec(`UPDATE saves_stream_recovery SET target=35,staged=4 WHERE owner_did=$1`, savesOwnerDID)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE saves_stream_recovery SET target=60,pending=false WHERE owner_did=$1`, savesModeratorDID)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE saves_authorizations SET failed_checks=3 WHERE owner_did=$1 AND phase='active'`, savesOwnerDID)
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO saves_stream_issues SELECT owner_did,origin,incarnation,generation,'conflict',7 FROM saves_catalogue`)
	require.NoError(t, err)
	got, err := s.in.Private.SavesHealth(ctx)
	require.NoError(t, err)
	// The owner has an active grant on each of two origins; the peer is healthy.
	require.Equal(t, SavesHealth{PendingReplayGap: 31, ImportBacklog: 1, FailedGrants: 2, Rejected: 14}, got)
}
