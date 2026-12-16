//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const commentSearchIndexDefinition = `CREATE INDEX idx_comments_search_vector ON public.comments USING gin (search_vector) WHERE (deleted_at IS NULL)`

// Migrations 122 and 123 give comments a stored generated search vector over
// the first 100,000 characters of content and a partial GIN index over it.
func TestCommentSearchMigration_StoredVectorAndIndex(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()

	world := seedCommentSearchWorld(t, db, "mig")

	const content = "The quick brown foxes were jumping over sleeping dogs"
	uri := world.addComment(t, db, "csmigplain", content, commentSearchBase, 0)

	var equal bool
	err := db.QueryRowContext(ctx, `
		SELECT search_vector = to_tsvector('english', left($2::text, 100000))
		FROM comments WHERE uri = $1
	`, uri, content).Scan(&equal)
	require.NoError(t, err, "reading comments.search_vector (added by migration 122)")
	assert.True(t, equal, "search_vector must equal to_tsvector('english', left(content, 100000)) for a row inserted after the migration")

	var generated, typeName string
	err = db.QueryRowContext(ctx, `
		SELECT attgenerated::text, format_type(atttypid, atttypmod)
		FROM pg_attribute
		WHERE attrelid = 'public.comments'::regclass AND attname = 'search_vector' AND NOT attisdropped
	`).Scan(&generated, &typeName)
	require.NoError(t, err, "reading the comments.search_vector column from pg_attribute")
	assert.Equal(t, "s", generated, "comments.search_vector must be a STORED generated column")
	assert.Equal(t, "tsvector", typeName, "comments.search_vector must be a tsvector")

	const (
		earlyMarker = "earlymarkerzq"
		lateMarker  = "zebracutoff"
	)
	var prefix strings.Builder
	prefix.WriteString(earlyMarker)
	prefix.WriteByte(' ')
	for prefix.Len() < 100_000 {
		prefix.WriteString("lorem ")
	}
	oversized := prefix.String()[:100_000] + " " + lateMarker
	require.Greater(t, strings.Index(oversized, lateMarker), 100_000,
		"the late marker must begin after the 100,000-character boundary")

	oversizedURI := world.addComment(t, db, "csmigover", oversized, commentSearchBase, 0)

	vectorMatches := func(t *testing.T, word string) bool {
		t.Helper()
		var matches bool
		err := db.QueryRowContext(ctx, `
			SELECT search_vector @@ to_tsquery('english', $2)
			FROM comments WHERE uri = $1
		`, oversizedURI, word).Scan(&matches)
		require.NoErrorf(t, err, "matching %q against the oversized comment's search_vector", word)
		return matches
	}
	assert.True(t, vectorMatches(t, earlyMarker), "a token inside the first 100,000 characters must be in the vector")
	assert.False(t, vectorMatches(t, lateMarker), "a token after character 100,000 must not be in the vector")

	assertCommentSearchIndex(t, db, "after 122 and 123")
}

// Migration 123 drops a leftover index of its name (what an interrupted
// CREATE INDEX CONCURRENTLY leaves) before building its own, and both Downs
// remove what their Up added.
func TestCommentSearchMigration_ReplacesInvalidLeftoverAndRollsBack(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := context.Background()

	require.EqualValues(t, 125, testkit.MigrateDownOne(t, db, 125), "125 (community bridged stats) must be rolled back first")

	require.EqualValues(t, 124, testkit.MigrateDownOne(t, db, 124), "124 (users search indexes) must be rolled back first")

	require.EqualValues(t, 123, testkit.MigrateDownOne(t, db, 123), "rolling back 123 (comments search_vector index)")
	require.False(t, indexExists(t, db, "idx_comments_search_vector"), "123 Down must drop idx_comments_search_vector")
	require.True(t, commentSearchVectorColumnExists(t, db), "123 Down must leave the search_vector column")

	_, err := db.ExecContext(ctx, `CREATE INDEX idx_comments_search_vector ON comments (uri)`)
	require.NoError(t, err, "pre-creating a leftover index named idx_comments_search_vector")
	_, err = db.ExecContext(ctx, `
		UPDATE pg_index SET indisvalid = false
		WHERE indexrelid = 'public.idx_comments_search_vector'::regclass
	`)
	require.NoError(t, err, "marking the leftover index invalid")
	var valid bool
	err = db.QueryRowContext(ctx, `
		SELECT indisvalid FROM pg_index WHERE indexrelid = 'public.idx_comments_search_vector'::regclass
	`).Scan(&valid)
	require.NoError(t, err, "reading the leftover index's validity")
	require.False(t, valid, "the leftover index must be invalid before 123 runs")

	testkit.MigrateUp(t, db)
	assertCommentSearchIndex(t, db, "after 123 Up over an invalid leftover")

	require.EqualValues(t, 125, testkit.MigrateDownOne(t, db, 125), "125 (community bridged stats) must be rolled back first")

	require.EqualValues(t, 124, testkit.MigrateDownOne(t, db, 124), "124 (users search indexes) must be rolled back first")

	require.EqualValues(t, 123, testkit.MigrateDownOne(t, db, 123), "rolling back 123 again")
	require.EqualValues(t, 122, testkit.MigrateDownOne(t, db, 122), "rolling back 122 (comments search_vector)")
	assert.False(t, indexExists(t, db, "idx_comments_search_vector"), "after 123 and 122 Down the index must be gone")
	assert.False(t, commentSearchVectorColumnExists(t, db), "after 122 Down the search_vector column must be gone")

	testkit.MigrateUp(t, db)
	assert.True(t, commentSearchVectorColumnExists(t, db), "re-running Up must restore the search_vector column")
	assertCommentSearchIndex(t, db, "after re-running Up")
}

func assertCommentSearchIndex(t *testing.T, db *sql.DB, stage string) {
	t.Helper()

	var valid bool
	var definition string
	err := db.QueryRowContext(context.Background(), `
		SELECT i.indisvalid, pg_get_indexdef(i.indexrelid)
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'idx_comments_search_vector'
	`).Scan(&valid, &definition)
	require.NoErrorf(t, err, "%s: reading idx_comments_search_vector from pg_index", stage)
	assert.Truef(t, valid, "%s: idx_comments_search_vector must be valid (indisvalid)", stage)
	assert.Equalf(t, commentSearchIndexDefinition, definition, "%s: idx_comments_search_vector definition", stage)
}

func commentSearchVectorColumnExists(t *testing.T, db *sql.DB) bool {
	t.Helper()

	var exists bool
	err := db.QueryRowContext(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'comments' AND column_name = 'search_vector'
		)
	`).Scan(&exists)
	require.NoError(t, err, "checking for comments.search_vector")
	return exists
}
