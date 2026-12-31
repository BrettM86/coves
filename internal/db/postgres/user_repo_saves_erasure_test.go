//go:build integration

package postgres

import (
	"context"
	"testing"

	"Coves/internal/core/users"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Account erasure removes the private saves rows: authorizations, grant
// sessions, pending requests (including one whose authorization was never
// written) and fences. Another account's rows stay.
func TestUserRepo_Delete_RemovesSavesAuthorizations(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()
	const erased, kept = "did:plc:savesErasedOwner000000000", "did:plc:savesKeptOwner00000000000"
	repo := NewUserRepository(db)
	_, err := repo.Create(ctx, &users.User{DID: erased, Handle: "saves-erased.test", PDSURL: "https://test.pds"})
	require.NoError(t, err)

	for _, owner := range []string{erased, kept} {
		for _, statement := range []string{
			`INSERT INTO saves_enrollment_fences (owner_did, origin) VALUES ($1, 'https://coves.test')`,
			`INSERT INTO saves_session_fences (owner_did, origin, session_id) VALUES ($1, 'https://coves.test', 'web')`,
			`INSERT INTO saves_authorizations (state, phase, owner_did, session_id, origin, purpose, consent_version,
				generation, session_epoch, action, consented_at, expires_at, grant_session_id)
				VALUES ('active-' || $1, 'active', $1, 'web', 'https://coves.test', 'saves', 'v1', 1, 1, 'saved', NOW(), NOW(), 'grant-' || $1)`,
			`INSERT INTO saves_authorizations (state, phase, owner_did, session_id, origin, purpose, consent_version,
				generation, session_epoch, action, consented_at, expires_at)
				VALUES ('pending-' || $1, 'pending', $1, 'web', 'https://coves.test', 'saves', 'v1', 1, 1, 'saved', NOW(), NOW())`,
			`INSERT INTO saves_grant_sessions (did, session_id, sealed_session) VALUES ($1, 'grant-' || $1, '\x01')`,
			`INSERT INTO saves_auth_requests (state, did, sealed_request) VALUES ('pending-' || $1, NULL, '\x01')`,
			`INSERT INTO saves_auth_requests (state, did, sealed_request) VALUES ('orphan-' || $1, $1, '\x01')`,
		} {
			_, err := db.ExecContext(ctx, statement, owner)
			require.NoError(t, err, statement)
		}
	}

	require.NoError(t, repo.Delete(ctx, erased))

	counts := func(owner string) map[string]int {
		result := map[string]int{}
		for table, query := range map[string]string{
			"saves_enrollment_fences": `SELECT count(*) FROM saves_enrollment_fences WHERE owner_did = $1`,
			"saves_session_fences":    `SELECT count(*) FROM saves_session_fences WHERE owner_did = $1`,
			"saves_authorizations":    `SELECT count(*) FROM saves_authorizations WHERE owner_did = $1`,
			"saves_grant_sessions":    `SELECT count(*) FROM saves_grant_sessions WHERE did = $1`,
			"saves_auth_requests":     `SELECT count(*) FROM saves_auth_requests WHERE state IN ('pending-' || $1, 'orphan-' || $1)`,
		} {
			var count int
			require.NoError(t, db.QueryRowContext(ctx, query, owner).Scan(&count))
			result[table] = count
		}
		return result
	}
	assert.Equal(t, map[string]int{
		"saves_enrollment_fences": 0, "saves_session_fences": 0, "saves_authorizations": 0,
		"saves_grant_sessions": 0, "saves_auth_requests": 0,
	}, counts(erased), "erasure leaves no saves credentials, requests or records")
	assert.Equal(t, map[string]int{
		"saves_enrollment_fences": 1, "saves_session_fences": 1, "saves_authorizations": 2,
		"saves_grant_sessions": 1, "saves_auth_requests": 2,
	}, counts(kept), "another account's saves rows are untouched")
}
