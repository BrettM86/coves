//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// signupEmailTicketsColumns lists signup_email_tickets' columns as
// "name nullable" pairs in column order.
func signupEmailTicketsColumns(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `
		SELECT column_name || ' ' || is_nullable
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'signup_email_tickets'
		ORDER BY column_name`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var column string
		require.NoError(t, rows.Scan(&column))
		out = append(out, column)
	}
	require.NoError(t, rows.Err())
	return out
}

// otherTablesColumns snapshots every public table's columns except
// signup_email_tickets, so a rollback that touches anything else shows up.
func otherTablesColumns(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `
		SELECT table_name || '.' || column_name || ' ' || data_type || ' ' || is_nullable || ' ' || coalesce(column_default, '')
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name <> 'signup_email_tickets'
		ORDER BY table_name, column_name`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var column string
		require.NoError(t, rows.Scan(&column))
		out = append(out, column)
	}
	require.NoError(t, rows.Err())
	return out
}

// B5: migration 113 creates signup_email_tickets, its Down drops only that
// table, and MigrateUp brings it back.
func TestMigration113SignupEmailTickets(t *testing.T) {
	db := testkit.DB(t)
	ctx := context.Background()

	wantColumns := []string{
		"code_hash YES",
		"created_at NO",
		"email_hash NO",
		"expires_at NO",
		"ticket_hash NO",
		"used_at YES",
		"wrong_attempts NO",
	}
	require.Equal(t, wantColumns, signupEmailTicketsColumns(t, db), "signup_email_tickets columns at migration 113")

	var primaryKey []string
	pkRows, err := db.QueryContext(ctx, `
		SELECT a.attname::text
		FROM pg_index i
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
		WHERE i.indrelid = to_regclass('public.signup_email_tickets') AND i.indisprimary`)
	require.NoError(t, err)
	for pkRows.Next() {
		var column string
		require.NoError(t, pkRows.Scan(&column))
		primaryKey = append(primaryKey, column)
	}
	require.NoError(t, pkRows.Err())
	require.NoError(t, pkRows.Close())
	assert.Equal(t, []string{"ticket_hash"}, primaryKey, "signup_email_tickets primary key")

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

	require.EqualValues(t, 114, testkit.MigrateDownOne(t, db, 114), "114 (user verifications) must be rolled back first")
	before := otherTablesColumns(t, db)

	require.EqualValues(t, 113, testkit.MigrateDownOne(t, db, 113), "the rollback must undo migration 113")
	assert.Empty(t, signupEmailTicketsColumns(t, db), "Down of 113 must drop signup_email_tickets")
	assert.Equal(t, before, otherTablesColumns(t, db), "Down of 113 must not change any other table's columns")

	testkit.MigrateUp(t, db)
	assert.Equal(t, wantColumns, signupEmailTicketsColumns(t, db), "MigrateUp must recreate signup_email_tickets")
}
