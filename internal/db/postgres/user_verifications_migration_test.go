//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tableExists reports whether public.<name> exists.
func tableExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT to_regclass('public.' || $1) IS NOT NULL`, name).Scan(&exists))
	return exists
}

// requirePQCode fails unless err is a Postgres error with the given SQLSTATE.
func requirePQCode(t *testing.T, err error, code string, msgAndArgs ...any) {
	t.Helper()
	require.Error(t, err, msgAndArgs...)
	var pqErr *pq.Error
	require.True(t, errors.As(err, &pqErr), "want a Postgres error, got %v", err)
	assert.Equal(t, code, string(pqErr.Code), msgAndArgs...)
}

// B7: migration 114 creates user_verifications and email_verification_codes,
// its Down drops both, and MigrateUp brings them back.
func TestMigration114UserVerifications(t *testing.T) {
	db := testkit.DB(t)

	assert.True(t, tableExists(t, db, "user_verifications"), "migration 114 must create user_verifications")
	assert.True(t, tableExists(t, db, "email_verification_codes"), "migration 114 must create email_verification_codes")

	require.EqualValues(t, 125, testkit.MigrateDownOne(t, db, 125), "125 (community bridged stats) must be rolled back first")

	require.EqualValues(t, 124, testkit.MigrateDownOne(t, db, 124), "124 (users search indexes) must be rolled back first")

	require.EqualValues(t, 123, testkit.MigrateDownOne(t, db, 123), "123 (comments search_vector index) must be rolled back first")

	require.EqualValues(t, 122, testkit.MigrateDownOne(t, db, 122), "122 (comments search_vector) must be rolled back first")

	require.EqualValues(t, 121, testkit.MigrateDownOne(t, db, 121), "121 (communities unhosted_at) must be rolled back first")
	require.EqualValues(t, 120, testkit.MigrateDownOne(t, db, 120), "120 (community hosting records) must be rolled back first")
	require.EqualValues(t, 119, testkit.MigrateDownOne(t, db, 119), "119 (community label appeals) must be rolled back first")
	require.EqualValues(t, 118, testkit.MigrateDownOne(t, db, 118), "118 (community content label records) must be rolled back first")
	require.EqualValues(t, 117, testkit.MigrateDownOne(t, db, 117), "117 (comment removal notification facts) must be rolled back first")
	require.EqualValues(t, 116, testkit.MigrateDownOne(t, db, 116), "116 (moderation outcome notifications) must be rolled back first")
	require.EqualValues(t, 115, testkit.MigrateDownOne(t, db, 115), "115 (mobile OAuth codes) must be rolled back first")

	require.EqualValues(t, 114, testkit.MigrateDownOne(t, db, 114), "the rollback must undo migration 114")
	assert.False(t, tableExists(t, db, "user_verifications"), "Down of 114 must drop user_verifications")
	assert.False(t, tableExists(t, db, "email_verification_codes"), "Down of 114 must drop email_verification_codes")

	testkit.MigrateUp(t, db)
	assert.True(t, tableExists(t, db, "user_verifications"), "MigrateUp must recreate user_verifications")
	assert.True(t, tableExists(t, db, "email_verification_codes"), "MigrateUp must recreate email_verification_codes")
}

// B7: user_verifications accepts only the email method and one row per
// (did, method).
func TestMigration114UserVerificationsConstraints(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()

	const did = "did:plc:userverificationsconstraints"
	const insert = `INSERT INTO user_verifications (did, method, verified_at) VALUES ($1, $2, '2026-12-01T10:00:00Z')`

	_, err := db.ExecContext(ctx, insert, did, "phone")
	requirePQCode(t, err, "23514", "method 'phone' must violate the method check")

	_, err = db.ExecContext(ctx, insert, did, "email")
	require.NoError(t, err, "the first (did, 'email') row must insert")

	_, err = db.ExecContext(ctx, insert, did, "email")
	requirePQCode(t, err, "23505", "a second (did, 'email') row must violate the primary key")
}
