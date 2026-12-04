//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"Coves/internal/core/users"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUserRepo_CreateAccountWithTerms_ExistingRow covers the hosted create
// call landing on a DID the AppView already has a row for: the firehose can
// index the new account before the create call writes it.
func TestUserRepo_CreateAccountWithTerms_ExistingRow(t *testing.T) {
	t.Parallel()

	acceptedAt := time.Date(2026, time.November, 14, 10, 30, 15, 123456000, time.UTC)

	cases := []struct {
		name         string
		seededSource users.IndexSource
	}{
		{name: "firehose-indexed account row", seededSource: users.IndexSourceAccount},
		{name: "author_hydration row", seededSource: users.IndexSourceAuthorHydration},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			repo := NewUserRepository(db)
			ctx := context.Background()

			label := testkit.UniqueIDWithPrefix(t, "terms")
			did := "did:plc:" + label
			_, err := repo.Create(ctx, &users.User{
				DID:         did,
				Handle:      label + ".test.coves.dev",
				PDSURL:      "https://old.pds.test",
				IndexSource: tc.seededSource,
			})
			require.NoError(t, err, "seeding the existing row")

			newHandle := label + ".coves.social"
			_, err = repo.CreateAccountWithTerms(ctx, &users.User{
				DID:    did,
				Handle: newHandle,
				PDSURL: "https://pds.coves.social",
			}, "2026-11-14", acceptedAt, false)
			require.NoError(t, err, "CreateAccountWithTerms over an existing row")

			got, err := repo.GetByDID(ctx, did)
			require.NoError(t, err)
			assert.Equal(t, "2026-11-14", got.TermsVersion, "terms_version after CreateAccountWithTerms")
			if assert.NotNil(t, got.TermsAcceptedAt, "terms_accepted_at after CreateAccountWithTerms") {
				assert.True(t, got.TermsAcceptedAt.UTC().Truncate(time.Microsecond).Equal(acceptedAt),
					"terms_accepted_at = %v, want %v", got.TermsAcceptedAt, acceptedAt)
			}
			assert.Equal(t, users.IndexSourceAccount, got.IndexSource, "index source after CreateAccountWithTerms")
			assert.Equal(t, newHandle, got.Handle, "handle after CreateAccountWithTerms")
			assert.Equal(t, "https://pds.coves.social", got.PDSURL, "pds_url after CreateAccountWithTerms")
		})
	}
}

// termsAcceptedAt is the acceptance time the email-verified create tests write.
var termsAcceptedAt = time.Date(2026, time.December, 1, 10, 0, 0, 0, time.UTC)

// newTermsAccount returns a fresh DID and the user CreateAccountWithTerms
// writes for it.
func newTermsAccount(t *testing.T, prefix string) (string, *users.User) {
	t.Helper()
	label := testkit.UniqueIDWithPrefix(t, prefix)
	did := "did:plc:" + label
	return did, &users.User{DID: did, Handle: label + ".coves.social", PDSURL: "https://pds.coves.social"}
}

