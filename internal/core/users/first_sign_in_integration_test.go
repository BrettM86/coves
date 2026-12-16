//go:build integration

package users_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFirstSignIn_ShownOnceForANewRow drives the real service over the real
// repository on a migrated database and reads the columns directly: the claim
// is about the row, not about what a method reports.
func TestFirstSignIn_ShownOnceForANewRow(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()

	userRepo := postgres.NewUserRepository(db)
	resolver := identity.NewResolver(db, identity.DefaultConfig())
	userService := users.NewUserService(userRepo, resolver, testPDSURL(), nil, "")

	seedUser := func(t *testing.T, prefix string) string {
		t.Helper()
		did := "did:plc:" + testkit.UniqueIDWithPrefix(t, prefix)
		handle := testkit.UniqueIDWithPrefix(t, prefix) + ".test.coves.dev"
		_, err := userRepo.Create(ctx, &users.User{DID: did, Handle: handle, PDSURL: testPDSURL()})
		require.NoError(t, err, "seeding the user row")
		return did
	}

	t.Run("a new row is shown the flow until it is completed, and completing again keeps the first timestamp", func(t *testing.T) {
		did := seedUser(t, "firstnew")
		bystanderDID := seedUser(t, "firstbystander")

		show, err := userService.ShouldShowFirstSignIn(ctx, did)
		require.NoError(t, err)
		assert.True(t, show, "a row created after the migration must be shown the first-sign-in flow")

		require.NoError(t, userService.CompleteFirstSignIn(ctx, did))

		show, err = userService.ShouldShowFirstSignIn(ctx, did)
		require.NoError(t, err)
		assert.False(t, show, "a completed first sign-in must not be shown again")

		eligible, completedAt := readFirstSignInColumns(t, db, did)
		assert.True(t, eligible, "completing must leave first_sign_in_eligible true")
		require.True(t, completedAt.Valid, "completing must set first_sign_in_completed_at")

		backdated := time.Date(2020, time.January, 2, 3, 4, 5, 0, time.UTC)
		_, err = db.ExecContext(ctx,
			`UPDATE users SET first_sign_in_completed_at = $1 WHERE did = $2`, backdated, did)
		require.NoError(t, err, "backdating the completion")

		require.NoError(t, userService.CompleteFirstSignIn(ctx, did), "a second completion is not an error")

		_, completedAt = readFirstSignInColumns(t, db, did)
		require.True(t, completedAt.Valid)
		assert.True(t, backdated.Equal(completedAt.Time),
			"a second completion overwrote %v with %v", backdated, completedAt.Time)

		bystanderEligible, bystanderCompletedAt := readFirstSignInColumns(t, db, bystanderDID)
		assert.True(t, bystanderEligible, "completing one user changed another user's eligibility")
		assert.False(t, bystanderCompletedAt.Valid,
			"completing one user set first_sign_in_completed_at on another user")
		show, err = userService.ShouldShowFirstSignIn(ctx, bystanderDID)
		require.NoError(t, err)
		assert.True(t, show, "the bystander must still be shown the flow")
	})

	t.Run("an unknown DID is ErrUserNotFound on both", func(t *testing.T) {
		did := "did:plc:" + testkit.UniqueIDWithPrefix(t, "firstunknown")

		show, err := userService.ShouldShowFirstSignIn(ctx, did)
		assert.False(t, show)
		assert.True(t, errors.Is(err, users.ErrUserNotFound),
			"ShouldShowFirstSignIn for an unknown DID returned %v, want users.ErrUserNotFound", err)

		err = userService.CompleteFirstSignIn(ctx, did)
		assert.True(t, errors.Is(err, users.ErrUserNotFound),
			"CompleteFirstSignIn for an unknown DID returned %v, want users.ErrUserNotFound", err)
	})
}

