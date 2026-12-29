//go:build integration

package main

import (
	"context"
	"database/sql"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"
)

const (
	profileURI     = "at://" + profileDID + "/social.coves.actor.profile/self"
	secondResponse = `{"value":{"displayName":"Second"}}`
)

type initialization struct {
	db   *sql.DB
	repo users.UserRepository
}

func newInitialization(t *testing.T) initialization {
	t.Helper()
	db := testkit.DB(t)
	f := initialization{db, postgres.NewUserRepository(db)}
	f.create(t)
	return f
}

func (f initialization) create(t *testing.T) {
	t.Helper()
	_, err := f.repo.Create(t.Context(), &users.User{DID: profileDID, Handle: profileHandle, PDSURL: profilePDS})
	require.NoError(t, err)
}

func (f initialization) run(ctx context.Context, endpoint, response string) *backfillStats {
	stats := &backfillStats{}
	client := &http.Client{Transport: profileTransport(func(*http.Request) string { return response })}
	processUser(ctx, client, f.repo, bareUser{did: profileDID, pdsURL: endpoint}, false, stats)
	return stats
}

type appliedProfile struct {
	name, bio, avatar, banner, origin, rev string
	activeBlobs                            int
}

var fetched = appliedProfile{name: "Fetched", bio: "Bio", avatar: profileAvatar, banner: profileBanner, activeBlobs: 2}

func (f initialization) check(t *testing.T, want appliedProfile) {
	t.Helper()
	var got appliedProfile
	var wrongBlobs int
	require.NoError(t, f.db.QueryRowContext(t.Context(), `SELECT COALESCE(display_name,''), COALESCE(description,''),
		COALESCE(avatar_cid,''), COALESCE(banner_cid,''), concat(origin,origin_username,origin_url,origin_software),
		COALESCE((SELECT rev FROM jetstream_record_revs WHERE record_uri=$2),''),
		(SELECT count(*) FROM blob_references WHERE owner_did=$1 AND active),
		(SELECT count(*) FROM blob_references WHERE owner_did=$1 AND active AND
		 (subject_uri<>$2 OR (kind,blob_cid) NOT IN (('avatar',$3),('banner',$4))))
		FROM users WHERE did=$1`, profileDID, profileURI, profileAvatar, profileBanner).Scan(
		&got.name, &got.bio, &got.avatar, &got.banner, &got.origin, &got.rev, &got.activeBlobs, &wrongBlobs))
	assert.Equal(t, want, got)
	assert.Zero(t, wrongBlobs)
}

func TestProfileInitializationLegacy(t *testing.T) {
	for _, tc := range []struct {
		name          string
		field, origin any
		want          appliedProfile
	}{
		{"untouched", nil, nil, fetched},
		{"legacy name", "Original", nil, appliedProfile{name: "Original"}},
		{"legacy origin", nil, "original.test", appliedProfile{origin: "original.test"}},
		{"cleared", "", "", appliedProfile{}},
		{"gate only", nil, nil, appliedProfile{rev: "3l22222222225"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := testkit.DB(t)
			testkit.MigrateDownTo(t, db, 127)
			_, err := db.ExecContext(ctx, `INSERT INTO account_identities(did,handle,pds_url) VALUES($1,$2,$3)`, profileDID, profileHandle, profilePDS)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, `INSERT INTO users(did,handle,pds_url,display_name,origin) VALUES($1,$2,$3,$4,$5)`, profileDID, profileHandle, profilePDS, tc.field, tc.origin)
			require.NoError(t, err)
			if tc.want.rev != "" {
				_, err = db.ExecContext(ctx, `INSERT INTO jetstream_record_revs(record_uri,rev) VALUES($1,$2)`, profileURI, tc.want.rev)
				require.NoError(t, err)
			}
			testkit.MigrateUp(t, db)
			f := initialization{db, postgres.NewUserRepository(db)}
			f.run(ctx, profilePDS, profileResponse)
			f.check(t, tc.want)
			f.run(ctx, profilePDS, secondResponse)
			f.check(t, tc.want)
		})
	}
}

func TestProfileInitializationApplication(t *testing.T) {
	for _, scenario := range []string{"handle only", "record seen only", "empty edit", "empty fetch"} {
		t.Run(scenario, func(t *testing.T) {
			f := newInitialization(t)
			ctx := t.Context()
			want := fetched
			var err error
			switch scenario {
			case "handle only":
				_, err = f.repo.UpdateHandle(ctx, profileDID, "renamed.example.test")
			case "record seen only":
				seen := time.Unix(1700000000, 0)
				_, err = f.repo.UpdateProfile(ctx, profileDID, users.UpdateProfileInput{CovesProfileRecordSeenAt: &seen})
			case "empty edit":
				empty := ""
				_, err = f.repo.UpdateProfile(ctx, profileDID, users.UpdateProfileInput{DisplayName: &empty})
				want = appliedProfile{}
			case "empty fetch":
				stats := f.run(ctx, profilePDS, `{"value":{"displayName":""}}`)
				require.Equal(t, int64(1), stats.updated.Load())
				want = appliedProfile{}
			}
			require.NoError(t, err)
			if scenario == "empty edit" || scenario == "empty fetch" {
				// Remove legacy field evidence so only durable application
				// state distinguishes these users from the untouched controls.
				_, err = f.db.ExecContext(ctx, `UPDATE users SET display_name=NULL WHERE did=$1`, profileDID)
				require.NoError(t, err)
			}
			f.run(ctx, profilePDS, profileResponse)
			f.check(t, want)
			f.run(ctx, profilePDS, secondResponse)
			f.check(t, want)
		})
	}
}

