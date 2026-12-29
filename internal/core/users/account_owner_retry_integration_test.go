//go:build integration

package users_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/jetstream"
	covesoauth "Coves/internal/atproto/oauth"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"
)

func TestAccountOwnerMarkedEvent(t *testing.T) {
	for _, scenario := range []string{"marked", "marker read failure"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			db := testkit.DB(t)
			repo := postgres.NewUserRepository(db)
			_, err := db.ExecContext(ctx, `INSERT INTO deleted_accounts(did) VALUES($1)`, ownerDID)
			require.NoError(t, err)
			seed, err := repo.Create(ctx, &users.User{DID: ownerDID, Handle: "marked.example.test", PDSURL: "https://marked.test"})
			require.NoError(t, err)
			fresh := ownerResolver(ownerDID, "changed.example.test", "https://changed.test")
			service := users.NewUserService(repo, fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh))
			consumer := jetstream.NewUserEventConsumer(service, fresh, jetstream.WithUserUncachedIdentityResolver(fresh), jetstream.WithUserIdentityRefreshLock(jetstream.NewPostgresIdentityRefreshLock(db, jetstream.IdentityRefreshLockWaitTimeout)))
			if scenario == "marker read failure" {
				_, err = db.ExecContext(ctx, `ALTER TABLE deleted_accounts RENAME TO unavailable_markers`)
				require.NoError(t, err)
			}
			err = consumer.HandleIdentityEventPublic(ctx, identityEvent(ownerDID, fresh.answer.Handle))
			if scenario == "marker read failure" {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.True(t, markerExists(t, db, ownerDID))
			}
			assert.Zero(t, fresh.resolves)
			assert.Zero(t, fresh.documentReads)
			var unchanged bool
			require.NoError(t, db.QueryRowContext(ctx, `SELECT handle=$2 AND pds_url=$3 AND updated_at=$4 AND NOT EXISTS(SELECT FROM account_identities WHERE did=$1) FROM users WHERE did=$1`, ownerDID, seed.Handle, seed.PDSURL, seed.UpdatedAt).Scan(&unchanged))
			assert.True(t, unchanged)
		})
	}
}

// Interleave a second committed writer at a precise signup boundary, without
// holding a transaction across either lookup or relying on backoff timing.
type signupBoundary struct {
	users.UserRepository
	failCapture      bool
	beforeFirstWrite func()
	afterCommit      func()
}

func (r *signupBoundary) AccountSnapshot(ctx context.Context, did string) (users.AccountSnapshot, error) {
	if r.failCapture {
		r.failCapture = false
		return users.AccountSnapshot{}, errors.New("transient snapshot read failure")
	}
	return r.UserRepository.(interface {
		AccountSnapshot(context.Context, string) (users.AccountSnapshot, error)
	}).AccountSnapshot(ctx, did)
}

func (r *signupBoundary) CreateAccountWithTerms(ctx context.Context, u *users.User, version string, accepted time.Time, verified bool) (*users.User, error) {
	if r.beforeFirstWrite != nil {
		r.beforeFirstWrite()
		r.beforeFirstWrite = nil
		return nil, errors.New("transient terms write failure")
	}
	got, err := r.UserRepository.CreateAccountWithTerms(ctx, u, version, accepted, verified)
	if err == nil && r.afterCommit != nil {
		r.afterCommit()
	}
	return got, err
}

