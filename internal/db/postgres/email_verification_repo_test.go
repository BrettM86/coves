//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"Coves/internal/core/emailverification"
	"Coves/internal/core/users"
	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	verificationHashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	verificationHashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	verificationHashC = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

var (
	verificationNow       = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	verificationExpiry    = time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)
	verificationLaterExp  = time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	verificationLaterTime = time.Date(2026, 12, 1, 10, 5, 0, 0, time.UTC)
)

// pendingVerificationCode is a DID's row in email_verification_codes.
type pendingVerificationCode struct {
	codeHash      string
	wrongAttempts int
	expiresAt     time.Time
}

// pendingCodeOf returns did's pending code, or nil when it has none.
func pendingCodeOf(t *testing.T, db *sql.DB, did string) *pendingVerificationCode {
	t.Helper()
	var p pendingVerificationCode
	err := db.QueryRowContext(context.Background(),
		`SELECT code_hash, wrong_attempts, expires_at FROM email_verification_codes WHERE did = $1`, did).
		Scan(&p.codeHash, &p.wrongAttempts, &p.expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	require.NoError(t, err)
	p.expiresAt = p.expiresAt.UTC()
	return &p
}

// userVerification is one row in user_verifications.
type userVerification struct {
	method     string
	verifiedAt time.Time
}

// userVerificationsOf returns did's verification rows ordered by method.
func userVerificationsOf(t *testing.T, db *sql.DB, did string) []userVerification {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		`SELECT method, verified_at FROM user_verifications WHERE did = $1 ORDER BY method`, did)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []userVerification
	for rows.Next() {
		var v userVerification
		require.NoError(t, rows.Scan(&v.method, &v.verifiedAt))
		v.verifiedAt = v.verifiedAt.UTC()
		out = append(out, v)
	}
	require.NoError(t, rows.Err())
	return out
}

// verificationStep is one repository call in a scenario: a SavePendingCode
// when save is set, otherwise a ConfirmCode with confirm at the given time.
type verificationStep struct {
	save      *pendingVerificationCode
	confirm   string
	at        time.Time
	wantErr   error
	thenState *pendingVerificationCode // pending code after the step, when checkState
	checkGone bool                     // the pending code is gone after the step
}

func saveStep(hash string, expiresAt time.Time) verificationStep {
	return verificationStep{save: &pendingVerificationCode{codeHash: hash, expiresAt: expiresAt}}
}

func confirmStep(hash string, wantErr error) verificationStep {
	return verificationStep{confirm: hash, at: verificationNow, wantErr: wantErr}
}