// TestFirstSignInMigration_OnlyRowsCreatedAfterItAreEligible rolls the clone
// back to 111, writes users rows of every kind through the real write paths,
// applies 112, and writes the same kinds again. Rows that existed before the
// migration are never shown the flow and are not written by it; rows created
// after it are.
func TestFirstSignInMigration_OnlyRowsCreatedAfterItAreEligible(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()

	userRepo := postgres.NewUserRepository(db)
	resolver := identity.NewResolver(db, identity.DefaultConfig())
	userService := users.NewUserService(userRepo, resolver, testPDSURL(), nil, "")

	termsAcceptedAt := time.Date(2026, time.October, 1, 12, 0, 0, 0, time.UTC)

	// writers are the ways a users row comes to exist.
	writers := []struct {
		kind  string
		write func(t *testing.T, did, handle string)
	}{
		{"firehose identity", func(t *testing.T, did, handle string) {
			require.NoError(t, userService.IndexUser(ctx, did, handle, testPDSURL()))
		}},
		{"author hydration", func(t *testing.T, did, handle string) {
			require.NoError(t, userService.IndexHydratedAuthor(ctx, did, handle, testPDSURL()))
		}},
		{"OAuth sign-in", func(t *testing.T, did, handle string) {
			require.NoError(t, userService.IndexAuthenticatedUser(ctx, did, handle, testPDSURL()))
		}},
		{"sign-up with terms", func(t *testing.T, did, handle string) {
			_, err := userRepo.CreateAccountWithTerms(ctx,
				&users.User{DID: did, Handle: handle, PDSURL: testPDSURL()}, "2026-10-01", termsAcceptedAt, false)
			require.NoError(t, err)
		}},
	}

	writeRow := func(t *testing.T, prefix string, write func(t *testing.T, did, handle string)) string {
		t.Helper()
		did := "did:plc:" + testkit.UniqueIDWithPrefix(t, prefix)
		handle := testkit.UniqueIDWithPrefix(t, prefix) + ".test.coves.dev"
		write(t, did, handle)
		return did
	}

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
	require.EqualValues(t, 113, testkit.MigrateDownOne(t, db, 113), "113 (signup email tickets) must be rolled back first")
	undone := testkit.MigrateDownOne(t, db, 112)
	require.Equal(t, int64(112), undone, "the rollback must undo migration 112")

	preExisting := make(map[string]string, len(writers))
	xminBefore := make(map[string]string, len(writers))
	for _, writer := range writers {
		did := writeRow(t, "firstpre", writer.write)
		preExisting[writer.kind] = did
		xminBefore[writer.kind] = readUsersXmin(t, db, did)
	}
	relfilenodeBefore := readUsersRelfilenode(t, db)

	testkit.MigrateUp(t, db)

	assert.Equal(t, relfilenodeBefore, readUsersRelfilenode(t, db),
		"migration 112 rewrote the users table")

	postMigration := make(map[string]string, len(writers))
	for _, writer := range writers {
		postMigration[writer.kind] = writeRow(t, "firstpost", writer.write)
	}

	for _, writer := range writers {
		t.Run("pre-existing "+writer.kind, func(t *testing.T) {
			did := preExisting[writer.kind]
			assert.Equal(t, xminBefore[writer.kind], readUsersXmin(t, db, did),
				"migration 112 wrote a pre-existing row")

			eligible, completedAt := readFirstSignInColumns(t, db, did)
			assert.False(t, eligible, "a pre-existing row must read first_sign_in_eligible false")
			assert.False(t, completedAt.Valid, "a pre-existing row must read first_sign_in_completed_at NULL")

			show, err := userService.ShouldShowFirstSignIn(ctx, did)
			require.NoError(t, err)
			assert.False(t, show, "a pre-existing row must not be shown the first-sign-in flow")
		})

		t.Run("post-migration "+writer.kind, func(t *testing.T) {
			did := postMigration[writer.kind]

			eligible, completedAt := readFirstSignInColumns(t, db, did)
			assert.True(t, eligible, "a row created after the migration must read first_sign_in_eligible true")
			assert.False(t, completedAt.Valid, "a new row must read first_sign_in_completed_at NULL")

			show, err := userService.ShouldShowFirstSignIn(ctx, did)
			require.NoError(t, err)
			assert.True(t, show, "a row created after the migration must be shown the first-sign-in flow")
		})
	}
}

func readFirstSignInColumns(t *testing.T, db *sql.DB, did string) (bool, sql.NullTime) {
	t.Helper()
	var eligible bool
	var completedAt sql.NullTime
	err := db.QueryRowContext(context.Background(),
		`SELECT first_sign_in_eligible, first_sign_in_completed_at FROM users WHERE did = $1`, did).
		Scan(&eligible, &completedAt)
	require.NoError(t, err, "reading the first-sign-in columns")
	return eligible, completedAt
}

func readUsersXmin(t *testing.T, db *sql.DB, did string) string {
	t.Helper()
	var xmin string
	err := db.QueryRowContext(context.Background(),
		`SELECT xmin::text FROM users WHERE did = $1`, did).Scan(&xmin)
	require.NoError(t, err, "reading the row's xmin")
	return xmin
}

func readUsersRelfilenode(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var relfilenode int64
	err := db.QueryRowContext(context.Background(),
		`SELECT relfilenode FROM pg_class WHERE oid = 'users'::regclass`).Scan(&relfilenode)
	require.NoError(t, err, "reading the users relfilenode")
	return relfilenode
}