func TestProfileInitializationRollback(t *testing.T) {
	f := newInitialization(t)
	ctx := t.Context()
	_, err := f.db.ExecContext(ctx, `ALTER TABLE blob_references ADD CONSTRAINT reject_profile CHECK(kind <> 'banner')`)
	require.NoError(t, err)
	stats := f.run(ctx, profilePDS, profileResponse)
	require.Equal(t, int64(1), stats.failed.Load())
	f.check(t, appliedProfile{})
	_, err = f.db.ExecContext(ctx, `ALTER TABLE blob_references DROP CONSTRAINT reject_profile`)
	require.NoError(t, err)
	f.run(ctx, profilePDS, profileResponse)
	f.check(t, fetched)
	f.run(ctx, profilePDS, secondResponse)
	f.check(t, fetched)
}

// A plain read can see the old empty row while this edit is uncommitted.
// The final persistence decision must observe the winner after the wait.
func TestProfileInitializationContendedCommit(t *testing.T) {
	f := newInitialization(t)
	ctx := t.Context()
	tx, err := f.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var pid int
	require.NoError(t, tx.QueryRowContext(ctx, `UPDATE users SET display_name='Winner' WHERE did=$1 RETURNING pg_backend_pid()`, profileDID).Scan(&pid))
	done := make(chan *backfillStats, 1)
	go func() { done <- f.run(ctx, profilePDS, profileResponse) }()
	profileWaiter(t, tx, pid)
	require.NoError(t, tx.Commit())
	stats := <-done
	assert.Zero(t, stats.updated.Load())
	f.check(t, appliedProfile{name: "Winner"})
}

// Poll from the lock holder: the two writers need both remaining pool slots.
func profileWaiter(t *testing.T, tx *sql.Tx, pid int) int {
	t.Helper()
	var waiter int
	testkit.WaitFor(t, 5*time.Second, func() (bool, error) {
		err := tx.QueryRowContext(t.Context(), `SELECT COALESCE(min(pid),0) FROM pg_locks WHERE NOT granted AND $1=ANY(pg_blocking_pids(pid))`, pid).Scan(&waiter)
		return waiter != 0, err
	}, testkit.WithDescription("writer blocked by backend %d", pid))
	return waiter
}

// Hold initialization after the user write but before the blob effects.
// Only let it commit once the competing transaction is queued behind it.
func (f initialization) finishFirst(t *testing.T, change func() error) {
	t.Helper()
	ctx := t.Context()
	tx, err := f.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `LOCK TABLE blob_references IN SHARE MODE`)
	require.NoError(t, err)
	var pid int
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
	done := make(chan *backfillStats, 1)
	go func() { done <- f.run(ctx, profilePDS, profileResponse) }()
	writer := profileWaiter(t, tx, pid)
	changed := make(chan error, 1)
	go func() { changed <- change() }()
	profileWaiter(t, tx, writer)
	require.NoError(t, tx.Commit())
	require.Equal(t, int64(1), (<-done).updated.Load())
	require.NoError(t, <-changed)
}

// Pause the selected source, not a database call. The detached worker's
// timeout context is canceled when its fetch-and-store scope exits.
func (f initialization) pause(t *testing.T, background bool, body string) func() *backfillStats {
	t.Helper()
	ctx := t.Context()
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	client := &http.Client{Transport: profileTransport(func(r *http.Request) string {
		started <- r.Context()
		select {
		case <-release:
		case <-ctx.Done():
		}
		return body
	})}
	done := make(chan struct{})
	var stats *backfillStats
	if background {
		service := users.NewUserService(f.repo, nil, profilePDS, nil, "", users.WithProfileBackfill(client))
		require.NoError(t, service.IndexUser(ctx, profileDID, profileHandle, profilePDS))
	} else {
		stats = &backfillStats{}
		go func() {
			defer close(done)
			processUser(ctx, client, f.repo, bareUser{did: profileDID, pdsURL: profilePDS}, false, stats)
		}()
	}
	var finished <-chan struct{} = done
	select {
	case request := <-started:
		if background {
			finished = request.Done()
		}
	case <-time.After(5 * time.Second):
		t.Fatal("initializer did not reach getRecord")
	}
	return func() *backfillStats {
		close(release)
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("initializer did not finish")
		}
		return stats
	}
}