// B8: ConfirmCode's SQL semantics for one DID.
func TestEmailVerificationRepo_ConfirmCode(t *testing.T) {
	t.Parallel()

	wrong := confirmStep(verificationHashB, emailverification.ErrInvalidCode)

	tests := []struct {
		name         string
		steps        []verificationStep
		wantVerified []userVerification
		wantPending  *pendingVerificationCode
		wantMethods  []string
	}{
		{
			name:        "no pending code is expired",
			steps:       []verificationStep{confirmStep(verificationHashA, emailverification.ErrExpiredCode)},
			wantMethods: []string{},
		},
		{
			name: "a code at its expiry instant is expired",
			steps: []verificationStep{
				saveStep(verificationHashA, verificationNow),
				confirmStep(verificationHashA, emailverification.ErrExpiredCode),
			},
			wantPending: &pendingVerificationCode{codeHash: verificationHashA, wrongAttempts: 0, expiresAt: verificationNow},
			wantMethods: []string{},
		},
		{
			name: "a wrong code is invalid and counts one attempt",
			steps: []verificationStep{
				saveStep(verificationHashA, verificationExpiry),
				wrong,
			},
			wantPending: &pendingVerificationCode{codeHash: verificationHashA, wrongAttempts: 1, expiresAt: verificationExpiry},
			wantMethods: []string{},
		},
		{
			name: "the fifth wrong code is invalid and voids the code",
			steps: []verificationStep{
				saveStep(verificationHashA, verificationExpiry),
				wrong, wrong, wrong, wrong, wrong,
				confirmStep(verificationHashA, emailverification.ErrExpiredCode),
			},
			wantMethods: []string{},
		},
		{
			name: "saving again resets the wrong-attempt count",
			steps: []verificationStep{
				saveStep(verificationHashA, verificationExpiry),
				wrong, wrong, wrong, wrong,
				saveStep(verificationHashA, verificationLaterExp),
				{
					confirm: verificationHashC, at: verificationNow, wantErr: emailverification.ErrInvalidCode,
					thenState: &pendingVerificationCode{codeHash: verificationHashA, wrongAttempts: 1, expiresAt: verificationLaterExp},
				},
				wrong, wrong, wrong,
				{confirm: verificationHashA, at: verificationLaterTime, wantErr: nil, checkGone: true},
			},
			wantVerified: []userVerification{{method: "email", verifiedAt: verificationLaterTime}},
			wantMethods:  []string{"email"},
		},
		{
			name: "the correct code verifies once and removes the pending code",
			steps: []verificationStep{
				saveStep(verificationHashA, verificationExpiry),
				{confirm: verificationHashA, at: verificationNow, wantErr: nil, checkGone: true},
				confirmStep(verificationHashA, emailverification.ErrExpiredCode),
			},
			wantVerified: []userVerification{{method: "email", verifiedAt: verificationNow}},
			wantMethods:  []string{"email"},
		},
		{
			name: "a replacement code changes hash and expiry, resets attempts, and only it verifies",
			steps: []verificationStep{
				saveStep(verificationHashA, verificationExpiry),
				confirmStep(verificationHashC, emailverification.ErrInvalidCode),
				{
					save:      &pendingVerificationCode{codeHash: verificationHashB, expiresAt: verificationLaterExp},
					thenState: &pendingVerificationCode{codeHash: verificationHashB, wrongAttempts: 0, expiresAt: verificationLaterExp},
				},
				{
					confirm: verificationHashA, at: verificationNow, wantErr: emailverification.ErrInvalidCode,
					thenState: &pendingVerificationCode{codeHash: verificationHashB, wrongAttempts: 1, expiresAt: verificationLaterExp},
				},
				{confirm: verificationHashB, at: verificationNow, wantErr: nil, checkGone: true},
			},
			wantVerified: []userVerification{{method: "email", verifiedAt: verificationNow}},
			wantMethods:  []string{"email"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			db := testkit.DB(t)
			ctx := context.Background()
			repo := NewEmailVerificationRepository(db)
			did := "did:plc:" + testkit.UniqueIDWithPrefix(t, "evconfirm")

			for i, step := range tt.steps {
				if step.save != nil {
					require.NoError(t, repo.SavePendingCode(ctx, did, step.save.codeHash, step.save.expiresAt), "step %d: SavePendingCode", i)
				} else {
					err := repo.ConfirmCode(ctx, did, step.confirm, step.at)
					if step.wantErr == nil {
						require.NoError(t, err, "step %d: ConfirmCode", i)
					} else {
						require.ErrorIs(t, err, step.wantErr, "step %d: ConfirmCode", i)
					}
				}
				if step.thenState != nil {
					require.Equal(t, step.thenState, pendingCodeOf(t, db, did), "step %d: pending code afterwards", i)
				}
				if step.checkGone {
					require.Nil(t, pendingCodeOf(t, db, did), "step %d: the pending code must be gone", i)
				}
			}

			assert.Equal(t, tt.wantVerified, userVerificationsOf(t, db, did), "verification rows")
			if tt.wantPending != nil {
				assert.Equal(t, tt.wantPending, pendingCodeOf(t, db, did), "pending code")
			}
			methods, err := repo.VerifiedMethods(ctx, did)
			require.NoError(t, err)
			require.NotNil(t, methods, "VerifiedMethods must never return nil on success")
			assert.Equal(t, tt.wantMethods, methods, "VerifiedMethods")
		})
	}
}

// B8: VerifiedMethods for a DID with no rows is an empty, non-nil slice.
func TestEmailVerificationRepo_VerifiedMethodsUnknownDID(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	methods, err := NewEmailVerificationRepository(db).VerifiedMethods(context.Background(), "did:plc:"+testkit.UniqueIDWithPrefix(t, "evunknown"))
	require.NoError(t, err)
	require.NotNil(t, methods, "VerifiedMethods must return [] rather than nil")
	assert.Empty(t, methods)
}

