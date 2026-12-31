//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"Coves/internal/atproto/oauth"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Account erasure queues cleanup of each saves enrollment the account held,
// one per origin at its current generation, before it erases the local saves
// rows. An account that never enrolled, and every other account, queue nothing.
func TestWithdrawalAccountDeletionQueuesEnrollmentCleanup(t *testing.T) {
	type queued struct {
		Owner, Origin string
		Generation    int64
	}
	const erased, kept = "did:plc:withdrawalErasedOwner00000", "did:plc:withdrawalKeptOwner000000"
	cases := []struct {
		name    string
		origins map[string]int64
		want    []queued
	}{
		{
			"enrolled on two origins",
			map[string]int64{"https://coves.test": 3, "https://other.test": 1},
			[]queued{{erased, "https://coves.test", 3}, {erased, "https://other.test", 1}},
		},
		{"never enrolled", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := testkit.DB(t)
			repo := postgres.NewUserRepository(db)
			_, err := repo.Create(ctx, &users.User{DID: erased, Handle: "withdrawal-erased.test", PDSURL: "https://test.pds"})
			require.NoError(t, err)
			seed := func(owner, origin string, generation int64) {
				for _, statement := range []struct {
					query string
					args  []any
				}{
					{`INSERT INTO saves_enrollment_fences (owner_did, origin, generation) VALUES ($1, $2, $3)`, []any{owner, origin, generation}},
					{
						`INSERT INTO saves_authorizations (state, phase, owner_did, session_id, origin, purpose, consent_version,
						generation, session_epoch, action, consented_at, expires_at, grant_session_id)
						VALUES ('active-' || $1 || $2, 'active', $1, 'web', $2, 'saves', 'v1', $3, 1, '', NOW(), NOW(), 'grant-' || $1 || $2)`,
						[]any{owner, origin, generation},
					},
					{`INSERT INTO saves_grant_sessions (did, session_id, sealed_session) VALUES ($1, 'grant-' || $1 || $2, '\x01')`, []any{owner, origin}},
				} {
					_, err := db.ExecContext(ctx, statement.query, statement.args...)
					require.NoError(t, err, statement.query)
				}
			}
			for origin, generation := range tc.origins {
				seed(erased, origin, generation)
			}
			seed(kept, "https://coves.test", 2)

			require.NoError(t, repo.Delete(ctx, erased))

			store := oauth.NewPostgresSavesAuthorizationStore(db, nil)
			pending, err := store.PendingSavesErasures(ctx)
			require.NoError(t, err)
			var got []queued
			for _, erasure := range pending {
				got = append(got, queued{erasure.OwnerDID, erasure.Origin, erasure.Generation})
			}
			assert.ElementsMatch(t, tc.want, got, "erasure queues exactly the erased account's enrollments")
			records, err := store.ListSavesAuthorizations(ctx, syntax.DID(erased))
			require.NoError(t, err)
			assert.Empty(t, records, "the local saves rows are erased")
			records, err = store.ListSavesAuthorizations(ctx, syntax.DID(kept))
			require.NoError(t, err)
			assert.Len(t, records, 1, "another account keeps its enrollment")
		})
	}
}
