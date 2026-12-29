//go:build integration

package jetstream

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"
)

type racingBridgeLookup struct {
	independentDocument
	beforeReturn func()
}

func (r racingBridgeLookup) Resolve(ctx context.Context, did string) (*identity.Identity, error) {
	answer, err := r.independentDocument.Resolve(ctx, did)
	r.beforeReturn()
	return answer, err
}

func TestAccountOwnerBridgeAdmission(t *testing.T) {
	for _, scenario := range []string{"native winner", "new lifetime"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			db := testkit.DB(t)
			repo := postgres.NewUserRepository(db)
			fresh := freshBridgeAnswers()
			const did = debouncedUserDID
			// Let the initial bridge screen finish. Commit the competing account
			// during the account writer's subsequent independent verification.
			lookup := racingBridgeLookup{fresh, func() {
				_, err := repo.Create(ctx, &users.User{DID: did, Handle: "winner.native.test", PDSURL: untrustedPDS, IndexSource: users.IndexSourceAuthorHydration})
				require.NoError(t, err)
				if scenario == "new lifetime" {
					require.NoError(t, repo.Delete(ctx, did))
					native := freshBridgeAnswers()
					native.document.DeclaredHandle, native.document.PDSURL = "reborn.native.test", untrustedPDS
					native.identities[did].Handle, native.identities[did].PDSURL = native.document.DeclaredHandle, untrustedPDS
					login := users.NewUserService(repo, native, "", nil, "", users.WithUncachedIdentityResolver(native))
					require.NoError(t, login.IndexAuthenticatedUser(ctx, did, native.document.DeclaredHandle, untrustedPDS))
				}
			}}
			service := users.NewUserService(repo, fresh, "", nil, "", users.WithUncachedIdentityResolver(lookup))
			consumer := NewUserEventConsumer(service, fresh, WithUserUncachedIdentityResolver(fresh), WithUserBridgeTrust(NewBridgeTrust([]string{trustedBridgePDS})))
			err := consumer.HandleEvent(ctx, originProfileEvent("create"))
			if scenario == "native winner" {
				assert.Error(t, err, "stale discovery must require fresh admission")
			}
			got, err := repo.GetByDID(ctx, did)
			require.NoError(t, err)
			assert.Empty(t, got.Origin)
			assert.Empty(t, got.DisplayName)
			assert.Equal(t, untrustedPDS, got.PDSURL)
			if scenario == "native winner" {
				assert.Equal(t, users.IndexSourceAuthorHydration, got.IndexSource)
				assert.Equal(t, "winner.native.test", got.Handle)
			} else {
				assert.Equal(t, "reborn.native.test", got.Handle)
			}
		})
	}
}

// A move can invalidate verification while ingestion waits to write. Neither
// ranking nor the age exemption may use the former proof after that commit.
func TestAccountOwnerIngestion(t *testing.T) {
	for _, collection := range []string{PostV2Collection, CommentCollection} {
		for _, operation := range []string{"create", "update"} {
			t.Run(collection+"/"+operation, func(t *testing.T) {
				f := newClsAuthorAgeFixture(t, clsAgeBridged, true)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				const key, cid = "overlap", "bafyoverlap"
				did, uri, consume := accAuthor, accPostURI(key), f.consumer.HandleEvent
				record := clsRecord("Ferry", "Departure")
				if collection == CommentCollection {
					root := f.commit(t, "create", "root", "bafyroot", clsRecord("Pier", "Arrival"))
					record = clsCommentRecord("Departure", root, "bafyroot")
					did, uri, consume = clsCommenter, clsCommentURI(key), f.comments.HandleEvent
				}
				_, err := f.db.ExecContext(ctx, `INSERT INTO account_identities(did,handle,pds_url,paired) SELECT did,handle,pds_url,true FROM users WHERE did=$1 ON CONFLICT(did) DO UPDATE SET paired=true`, did)
				require.NoError(t, err)
				wantUp, wantDown := 0, 0
				if operation == "update" {
					wantUp, wantDown = 7, 2
					record["bridgedStats"] = bridgedStatsRecord(wantUp, wantDown, asOfEarly)
					f.timeUS += 1000000
					require.NoError(t, consume(ctx, revCommitEvent(did, collection, "create", key, testkit.TID(), "bafyoriginal", f.timeUS, clsCreatedAt(record, clsAgeOld))))
					record["content"] = "Revised departure"
				}
				record["bridgedStats"] = bridgedStatsRecord(19, 1, asOfLate)
				event := revCommitEvent(did, collection, operation, key, testkit.TID(), cid, f.timeUS+1000000, clsCreatedAt(record, clsAgeOld))
				tx, err := f.db.BeginTx(ctx, nil)
				require.NoError(t, err)
				defer tx.Rollback()
				require.NoError(t, lockBanSubjectTx(ctx, tx, did))
				var pid int
				require.NoError(t, tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
				done := make(chan error, 1)
				go func() { done <- consume(ctx, event) }()
				testkit.WaitFor(t, 5*time.Second, func() (bool, error) {
					var waiting bool
					err := f.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting)
					return waiting, err
				}, testkit.WithDescription("ingestion waiting behind account change"))
				var paired bool
				require.NoError(t, tx.QueryRowContext(ctx, `UPDATE account_identities SET paired=false,version=DEFAULT WHERE did=$1 AND paired RETURNING paired`, did).Scan(&paired))
				require.NoError(t, tx.Commit())
				require.NoError(t, <-done)
				var up, down int
				require.NoError(t, f.db.QueryRowContext(ctx, `SELECT bridged_upvote_count,bridged_downvote_count FROM posts WHERE uri=$1 UNION ALL SELECT bridged_upvote_count,bridged_downvote_count FROM comments WHERE uri=$1`, uri).Scan(&up, &down))
				assert.Equal(t, wantUp, up)
				assert.Equal(t, wantDown, down)
				assert.Equal(t, "queued", f.jobStatus(t, uri, cid))
			})
		}
	}
}