// B8: a DID with no pending code submitting another DID's hash gets
// ErrExpiredCode, and the other DID's pending code is untouched.
func TestEmailVerificationRepo_ConfirmCodeIsScopedToTheDID(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	repo := NewEmailVerificationRepository(db)
	didA := "did:plc:" + testkit.UniqueIDWithPrefix(t, "evcrossa")
	didB := "did:plc:" + testkit.UniqueIDWithPrefix(t, "evcrossb")

	require.NoError(t, repo.SavePendingCode(ctx, didA, verificationHashA, verificationExpiry))

	require.ErrorIs(t, repo.ConfirmCode(ctx, didB, verificationHashA, verificationNow), emailverification.ErrExpiredCode,
		"B has no pending code, so A's hash must not verify B")

	assert.Equal(t, &pendingVerificationCode{codeHash: verificationHashA, wrongAttempts: 0, expiresAt: verificationExpiry},
		pendingCodeOf(t, db, didA), "A's pending code must be untouched")
	assert.Empty(t, userVerificationsOf(t, db, didA), "A must not be verified")
	assert.Empty(t, userVerificationsOf(t, db, didB), "B must not be verified")
}

// confirmConcurrently submits every hash for did at once, released together by
// a start barrier, and returns each call's error in submission order.
func confirmConcurrently(t *testing.T, repo emailverification.Repository, did string, hashes []string) []error {
	t.Helper()
	ctx := context.Background()
	start := make(chan struct{})
	results := make([]error, len(hashes))
	var wg sync.WaitGroup
	for i, hash := range hashes {
		wg.Add(1)
		go func(i int, hash string) {
			defer wg.Done()
			<-start
			results[i] = repo.ConfirmCode(ctx, did, hash, verificationNow)
		}(i, hash)
	}
	close(start)
	wg.Wait()
	return results
}

// countConfirmOutcomes tallies nil, ErrInvalidCode and ErrExpiredCode results
// and fails on any other error.
func countConfirmOutcomes(t *testing.T, results []error) (verified, invalid, expired int) {
	t.Helper()
	for i, err := range results {
		switch {
		case err == nil:
			verified++
		case errors.Is(err, emailverification.ErrInvalidCode):
			invalid++
		case errors.Is(err, emailverification.ErrExpiredCode):
			expired++
		default:
			t.Errorf("submission %d: unexpected error %v", i, err)
		}
	}
	return verified, invalid, expired
}

func repeatHash(hash string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = hash
	}
	return out
}

// B8: concurrent submissions against one pending code.
func TestEmailVerificationRepo_ConfirmCodeConcurrently(t *testing.T) {
	t.Parallel()

	t.Run("eight concurrent wrong codes", func(t *testing.T) {
		t.Parallel()

		db := testkit.DB(t)
		repo := NewEmailVerificationRepository(db)
		did := "did:plc:" + testkit.UniqueIDWithPrefix(t, "evconcwrong")
		require.NoError(t, repo.SavePendingCode(context.Background(), did, verificationHashA, verificationExpiry))

		verified, invalid, expired := countConfirmOutcomes(t, confirmConcurrently(t, repo, did, repeatHash(verificationHashB, 8)))
		assert.Equal(t, 0, verified, "no wrong code may verify")
		assert.Equal(t, 5, invalid, "exactly MaxWrongAttempts wrong codes answer ErrInvalidCode")
		assert.Equal(t, 3, expired, "the rest find the code voided")

		require.ErrorIs(t, repo.ConfirmCode(context.Background(), did, verificationHashA, verificationNow), emailverification.ErrExpiredCode,
			"the correct code must not verify after the code is voided")
		assert.Empty(t, userVerificationsOf(t, db, did), "no verification row")
	})

	t.Run("eight concurrent correct codes", func(t *testing.T) {
		t.Parallel()

		db := testkit.DB(t)
		repo := NewEmailVerificationRepository(db)
		did := "did:plc:" + testkit.UniqueIDWithPrefix(t, "evconcright")
		require.NoError(t, repo.SavePendingCode(context.Background(), did, verificationHashA, verificationExpiry))

		verified, invalid, expired := countConfirmOutcomes(t, confirmConcurrently(t, repo, did, repeatHash(verificationHashA, 8)))
		assert.Equal(t, 1, verified, "the correct code verifies exactly once")
		assert.Equal(t, 0, invalid)
		assert.Equal(t, 7, expired, "the rest find the code consumed")
		assert.Equal(t, []userVerification{{method: "email", verifiedAt: verificationNow}}, userVerificationsOf(t, db, did),
			"exactly one verification row")
	})

	t.Run("six wrong and four correct codes at once", func(t *testing.T) {
		t.Parallel()

		db := testkit.DB(t)
		repo := NewEmailVerificationRepository(db)
		did := "did:plc:" + testkit.UniqueIDWithPrefix(t, "evconcmixed")
		require.NoError(t, repo.SavePendingCode(context.Background(), did, verificationHashA, verificationExpiry))

		hashes := append(repeatHash(verificationHashB, 6), repeatHash(verificationHashA, 4)...)
		verified, invalid, _ := countConfirmOutcomes(t, confirmConcurrently(t, repo, did, hashes))
		assert.LessOrEqual(t, invalid, 5, "at most MaxWrongAttempts wrong codes answer ErrInvalidCode")
		assert.LessOrEqual(t, verified, 1, "the correct code verifies at most once")
		rows := userVerificationsOf(t, db, did)
		if verified == 1 {
			assert.Equal(t, []userVerification{{method: "email", verifiedAt: verificationNow}}, rows,
				"a successful confirm leaves exactly one verification row")
		} else {
			assert.Empty(t, rows, "no successful confirm, so no verification row")
		}
	})
}