// usersRowExists reports whether did has a users row.
func usersRowExists(t *testing.T, db *sql.DB, did string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT EXISTS(SELECT 1 FROM users WHERE did = $1)`, did).Scan(&exists))
	return exists
}

// B7: an email-verified create writes the account row, its terms and the
// email verification marker together; an unverified create writes no marker.
func TestUserRepo_CreateAccountWithTerms_EmailVerified(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		emailVerified bool
		wantVerified  []userVerification
	}{
		{
			name:          "verified email writes the email marker",
			emailVerified: true,
			wantVerified:  []userVerification{{method: "email", verifiedAt: time.Date(2026, time.December, 1, 10, 0, 0, 0, time.UTC)}},
		},
		{name: "unverified email writes no marker", emailVerified: false},
	}

	db := testkit.DB(t)
	repo := NewUserRepository(db)
	ctx := context.Background()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			did, user := newTermsAccount(t, "termsev")
			_, err := repo.CreateAccountWithTerms(ctx, user, "2026-11-14", termsAcceptedAt, tc.emailVerified)
			require.NoError(t, err, "CreateAccountWithTerms")

			got, err := repo.GetByDID(ctx, did)
			require.NoError(t, err, "the account row must exist")
			assert.Equal(t, "2026-11-14", got.TermsVersion, "terms_version")
			if assert.NotNil(t, got.TermsAcceptedAt, "terms_accepted_at") {
				assert.True(t, got.TermsAcceptedAt.Equal(termsAcceptedAt), "terms_accepted_at = %v", got.TermsAcceptedAt)
			}
			assert.Equal(t, tc.wantVerified, userVerificationsOf(t, db, did), "verification rows")
		})
	}
}

// B7: the account row and the email marker commit or roll back together.
// Each row forces one of the two writes to fail with a test-local trigger.
func TestUserRepo_CreateAccountWithTerms_EmailVerifiedRollsBackTogether(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		failingTable string
		trigger      string
	}{
		{name: "verification insert fails", failingTable: "user_verifications", trigger: "BEFORE INSERT ON user_verifications"},
		{name: "account row write fails", failingTable: "users", trigger: "BEFORE INSERT OR UPDATE ON users"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			ctx := context.Background()
			_, err := db.ExecContext(ctx, `
				CREATE FUNCTION test_force_write_failure() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					RAISE EXCEPTION 'forced test write failure';
				END
				$$`)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, fmt.Sprintf(
				`CREATE TRIGGER test_force_write_failure %s FOR EACH ROW EXECUTE FUNCTION test_force_write_failure()`, tc.trigger))
			require.NoError(t, err)

			did, user := newTermsAccount(t, "termsrb")
			_, err = NewUserRepository(db).CreateAccountWithTerms(ctx, user, "2026-11-14", termsAcceptedAt, true)
			require.Error(t, err, "CreateAccountWithTerms must fail when the %s write fails", tc.failingTable)
			assert.False(t, usersRowExists(t, db, did), "no account row may survive a failed create")
			assert.Empty(t, userVerificationsOf(t, db, did), "no verification row may survive a failed create")
		})
	}
}

// B7: an erased DID gets no email marker from an email-verified create.
func TestUserRepo_CreateAccountWithTerms_ErasedDIDGetsNoVerification(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	did, user := newTermsAccount(t, "termserased")
	_, err := db.ExecContext(ctx, `INSERT INTO deleted_accounts (did, deleted_at) VALUES ($1, NOW())`, did)
	require.NoError(t, err)

	_, err = NewUserRepository(db).CreateAccountWithTerms(ctx, user, "2026-11-14", termsAcceptedAt, true)
	require.NoError(t, err, "CreateAccountWithTerms for an erased DID")
	assert.Empty(t, userVerificationsOf(t, db, did), "an erased DID must not get a verification row")
}

// termsRacePauseLock is the advisory lock key the race test's trigger waits on.
const termsRacePauseLock = 4180331

// B7: an erasure of the same DID racing an email-verified create over an
// existing account row finishes without deadlock and leaves no verification
// row. A test-local trigger pauses the create right after its account-row
// write until the erasure is queued, which is the interleaving that deadlocks
// when the create takes the erasure gate after writing the row.
func TestUserRepo_Delete_RacesEmailVerifiedCreateAccountWithTerms(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	repo := NewUserRepository(db)
	did, user := newTermsAccount(t, "termsrace")
	_, err := repo.Create(ctx, &users.User{DID: did, Handle: user.Handle, PDSURL: user.PDSURL})
	require.NoError(t, err, "seeding the firehose-indexed account row")

	_, err = db.ExecContext(ctx, fmt.Sprintf(`
		CREATE FUNCTION test_pause_account_write() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock(%d);
			RETURN NULL;
		END
		$$`, termsRacePauseLock))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, fmt.Sprintf(`
		CREATE TRIGGER test_pause_account_write AFTER INSERT OR UPDATE ON users
		FOR EACH ROW WHEN (NEW.did = '%s') EXECUTE FUNCTION test_pause_account_write()`, did))
	require.NoError(t, err)

	transaction, _ := notificationRaceTransaction(t, db, ctx)
	_, err = transaction.ExecContext(ctx, fmt.Sprintf(`SELECT pg_advisory_xact_lock(%d)`, termsRacePauseLock))
	require.NoError(t, err)

	createResult := make(chan error, 1)
	go func() {
		_, err := repo.CreateAccountWithTerms(ctx, user, "2026-11-14", termsAcceptedAt, true)
		createResult <- err
	}()
	require.NoError(t, waitForLockWaiters(ctx, transaction, 1), "CreateAccountWithTerms paused after its account-row write")

	deleteResult := make(chan error, 1)
	go func() { deleteResult <- repo.Delete(ctx, did) }()
	require.NoError(t, waitForLockWaiters(ctx, transaction, 2), "Delete queued behind the paused create")

	require.NoError(t, transaction.Rollback())
	require.NoError(t, <-createResult, "the create must finish without deadlock")
	require.NoError(t, <-deleteResult, "the erasure must finish without deadlock")

	assert.Empty(t, userVerificationsOf(t, db, did), "no verification row may survive the erasure")
	assert.False(t, usersRowExists(t, db, did), "the erasure removes the account row")
}