func TestProfileInitializationErasedDuringFetch(t *testing.T) {
	f := newInitialization(t)
	finish := f.pause(t, false, profileResponse)
	require.NoError(t, f.repo.Delete(t.Context(), profileDID))
	stats := finish()
	assert.Zero(t, stats.failed.Load())
	assert.Zero(t, stats.updated.Load())
	var restored, activeBlobs bool
	require.NoError(t, f.db.QueryRowContext(t.Context(), `SELECT
		EXISTS(SELECT FROM users WHERE did=$1),
		EXISTS(SELECT FROM blob_references WHERE owner_did=$1 AND active)`, profileDID).Scan(&restored, &activeBlobs))
	assert.False(t, restored)
	assert.False(t, activeBlobs)
}

func TestProfileInitializationCallers(t *testing.T) {
	for _, first := range []string{"command", "background"} {
		t.Run(first, func(t *testing.T) {
			db := testkit.DB(t)
			f := initialization{db, postgres.NewUserRepository(db)}
			background := f.pause(t, true, profileResponse)
			command := f.pause(t, false, secondResponse)
			winner, loser, want := background, command, fetched
			if first == "command" {
				winner, loser, want = command, background, appliedProfile{name: "Second"}
			}
			winner()
			f.check(t, want)
			loser()
			f.check(t, want)
			f.run(t.Context(), profilePDS, `{"value":{"displayName":"Replay"}}`)
			f.check(t, want)
		})
	}
}

func TestProfileInitializationInterveningWrite(t *testing.T) {
	for _, change := range []string{"edit", "delete", "move", "same URL", "lifetime only", "erase and reinstate", "background delete"} {
		t.Run(change, func(t *testing.T) {
			for _, first := range []bool{false, true} {
				ctx := t.Context()
				f := newInitialization(t)
				want := appliedProfile{}
				if first {
					want = fetched
				}
				endpoint := profilePDS
				empty := ""
				var write func() error
				switch change {
				case "edit", "delete", "background delete":
					name := ""
					if change == "edit" {
						name = "Edited"
					}
					write = func() error {
						_, err := f.repo.UpdateProfile(ctx, profileDID, users.UpdateProfileInput{DisplayName: &name, Description: &empty, AvatarCID: &empty, BannerCID: &empty, Origin: &empty, OriginUsername: &empty, OriginURL: &empty, OriginSoftware: &empty})
						return err
					}
					want = appliedProfile{name: name}
				case "move", "same URL":
					if change == "move" {
						endpoint = otherPDS
					}
					write = func() error {
						_, err := f.repo.UpdateVerifiedIdentity(ctx, profileDID, profileHandle, endpoint)
						return err
					}
				case "lifetime only", "erase and reinstate":
					write = func() error {
						if change == "erase and reinstate" {
							return f.repo.Delete(ctx, profileDID)
						}
						if !first {
							// Real reinstatement also advances the identity version.
							store := f.repo.(interface {
								AccountSnapshot(context.Context, string) (users.AccountSnapshot, error)
							})
							before, err := store.AccountSnapshot(ctx, profileDID)
							require.NoError(t, err)
							_, err = f.db.ExecContext(ctx, `INSERT INTO account_reinstatements(did) VALUES($1)`, profileDID)
							require.NoError(t, err)
							after, err := store.AccountSnapshot(ctx, profileDID)
							require.NoError(t, err)
							require.Equal(t, before.Version, after.Version)
							require.Greater(t, after.Lifetime, before.Lifetime)
							return nil
						}
						// In reverse order the writer must queue on initialization's locks.
						_, err := f.db.ExecContext(ctx, `INSERT INTO deleted_accounts(did) VALUES($1)`, profileDID)
						if err != nil {
							return err
						}
						_, err = f.repo.(users.ErasureMarkerStore).ReinstateAccount(ctx, profileDID)
						return err
					}
				}
				var finish func() *backfillStats
				if first {
					f.finishFirst(t, write)
				} else {
					finish = f.pause(t, change == "background delete", profileResponse)
					require.NoError(t, write())
				}
				if change == "erase and reinstate" {
					cleared, clearErr := f.repo.(users.ErasureMarkerStore).ReinstateAccount(ctx, profileDID)
					require.NoError(t, clearErr)
					require.True(t, cleared)
					f.create(t)
					want = appliedProfile{}
				}
				if !first {
					finish()
				}
				f.check(t, want)
				// A discarded attempt must not consume the new owner's chance
				// to initialize. A clear, in contrast, is already applied.
				if want == (appliedProfile{}) && change != "delete" && change != "background delete" {
					want.name = "Second"
				}
				f.run(ctx, endpoint, secondResponse)
				f.check(t, want)
			}
		})
	}
}
