//go:build integration

package oauth

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/atproto/spaces"
	"Coves/tests/testkit"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"
)

func TestBrokerReplyFence(t *testing.T) {
	for _, change := range []string{"membership", "scope", "verification expires", "stalled write"} {
		t.Run(change, func(t *testing.T) {
			db := testkit.DB(t)
			f := newSavesFixture(t)
			installSavesCycleProvider(t, f)
			in := newSavesCycleInstance(t, f, db)
			key, err := atcrypto.GeneratePrivateKeyP256()
			require.NoError(t, err)
			require.NoError(t, in.Client.ClientApp.Config.SetClientSecret(key, "test-key"))
			grant := in.grant(t, in.session(t, savesOwnerDID, "web"))
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			work := discoveryDue(t, in)[0]
			require.NoError(t, in.Handler.RecordSavesSpace(ctx, work, discoverySpaceURI))
			var lock *sql.Tx
			if change == "verification expires" {
				_, err = db.ExecContext(ctx, `UPDATE saves_authorizations SET checked_at=clock_timestamp()-interval '1 hour'+interval '1 second' WHERE grant_session_id=$1`, grant)
				require.NoError(t, err)
				lock, err = db.BeginTx(ctx, nil)
				require.NoError(t, err)
				defer func() { _ = lock.Rollback() }()
				_, err = lock.ExecContext(ctx, `SELECT FROM saves_grant_sessions WHERE session_id=$1 FOR UPDATE`, grant)
				require.NoError(t, err)
			}
			held, finishing, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			defer close(release)
			done := make(chan error, 1)
			go func() {
				done <- in.Handler.AuthorizeSavesSpace(ctx, discoverySpaceURI, nil, func(context.Context, string, syntax.DID, SavesResourceRequest) (string, error) {
					switch change {
					case "membership":
						if _, err := db.ExecContext(ctx, `DELETE FROM saves_catalogue`); err != nil {
							t.Error(err)
						}
					case "scope":
						data, err := in.Private.GetSession(ctx, withdrawalOwner, grant)
						if err != nil {
							t.Error(err)
							return "", err
						}
						data.Scopes = []string{"atproto"}
						if err := in.Private.SaveSession(ctx, *data); err != nil {
							t.Error(err)
						}
					}
					return "proof", nil
				}, func(spaces.Proof) error {
					if change != "stalled write" {
						t.Error("obsolete proof sent")
						return nil
					}
					close(held)
					<-ctx.Done()
					close(finishing)
					<-release
					return ctx.Err()
				})
			}()
			if lock != nil {
				var blocked bool
				require.Eventually(t, func() bool {
					var waiting, expired bool
					err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid))>0),
						checked_at+interval '1 hour'<=clock_timestamp() FROM saves_authorizations WHERE grant_session_id=$1`, grant).Scan(&waiting, &expired)
					blocked = blocked || (waiting && !expired)
					return err == nil && blocked && expired
				}, 3*time.Second, 10*time.Millisecond, "session lock must span verification expiry")
				require.NoError(t, lock.Rollback())
			}
			if change != "stalled write" {
				require.Error(t, <-done)
				return
			}
			select {
			case <-held:
			case err := <-done:
				t.Fatalf("no synchronous writer: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			withdrawn := make(chan error, 1)
			go func() {
				withdrawn <- in.Private.DisconnectSavesEnrollment(t.Context(), work.OwnerDID, work.Origin, work.Incarnation, work.Generation)
			}()
			cancel()
			<-finishing
			require.Eventually(t, func() bool {
				var waiting bool
				return db.QueryRow(`SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid))>0)`).Scan(&waiting) == nil && waiting
			}, 3*time.Second, 10*time.Millisecond, "withdrawal must still wait until the writer actually stops")
			release <- struct{}{}
			select {
			case err := <-done:
				require.Error(t, err)
			case <-time.After(time.Second):
				t.Fatal("writer did not stop")
			}
			select {
			case err := <-withdrawn:
				require.NoError(t, err)
			case <-time.After(time.Second):
				t.Fatal("withdrawal stayed blocked")
			}
			require.Empty(t, discoveryCatalogue(t, in))
		})
	}
}