func TestAccountOwnerSignup(t *testing.T) {
	const original, signup, latest = "original.example.test", "signup.example.test", "latest.example.test"
	for _, scenario := range []string{"capture outage", "intervening move", "new lifetime", "signup session sync", "reversed session sync"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			db := testkit.DB(t)
			repo := postgres.NewUserRepository(db)
			var creates atomic.Int32
			hosted := startHostedAccountPDS(t, ownerDID, &creates)
			_, err := repo.Create(ctx, &users.User{DID: ownerDID, Handle: original, PDSURL: hosted.URL, IndexSource: users.IndexSourceAuthorHydration})
			require.NoError(t, err)
			fresh := ownerResolver(ownerDID, signup, hosted.URL)
			boundary := &signupBoundary{UserRepository: repo}
			store := covesoauth.NewPostgresOAuthStore(db, 0).(*covesoauth.PostgresOAuthStore)
			want := signup
			switch scenario {
			case "capture outage":
				boundary.failCapture = true
			case "intervening move", "new lifetime":
				want = latest
				boundary.beforeFirstWrite = func() {
					other := ownerResolver(ownerDID, "intermediate.example.test", "https://other.test")
					login := users.NewUserService(repo, other, "", nil, "", users.WithUncachedIdentityResolver(other))
					if scenario == "new lifetime" {
						require.NoError(t, repo.Delete(ctx, ownerDID))
					}
					require.NoError(t, login.IndexAuthenticatedUser(ctx, ownerDID, other.answer.Handle, other.answer.PDSURL))
					fresh.answer.Handle = latest
				}
			case "signup session sync", "reversed session sync":
				require.NoError(t, store.SaveSession(ctx, oauth.ClientSessionData{AccountDID: ownerDID, SessionID: "active", HostURL: hosted.URL, AuthServerURL: hosted.URL, Scopes: []string{"atproto"}}))
				rows, err := store.UpdateHandleByDID(ctx, ownerDID, original)
				require.NoError(t, err)
				require.Equal(t, int64(1), rows)
				if scenario == "signup session sync" {
					break
				}
				want = latest
				boundary.afterCommit = func() {
					ownerVersion(t, db, ownerDID, signup, hosted.URL, true)
					winner := ownerResolver(ownerDID, latest, hosted.URL)
					events := users.NewUserService(repo, winner, "", nil, "", users.WithUncachedIdentityResolver(winner))
					consumer := jetstream.NewUserEventConsumer(events, winner, jetstream.WithUserUncachedIdentityResolver(winner), jetstream.WithUserIdentityRefreshLock(jetstream.NewPostgresIdentityRefreshLock(db, jetstream.IdentityRefreshLockWaitTimeout)), jetstream.WithSessionHandleUpdater(store))
					require.NoError(t, consumer.HandleIdentityEventPublic(ctx, identityEvent(ownerDID, latest)))
					var synced string
					require.NoError(t, db.QueryRowContext(ctx, `SELECT handle FROM oauth_sessions WHERE did=$1`, ownerDID).Scan(&synced))
					require.Equal(t, latest, synced)
				}
			}
			service := users.NewUserService(boundary, fresh, hosted.URL, verifiedAccountTickets{}, "integration-admin-password", users.WithInstanceDomain("coves.social"), users.WithUncachedIdentityResolver(fresh), users.WithSessionHandleUpdater(store))
			_, err = service.CreateHostedAccount(ctx, users.CreateHostedAccountRequest{Handle: "ownerexample.coves.social", Email: "owner@example.test", Password: "integration-password-1", AcceptedTermsVersion: users.CurrentTermsVersion, SignupTicket: "integration-signup-ticket"})
			require.Equal(t, int32(1), creates.Load())
			var verified bool
			require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM user_verifications WHERE did=$1 AND method='email')`, ownerDID).Scan(&verified))
			got, readErr := repo.GetByDID(ctx, ownerDID)
			require.NoError(t, readErr)
			if scenario == "new lifetime" {
				require.ErrorAs(t, err, new(*users.AccountSetupIncompleteError))
				assert.False(t, verified)
				assert.Empty(t, got.TermsVersion)
				ownerVersion(t, db, ownerDID, "intermediate.example.test", "https://other.test", true)
				return
			}
			assert.NoError(t, err)
			assert.True(t, verified)
			assert.Equal(t, users.CurrentTermsVersion, got.TermsVersion)
			assert.Equal(t, want, got.Handle)
			ownerVersion(t, db, ownerDID, want, hosted.URL, true)
			if scenario == "signup session sync" || scenario == "reversed session sync" {
				var synced string
				require.NoError(t, db.QueryRowContext(ctx, `SELECT handle FROM oauth_sessions WHERE did=$1`, ownerDID).Scan(&synced))
				assert.Equal(t, want, synced)
			}
		})
	}

	t.Run("overlapping session sync", func(t *testing.T) {
		db := testkit.DB(t)
		ctx, cancel := context.WithTimeout(t.Context(), refreshFinishLimit)
		defer cancel()
		const host = "https://signup.test"
		store := covesoauth.NewPostgresOAuthStore(db, 0).(*covesoauth.PostgresOAuthStore)
		require.NoError(t, store.SaveSession(ctx, oauth.ClientSessionData{AccountDID: ownerDID, SessionID: "active", HostURL: host, AuthServerURL: host, Scopes: []string{"atproto"}}))
		rows, err := store.UpdateHandleByDID(ctx, ownerDID, original)
		require.NoError(t, err)
		require.Equal(t, int64(1), rows)
		_, err = postgres.NewUserRepository(db).Create(ctx, &users.User{DID: ownerDID, Handle: signup, PDSURL: host})
		require.NoError(t, err)

		// Signup committed but its session write starts during the next rename.
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer tx.Rollback()
		var holderPID int
		require.NoError(t, tx.QueryRowContext(ctx, `UPDATE account_identities SET handle=$2, version=nextval('account_identity_versions')
			WHERE did=$1 AND handle=$3 RETURNING pg_backend_pid()`, ownerDID, latest, signup).Scan(&holderPID))
		_, err = tx.ExecContext(ctx, `UPDATE users SET handle=$2 WHERE did=$1`, ownerDID, latest)
		require.NoError(t, err)

		done := make(chan struct{})
		var updated int64
		var updateErr error
		go func() {
			defer close(done)
			updated, updateErr = store.UpdateHandleByDID(ctx, ownerDID, signup)
		}()
		ticker := time.NewTicker(refreshPollInterval)
		defer ticker.Stop()
		for blocked := false; !blocked; {
			select {
			case <-done:
				t.Fatalf("session update returned before owner commit: rows=%d err=%v", updated, updateErr)
			case <-ctx.Done():
				t.Fatal("session update did not block on owner rename")
			case <-ticker.C:
				require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity
					WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, holderPID).Scan(&blocked))
			}
		}
		require.NoError(t, tx.Commit())
		<-done
		require.NoError(t, updateErr)
		assert.Zero(t, updated)
		var synced string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT handle FROM oauth_sessions WHERE did=$1`, ownerDID).Scan(&synced))
		assert.Equal(t, original, synced)
	})
}