// B9: account erasure removes the DID's verification rows and pending code
// and leaves another DID's in place.
func TestUserRepo_Delete_RemovesOnlyTheErasedAccountsEmailVerification(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	userRepo := NewUserRepository(db)
	verificationRepo := NewEmailVerificationRepository(db)

	erased := "did:plc:" + testkit.UniqueIDWithPrefix(t, "everasea")
	kept := "did:plc:" + testkit.UniqueIDWithPrefix(t, "evkeepb")
	for _, did := range []string{erased, kept} {
		_, err := userRepo.Create(ctx, &users.User{DID: did, Handle: testkit.UniqueIDWithPrefix(t, "evh") + ".test", PDSURL: "https://test.pds"})
		require.NoError(t, err)
		require.NoError(t, verificationRepo.SavePendingCode(ctx, did, verificationHashA, verificationExpiry))
		require.NoError(t, verificationRepo.ConfirmCode(ctx, did, verificationHashA, verificationNow))
		require.NoError(t, verificationRepo.SavePendingCode(ctx, did, verificationHashB, verificationLaterExp))
	}
	wantVerified := []userVerification{{method: "email", verifiedAt: verificationNow}}
	wantPending := &pendingVerificationCode{codeHash: verificationHashB, wrongAttempts: 0, expiresAt: verificationLaterExp}
	require.Equal(t, wantVerified, userVerificationsOf(t, db, erased), "seed: the erased DID is verified")
	require.Equal(t, wantPending, pendingCodeOf(t, db, erased), "seed: the erased DID has a pending code")

	require.NoError(t, userRepo.Delete(ctx, erased))

	assert.Empty(t, userVerificationsOf(t, db, erased), "erasure must delete the DID's verification rows")
	assert.Nil(t, pendingCodeOf(t, db, erased), "erasure must delete the DID's pending code")
	assert.Equal(t, wantVerified, userVerificationsOf(t, db, kept), "erasure must keep another DID's verification rows")
	assert.Equal(t, wantPending, pendingCodeOf(t, db, kept), "erasure must keep another DID's pending code")
}

