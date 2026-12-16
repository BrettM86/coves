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

// userSearchIndexDefinitions are the six people-search indexes migration 124
// builds, by name.
var userSearchIndexDefinitions = map[string]string{
	"idx_users_handle_first_label_trgm":       `CREATE INDEX idx_users_handle_first_label_trgm ON public.users USING gin (split_part(handle, '.'::text, 1) gin_trgm_ops)`,
	"idx_users_display_name_trgm":             `CREATE INDEX idx_users_display_name_trgm ON public.users USING gin (display_name gin_trgm_ops)`,
	"idx_users_origin_username_trgm":          `CREATE INDEX idx_users_origin_username_trgm ON public.users USING gin (origin_username gin_trgm_ops)`,
	"idx_users_handle_lower_pattern":          `CREATE INDEX idx_users_handle_lower_pattern ON public.users USING btree (lower(handle) text_pattern_ops)`,
	"idx_users_display_name_lower_pattern":    `CREATE INDEX idx_users_display_name_lower_pattern ON public.users USING btree (lower(display_name) text_pattern_ops)`,
	"idx_users_origin_username_lower_pattern": `CREATE INDEX idx_users_origin_username_lower_pattern ON public.users USING btree (lower(origin_username) text_pattern_ops)`,
}

// Migration 124 gives users a trigram GIN index on the handle's first label,
// display_name and origin_username, and a lower(...) text_pattern_ops btree
// index on handle, display_name and origin_username.
func TestUserSearchMigration_Indexes(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)

	assertUserSearchIndexes(t, db, "on a freshly migrated database")
}

// Migration 124 drops a leftover index of one of its names (what an
// interrupted CREATE INDEX CONCURRENTLY leaves) before building its own, and
// its Down removes all six indexes.
func TestUserSearchMigration_ReplacesInvalidLeftoverAndRollsBack(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()

	require.EqualValues(t, 125, testkit.MigrateDownOne(t, db, 125), "125 (community bridged stats) must be rolled back first")
	require.EqualValues(t, 124, testkit.MigrateDownOne(t, db, 124), "rolling back 124 (users search indexes)")
	for name := range userSearchIndexDefinitions {
		require.Falsef(t, indexExists(t, db, name), "124 Down must drop %s", name)
	}

	_, err := db.ExecContext(ctx, `CREATE INDEX idx_users_display_name_trgm ON users (did)`)
	require.NoError(t, err, "pre-creating a leftover index named idx_users_display_name_trgm")
	_, err = db.ExecContext(ctx, `
		UPDATE pg_index SET indisvalid = false
		WHERE indexrelid = 'public.idx_users_display_name_trgm'::regclass
	`)
	require.NoError(t, err, "marking the leftover index invalid")
	var valid bool
	err = db.QueryRowContext(ctx, `
		SELECT indisvalid FROM pg_index WHERE indexrelid = 'public.idx_users_display_name_trgm'::regclass
	`).Scan(&valid)
	require.NoError(t, err, "reading the leftover index's validity")
	require.False(t, valid, "the leftover index must be invalid before 124 runs")

	testkit.MigrateUp(t, db)
	assertUserSearchIndexes(t, db, "after 124 Up over an invalid leftover")

	require.EqualValues(t, 125, testkit.MigrateDownOne(t, db, 125), "125 (community bridged stats) must be rolled back first")
	require.EqualValues(t, 124, testkit.MigrateDownOne(t, db, 124), "rolling back 124 again")
	for name := range userSearchIndexDefinitions {
		assert.Falsef(t, indexExists(t, db, name), "after 124 Down %s must be gone", name)
	}

	testkit.MigrateUp(t, db)
	assertUserSearchIndexes(t, db, "after re-running Up")
}

func assertUserSearchIndexes(t *testing.T, db *sql.DB, stage string) {
	t.Helper()

	assert.Falsef(t, indexExists(t, db, "idx_users_handle_trgm"), "%s: the full-handle trigram index idx_users_handle_trgm must not exist", stage)

	for name, want := range userSearchIndexDefinitions {
		var valid bool
		var definition string
		err := db.QueryRowContext(context.Background(), `
			SELECT i.indisvalid, pg_get_indexdef(i.indexrelid)
			FROM pg_index i
			JOIN pg_class c ON c.oid = i.indexrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = $1
		`, name).Scan(&valid, &definition)
		if !assert.NoErrorf(t, err, "%s: reading %s from pg_index (built by migration 124)", stage, name) {
			continue
		}
		assert.Truef(t, valid, "%s: %s must be valid (indisvalid)", stage, name)
		assert.Equalf(t, want, definition, "%s: %s definition", stage, name)
	}
}