// emailVerificationRaceWaiting polls, through probe, until a backend connected
// to databaseName is waiting on a lock while running a statement that matches
// one of the patterns. probe is a separate pool because the racing
// transactions can hold every connection of the test database's own pool.
func emailVerificationRaceWaiting(t *testing.T, probe *sql.DB, ctx context.Context, databaseName, description string, patterns ...string) {
	t.Helper()
	testkit.WaitFor(t, 3*time.Second, func() (bool, error) {
		var processID int
		err := probe.QueryRowContext(ctx, `
			SELECT pid FROM pg_stat_activity
			WHERE datname = $1
				AND wait_event_type = 'Lock'
				AND query ILIKE ANY($2)
			LIMIT 1`, databaseName, pq.Array(patterns)).Scan(&processID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	}, testkit.WithDescription("%s", description))
}

// B9: an erasure that starts while a correct ConfirmCode is in flight must
// still leave the DID with no verification row and no pending code.
func TestUserRepo_Delete_EmailVerificationConfirmInFlight(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	userRepo := NewUserRepository(db)
	verificationRepo := NewEmailVerificationRepository(db)
	did := "did:plc:" + testkit.UniqueIDWithPrefix(t, "evraceconf")
	_, err := userRepo.Create(ctx, &users.User{DID: did, Handle: testkit.UniqueIDWithPrefix(t, "evh") + ".test", PDSURL: "https://test.pds"})
	require.NoError(t, err)
	require.NoError(t, verificationRepo.SavePendingCode(ctx, did, verificationHashA, verificationExpiry))
	var databaseName string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT current_database()`).Scan(&databaseName))
	probe := testkit.DB(t)

	// The fixture transaction holds the pending code's row lock, so the
	// confirmation and the erasure both queue behind it.
	transaction, _ := notificationRaceTransaction(t, db, ctx)
	_, err = transaction.ExecContext(ctx, `SELECT 1 FROM email_verification_codes WHERE did = $1 FOR UPDATE`, did)
	require.NoError(t, err)

	confirmResult := make(chan error, 1)
	go func() { confirmResult <- verificationRepo.ConfirmCode(ctx, did, verificationHashA, verificationNow) }()
	emailVerificationRaceWaiting(t, probe, ctx, databaseName, "ConfirmCode waiting for the pending code's row lock",
		"%FROM email_verification_codes%FOR UPDATE%")

	deleteResult := make(chan error, 1)
	go func() { deleteResult <- userRepo.Delete(ctx, did) }()
	emailVerificationRaceWaiting(t, probe, ctx, databaseName, "Delete waiting behind the in-flight confirmation",
		"%pg_advisory_xact_lock(%", "%DELETE FROM email_verification_codes%")

	require.NoError(t, transaction.Rollback())
	require.NoError(t, <-confirmResult, "the confirmation started before the erasure, so it verifies")
	require.NoError(t, <-deleteResult)

	assert.Empty(t, userVerificationsOf(t, db, did), "erasure must not leave a verification row behind an in-flight confirmation")
	assert.Nil(t, pendingCodeOf(t, db, did), "erasure must not leave a pending code")
}

// B9: SavePendingCode for an erased DID writes nothing.
func TestEmailVerificationRepo_SavePendingCodeAfterErasure(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	userRepo := NewUserRepository(db)
	did := "did:plc:" + testkit.UniqueIDWithPrefix(t, "evsaveerased")
	_, err := userRepo.Create(ctx, &users.User{DID: did, Handle: testkit.UniqueIDWithPrefix(t, "evh") + ".test", PDSURL: "https://test.pds"})
	require.NoError(t, err)
	require.NoError(t, userRepo.Delete(ctx, did))

	require.NoError(t, NewEmailVerificationRepository(db).SavePendingCode(ctx, did, verificationHashA, verificationExpiry))
	assert.Nil(t, pendingCodeOf(t, db, did), "an erased DID must not get a pending code")
}

// B9: ConfirmCode for an erased DID writes nothing and answers ErrExpiredCode,
// even when a pending code row exists.
func TestEmailVerificationRepo_ConfirmCodeAfterErasure(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()
	userRepo := NewUserRepository(db)
	did := "did:plc:" + testkit.UniqueIDWithPrefix(t, "evconferased")
	_, err := userRepo.Create(ctx, &users.User{DID: did, Handle: testkit.UniqueIDWithPrefix(t, "evh") + ".test", PDSURL: "https://test.pds"})
	require.NoError(t, err)
	require.NoError(t, userRepo.Delete(ctx, did))
	_, err = db.ExecContext(ctx, `
		INSERT INTO email_verification_codes (did, code_hash, wrong_attempts, expires_at, created_at)
		VALUES ($1, $2, 0, $3, NOW())`, did, verificationHashA, verificationExpiry)
	require.NoError(t, err)

	require.ErrorIs(t, NewEmailVerificationRepository(db).ConfirmCode(ctx, did, verificationHashA, verificationNow), emailverification.ErrExpiredCode)
	assert.Empty(t, userVerificationsOf(t, db, did), "an erased DID must not be verified")
}
