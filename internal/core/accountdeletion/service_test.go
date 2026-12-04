package accountdeletion

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"Coves/internal/config"
	"Coves/internal/core/emailbudget"
	"Coves/internal/core/users"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	wrongPassword = "wrong-password-hunter2"
	wrongCode     = "WRONG-00000"
)

// errAnyFailure marks a table row that expects some error, not a sentinel.
var errAnyFailure = errors.New("any failure")

// prodIsCovesPDS is the real production matcher: coves.me plus pds.coves.me.
var prodIsCovesPDS = config.PDSConfig{
	URL:            "https://coves.me",
	AdditionalURLs: []string{"https://pds.coves.me"},
}.IsCovesPDS

func assertErr(t *testing.T, want, got error) {
	t.Helper()
	switch want {
	case nil:
		require.NoError(t, got)
	case errAnyFailure:
		require.Error(t, got)
	default:
		require.ErrorIs(t, got, want)
	}
}

// assertRevoked checks the one session opened by createSession was revoked
// with its refresh token and none stays active.
func assertRevoked(t *testing.T, pds *fakePDS) {
	t.Helper()
	require.Len(t, pds.requestsTo(pathCreateSession), 1, "createSession must have opened a session")
	revocations := pds.requestsTo(pathDeleteSession)
	require.Len(t, revocations, 1, "the opened session must be revoked")
	assert.Equal(t, "Bearer "+fakeJWT(testDID, scopeRefresh, 1), revocations[0].authorization)
	assert.Equal(t, 0, pds.activeSessions())
}

// S1
func TestRequestCode_HappyPath(t *testing.T) {
	h := newHarness(t)

	err := h.service.RequestCode(context.Background(), h.pds.sessionFor(testDID), testPassword)
	require.NoError(t, err)

	creates := h.pds.requestsTo(pathCreateSession)
	require.Len(t, creates, 1)
	assert.Equal(t, testDID, creates[0].body["identifier"])
	assert.Equal(t, testPassword, creates[0].body["password"])

	assert.Equal(t, []budgetSpend{{did: testDID, now: t0}}, h.budget.allSpends())

	requests := h.pds.requestsTo(pathRequestAccountDelete)
	require.Len(t, requests, 1)
	assert.Equal(t, "Bearer "+fakeJWT(testDID, scopeAccess, 1), requests[0].authorization)

	assertRevoked(t, h.pds)
}

// S2
func TestRequestCode_RevokesSessionOnEveryPath(t *testing.T) {
	type requestDelete int
	const (
		requestDeleteMade requestDelete = iota
		requestDeleteNotMade
		requestDeleteEither
	)
	tests := []struct {
		name          string
		setup         func(h *harness, cancel context.CancelFunc)
		wantErr       error
		requestDelete requestDelete
		wantNoSpend   bool
	}{
		{
			name: "request_account_delete_500",
			setup: func(h *harness, _ context.CancelFunc) {
				h.pds.set(func(p *fakePDS) {
					p.requestDeleteErr = &xrpcError{http.StatusInternalServerError, "InternalServerError", "Internal Server Error"}
				})
			},
			wantErr:       errAnyFailure,
			requestDelete: requestDeleteMade,
		},
		{
			name: "app_password_session",
			setup: func(h *harness, _ context.CancelFunc) {
				h.pds.set(func(p *fakePDS) { p.appPasswordScope = true })
			},
			wantErr:       ErrAppPassword,
			requestDelete: requestDeleteNotMade,
			wantNoSpend:   true,
		},
		{
			name: "budget_daily_exhausted",
			setup: func(h *harness, _ context.CancelFunc) {
				h.budget.err = emailbudget.ErrDailyBudgetExhausted
			},
			wantErr:       emailbudget.ErrDailyBudgetExhausted,
			requestDelete: requestDeleteNotMade,
		},
		{
			name: "budget_account_limit_reached",
			setup: func(h *harness, _ context.CancelFunc) {
				h.budget.err = emailbudget.ErrAccountLimitReached
			},
			wantErr:       emailbudget.ErrAccountLimitReached,
			requestDelete: requestDeleteNotMade,
		},
		{
			name: "request_account_delete_bad_token_scope",
			setup: func(h *harness, _ context.CancelFunc) {
				h.pds.set(func(p *fakePDS) {
					p.requestDeleteErr = &xrpcError{http.StatusBadRequest, "InvalidToken", "Bad token scope"}
				})
			},
			wantErr:       ErrAppPassword,
			requestDelete: requestDeleteMade,
		},
		{
			name: "request_account_delete_rate_limited",
			setup: func(h *harness, _ context.CancelFunc) {
				h.pds.set(func(p *fakePDS) {
					p.requestDeleteErr = &xrpcError{http.StatusTooManyRequests, "RateLimitExceeded", "Rate Limit Exceeded"}
				})
			},
			wantErr:       ErrEmailRateLimited,
			requestDelete: requestDeleteMade,
		},
		{
			name: "request_account_delete_takedown",
			setup: func(h *harness, _ context.CancelFunc) {
				h.pds.set(func(p *fakePDS) {
					p.requestDeleteErr = &xrpcError{http.StatusUnauthorized, "AccountTakedown", "Account has been taken down"}
				})
			},
			wantErr:       ErrAccountTakenDown,
			requestDelete: requestDeleteMade,
		},
		{
			name: "request_context_cancelled_after_create_session",
			setup: func(h *harness, cancel context.CancelFunc) {
				h.budget.onSpend = cancel
			},
			wantErr:       errAnyFailure,
			requestDelete: requestDeleteEither,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tc.setup(h, cancel)

			err := h.service.RequestCode(ctx, h.pds.sessionFor(testDID), testPassword)
			assertErr(t, tc.wantErr, err)

			switch tc.requestDelete {
			case requestDeleteMade:
				assert.Len(t, h.pds.requestsTo(pathRequestAccountDelete), 1)
			case requestDeleteNotMade:
				assert.Empty(t, h.pds.requestsTo(pathRequestAccountDelete))
			}
			if tc.wantNoSpend {
				assert.Empty(t, h.budget.allSpends())
			}
			assertRevoked(t, h.pds)
		})
	}
}

// S3
func TestRequestCode_CreateSessionRefusals(t *testing.T) {
	tests := []struct {
		name     string
		password string
		setup    func(h *harness)
		wantErr  error
	}{
		{name: "wrong_password", password: wrongPassword, setup: func(*harness) {}, wantErr: ErrWrongPassword},
		{name: "account_taken_down", password: testPassword, setup: func(h *harness) { h.pds.setTakenDown(testDID) }, wantErr: ErrAccountTakenDown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			tc.setup(h)

			err := h.service.RequestCode(context.Background(), h.pds.sessionFor(testDID), tc.password)
			require.ErrorIs(t, err, tc.wantErr)

			assert.Len(t, h.pds.requestsTo(pathCreateSession), 1)
			assert.Empty(t, h.budget.allSpends())
			assert.Empty(t, h.pds.requestsTo(pathRequestAccountDelete))
		})
	}
}

// S4
func TestRequestCode_PasswordAttemptLimitRollingHour(t *testing.T) {
	h := newHarness(t)
	session := h.pds.sessionFor(testDID)

	for minute := 0; minute < 5; minute++ {
		h.clock.set(t0.Add(time.Duration(minute) * time.Minute))
		err := h.service.RequestCode(context.Background(), session, wrongPassword)
		require.ErrorIs(t, err, ErrWrongPassword, "failure %d", minute+1)
	}
	require.Len(t, h.pds.requestsTo(pathCreateSession), 5)

	h.clock.set(t0.Add(59 * time.Minute))
	err := h.service.RequestCode(context.Background(), session, testPassword)
	require.ErrorIs(t, err, ErrAttemptLimit)
	assert.Len(t, h.pds.allRequests(), 5, "a refused attempt makes no PDS request")

	h.clock.set(t0.Add(61 * time.Minute))
	err = h.service.RequestCode(context.Background(), session, wrongPassword)
	require.ErrorIs(t, err, ErrWrongPassword)
	assert.Len(t, h.pds.requestsTo(pathCreateSession), 6, "once the first failure leaves the window the PDS is called again")
}

func TestDeleteAccount_CodeAttemptLimit(t *testing.T) {
	h := newHarness(t)
	session := h.pds.sessionFor(testDID)

	for minute := 0; minute < 5; minute++ {
		h.clock.set(t0.Add(time.Duration(minute) * time.Minute))
		err := h.service.DeleteAccount(context.Background(), session, testPassword, wrongCode)
		require.ErrorIs(t, err, ErrInvalidCode, "failure %d", minute+1)
	}
	require.Len(t, h.pds.requestsTo(pathDeleteAccount), 5)

	h.clock.set(t0.Add(10 * time.Minute))
	err := h.service.DeleteAccount(context.Background(), session, testPassword, testCode)
	require.ErrorIs(t, err, ErrAttemptLimit)
	assert.Len(t, h.pds.allRequests(), 5, "a refused attempt makes no PDS request")
	assert.True(t, h.pds.accountExists(testDID))
	assert.Empty(t, h.eraser.erased())
}

func TestAttemptLimit_OtherDIDUnaffected(t *testing.T) {
	h := newHarness(t)

	for minute := 0; minute < 5; minute++ {
		h.clock.set(t0.Add(time.Duration(minute) * time.Minute))
		err := h.service.RequestCode(context.Background(), h.pds.sessionFor(testDID), wrongPassword)
		require.ErrorIs(t, err, ErrWrongPassword)
	}
	h.clock.set(t0.Add(5 * time.Minute))
	require.ErrorIs(t, h.service.RequestCode(context.Background(), h.pds.sessionFor(testDID), testPassword), ErrAttemptLimit)

	err := h.service.RequestCode(context.Background(), h.pds.sessionFor(otherDID), "other-account-password")
	require.NoError(t, err)
	creates := h.pds.requestsTo(pathCreateSession)
	require.Len(t, creates, 6)
	assert.Equal(t, otherDID, creates[5].body["identifier"])
	assert.Len(t, h.pds.requestsTo(pathRequestAccountDelete), 1)
}

func TestDeleteAccount_WrongPasswordCountsTowardPasswordLimit(t *testing.T) {
	h := newHarness(t)
	session := h.pds.sessionFor(testDID)

	for minute := 0; minute < 5; minute++ {
		h.clock.set(t0.Add(time.Duration(minute) * time.Minute))
		err := h.service.DeleteAccount(context.Background(), session, wrongPassword, testCode)
		require.ErrorIs(t, err, ErrWrongPassword, "failure %d", minute+1)
	}
	require.Len(t, h.pds.requestsTo(pathDeleteAccount), 5)

	h.clock.set(t0.Add(10 * time.Minute))
	err := h.service.RequestCode(context.Background(), session, testPassword)
	require.ErrorIs(t, err, ErrAttemptLimit)
	assert.Len(t, h.pds.allRequests(), 5, "step 1 is refused without a PDS request")
}

// Concurrent wrong guesses count against the limit while they are in flight:
// with the PDS holding every response until all submits have been admitted or
// refused, at most maxFailedAttempts reach the PDS.
func TestAttemptLimit_ConcurrentSubmitsCountInFlight(t *testing.T) {
	const submits = 10
	tests := []struct {
		name    string
		path    string
		submit  func(h *harness, session *oauth.ClientSessionData) error
		wantErr error
	}{
		{
			name: "request_code_wrong_password",
			path: pathCreateSession,
			submit: func(h *harness, session *oauth.ClientSessionData) error {
				return h.service.RequestCode(context.Background(), session, wrongPassword)
			},
			wantErr: ErrWrongPassword,
		},
		{
			name: "delete_account_wrong_password",
			path: pathDeleteAccount,
			submit: func(h *harness, session *oauth.ClientSessionData) error {
				return h.service.DeleteAccount(context.Background(), session, wrongPassword, testCode)
			},
			wantErr: ErrWrongPassword,
		},
		{
			name: "delete_account_wrong_code",
			path: pathDeleteAccount,
			submit: func(h *harness, session *oauth.ClientSessionData) error {
				return h.service.DeleteAccount(context.Background(), session, testPassword, wrongCode)
			},
			wantErr: ErrInvalidCode,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			hold := &requestHold{path: tc.path, held: make(chan struct{}, submits), release: make(chan struct{})}
			h.pds.set(func(p *fakePDS) { p.hold = hold })
			session := h.pds.sessionFor(testDID)

			results := make(chan error, submits)
			for range submits {
				go func() { results <- tc.submit(h, session) }()
			}

			// Wait until every submit is either parked in the PDS or has
			// returned, so all admission decisions are made before any PDS
			// answer can record a failure.
			var errs []error
			parked := 0
			deadline := time.After(10 * time.Second)
			for parked+len(errs) < submits {
				select {
				case <-hold.held:
					parked++
				case err := <-results:
					errs = append(errs, err)
				case <-deadline:
					close(hold.release)
					t.Fatalf("submits did not settle: %d parked in the PDS, %d returned, of %d", parked, len(errs), submits)
				}
			}
			close(hold.release)
			for len(errs) < submits {
				errs = append(errs, <-results)
			}

			assert.LessOrEqual(t, len(h.pds.requestsTo(tc.path)), maxFailedAttempts, "PDS requests while %d submits ran at once", submits)
			for _, err := range errs {
				if !errors.Is(err, ErrAttemptLimit) {
					require.ErrorIs(t, err, tc.wantErr)
				}
			}
			assert.True(t, h.pds.accountExists(testDID))
			assert.Empty(t, h.eraser.erased())
		})
	}
}

// S5
func TestDeleteAccount_HappyPath(t *testing.T) {
	h := newHarness(t)

	err := h.service.DeleteAccount(context.Background(), h.pds.sessionFor(testDID), testPassword, testCode)
	require.NoError(t, err)

	deletes := h.pds.requestsTo(pathDeleteAccount)
	require.Len(t, deletes, 1)
	assert.Equal(t, testDID, deletes[0].body["did"])
	assert.Equal(t, testPassword, deletes[0].body["password"])
	assert.Equal(t, testCode, deletes[0].body["token"])
	assert.False(t, h.pds.accountExists(testDID))
	assert.Equal(t, []string{testDID}, h.eraser.erased())
	assert.Empty(t, h.pds.requestsTo(pathCreateSession), "step 2 opens no session")
}

// A user who already holds a code can still submit step 2 when the email
// budget is exhausted: step 2 sends no email and spends no budget.
func TestDeleteAccount_BudgetExhaustedStillDeletes(t *testing.T) {
	h := newHarness(t)
	h.budget.err = emailbudget.ErrDailyBudgetExhausted

	err := h.service.DeleteAccount(context.Background(), h.pds.sessionFor(testDID), testPassword, testCode)
	require.NoError(t, err)

	assert.False(t, h.pds.accountExists(testDID))
	assert.Equal(t, []string{testDID}, h.eraser.erased())
	assert.Empty(t, h.budget.allSpends())
	assert.Empty(t, h.pds.requestsTo(pathRequestAccountDelete))
}

func TestDeleteAccount_Refusals(t *testing.T) {
	tests := []struct {
		name     string
		password string
		code     string
		setup    func(h *harness)
		wantErr  error
	}{
		{name: "invalid_code", password: testPassword, code: wrongCode, setup: func(*harness) {}, wantErr: ErrInvalidCode},
		{name: "expired_code", password: testPassword, code: testCode, setup: func(h *harness) {
			h.pds.set(func(p *fakePDS) { p.codeExpired = true })
		}, wantErr: ErrInvalidCode},
		{name: "wrong_password", password: wrongPassword, code: testCode, setup: func(*harness) {}, wantErr: ErrWrongPassword},
		{name: "invalid_request_other_than_account_not_found", password: testPassword, code: testCode, setup: func(h *harness) {
			h.pds.set(func(p *fakePDS) {
				p.deleteAccountErr = &xrpcError{http.StatusBadRequest, "InvalidRequest", "Invalid password length."}
			})
		}, wantErr: errAnyFailure},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			tc.setup(h)

			err := h.service.DeleteAccount(context.Background(), h.pds.sessionFor(testDID), tc.password, tc.code)
			assertErr(t, tc.wantErr, err)

			assert.Len(t, h.pds.requestsTo(pathDeleteAccount), 1)
			assert.Empty(t, h.pds.requestsTo(pathCreateSession))
			assert.True(t, h.pds.accountExists(testDID))
			assert.Empty(t, h.eraser.erased())
		})
	}
}

// S6
func TestDeleteAccount_AccountAlreadyGoneErases(t *testing.T) {
	h := newHarness(t)
	h.pds.set(func(p *fakePDS) { p.accounts[testDID].exists = false })

	err := h.service.DeleteAccount(context.Background(), h.pds.sessionFor(testDID), testPassword, testCode)
	require.NoError(t, err)
	assert.Len(t, h.pds.requestsTo(pathDeleteAccount), 1)
	assert.Equal(t, []string{testDID}, h.eraser.erased())
}

func TestDeleteAccount_GoneAndUserNotFoundIsDone(t *testing.T) {
	h := newHarness(t)
	h.pds.set(func(p *fakePDS) { p.accounts[testDID].exists = false })
	h.eraser.errs = []error{users.ErrUserNotFound}

	err := h.service.DeleteAccount(context.Background(), h.pds.sessionFor(testDID), testPassword, testCode)
	require.NoError(t, err)
	assert.Equal(t, []string{testDID}, h.eraser.erased())
}

func TestDeleteAccount_CommittedThen503RetryErases(t *testing.T) {
	h := newHarness(t)
	h.pds.set(func(p *fakePDS) {
		p.afterCommitErr = &xrpcError{http.StatusServiceUnavailable, "ServiceUnavailable", "Service Unavailable"}
	})
	session := h.pds.sessionFor(testDID)

	err := h.service.DeleteAccount(context.Background(), session, testPassword, testCode)
	require.Error(t, err)
	assert.Len(t, h.pds.requestsTo(pathDeleteAccount), 1)
	assert.False(t, h.pds.accountExists(testDID))
	assert.Empty(t, h.eraser.erased(), "no erasure when the PDS answer is a failure")

	err = h.service.DeleteAccount(context.Background(), session, testPassword, testCode)
	require.NoError(t, err)
	assert.Len(t, h.pds.requestsTo(pathDeleteAccount), 2)
	assert.Equal(t, []string{testDID}, h.eraser.erased())
	assert.Empty(t, h.pds.requestsTo(pathCreateSession))
}

func TestDeleteAccount_CommittedThenCancelledRetryErases(t *testing.T) {
	h := newHarness(t)
	committed := make(chan struct{})
	h.pds.set(func(p *fakePDS) { p.deleteCommitted = committed })
	session := h.pds.sessionFor(testDID)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- h.service.DeleteAccount(ctx, session, testPassword, testCode) }()

	select {
	case <-committed:
		cancel()
	case err := <-result:
		t.Fatalf("DeleteAccount returned %v before the PDS committed the deletion", err)
	}
	select {
	case err := <-result:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("DeleteAccount did not return after its context was cancelled")
	}
	assert.Empty(t, h.eraser.erased(), "no erasure when the PDS call did not complete")

	err := h.service.DeleteAccount(context.Background(), session, testPassword, testCode)
	require.NoError(t, err)
	assert.Len(t, h.pds.requestsTo(pathDeleteAccount), 2)
	assert.Equal(t, []string{testDID}, h.eraser.erased())
}

func TestDeleteAccount_EraserFailureThenRetry(t *testing.T) {
	h := newHarness(t)
	h.eraser.errs = []error{errors.New("database unavailable")}
	session := h.pds.sessionFor(testDID)

	err := h.service.DeleteAccount(context.Background(), session, testPassword, testCode)
	require.ErrorIs(t, err, ErrErasureIncomplete, "a post-commit erasure failure is distinguishable from a PDS failure")
	assert.False(t, h.pds.accountExists(testDID))
	assert.Equal(t, []string{testDID}, h.eraser.erased())

	err = h.service.DeleteAccount(context.Background(), session, testPassword, testCode)
	require.NoError(t, err)
	assert.Len(t, h.pds.requestsTo(pathDeleteAccount), 2)
	assert.Equal(t, []string{testDID, testDID}, h.eraser.erased())
}

// S7
func TestSecretsNeverInLogsOrErrors(t *testing.T) {
	requestCode := func(password string) func(*harness, context.Context) error {
		return func(h *harness, ctx context.Context) error {
			return h.service.RequestCode(ctx, h.pds.sessionFor(testDID), password)
		}
	}
	deleteAccount := func(password, code string) func(*harness, context.Context) error {
		return func(h *harness, ctx context.Context) error {
			return h.service.DeleteAccount(ctx, h.pds.sessionFor(testDID), password, code)
		}
	}
	noSetup := func(*harness) {}
	tests := []struct {
		name    string
		setup   func(h *harness)
		call    func(h *harness, ctx context.Context) error
		wantErr error
	}{
		{name: "request_code_ok", setup: noSetup, call: requestCode(testPassword), wantErr: nil},
		{name: "request_code_wrong_password", setup: noSetup, call: requestCode(wrongPassword), wantErr: ErrWrongPassword},
		{name: "request_code_app_password", setup: func(h *harness) {
			h.pds.set(func(p *fakePDS) { p.appPasswordScope = true })
		}, call: requestCode(testPassword), wantErr: ErrAppPassword},
		{name: "request_code_pds_500", setup: func(h *harness) {
			h.pds.set(func(p *fakePDS) {
				p.requestDeleteErr = &xrpcError{http.StatusInternalServerError, "InternalServerError", "Internal Server Error"}
			})
		}, call: requestCode(testPassword), wantErr: errAnyFailure},
		{name: "request_code_rate_limited", setup: func(h *harness) {
			h.pds.set(func(p *fakePDS) {
				p.requestDeleteErr = &xrpcError{http.StatusTooManyRequests, "RateLimitExceeded", "Rate Limit Exceeded"}
			})
		}, call: requestCode(testPassword), wantErr: ErrEmailRateLimited},
		{name: "request_code_budget_exhausted", setup: func(h *harness) {
			h.budget.err = emailbudget.ErrDailyBudgetExhausted
		}, call: requestCode(testPassword), wantErr: emailbudget.ErrDailyBudgetExhausted},
		{name: "delete_ok", setup: noSetup, call: deleteAccount(testPassword, testCode), wantErr: nil},
		{name: "delete_invalid_code", setup: noSetup, call: deleteAccount(testPassword, wrongCode), wantErr: ErrInvalidCode},
		{name: "delete_wrong_password", setup: noSetup, call: deleteAccount(wrongPassword, testCode), wantErr: ErrWrongPassword},
		{name: "delete_committed_then_503", setup: func(h *harness) {
			h.pds.set(func(p *fakePDS) {
				p.afterCommitErr = &xrpcError{http.StatusServiceUnavailable, "ServiceUnavailable", "Service Unavailable"}
			})
		}, call: deleteAccount(testPassword, testCode), wantErr: errAnyFailure},
		{name: "delete_eraser_failure", setup: func(h *harness) {
			h.eraser.errs = []error{errors.New("database unavailable")}
		}, call: deleteAccount(testPassword, testCode), wantErr: errAnyFailure},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureLogs(t)
			h := newHarness(t)
			tc.setup(h)

			err := tc.call(h, context.Background())
			assertErr(t, tc.wantErr, err)
			require.NotEmpty(t, h.pds.allRequests(), "the call must reach the PDS carrying the secrets")

			secrets := append([]string{testPassword, testCode, wrongPassword, wrongCode}, h.pds.issuedTokens()...)
			for _, secret := range secrets {
				assert.NotContains(t, logged.String(), secret)
				if err != nil {
					assert.NotContains(t, err.Error(), secret)
				}
			}
		})
	}
}

// S8
func TestCovesHosted_ProductionConfig(t *testing.T) {
	service := NewService(prodIsCovesPDS, &fakeBudget{}, &fakeEraser{})
	tests := []struct {
		hostURL string
		want    bool
	}{
		{hostURL: "https://pds.coves.me", want: true},
		{hostURL: "https://coves.me", want: true},
		{hostURL: "https://bsky.social", want: false}, // coves:allow-public-host: non-Coves PDS host matched as a string, never dialled
	}
	for _, tc := range tests {
		t.Run(tc.hostURL, func(t *testing.T) {
			session := &oauth.ClientSessionData{AccountDID: syntax.DID(testDID), SessionID: "s", HostURL: tc.hostURL}
			assert.Equal(t, tc.want, service.CovesHosted(session))
		})
	}
}

func TestNotCovesHosted_RefusedWithoutPDSRequest(t *testing.T) {
	tests := []struct {
		name    string
		hostURL func(h *harness) string
		call    func(s *Service, session *oauth.ClientSessionData) error
	}{
		{
			name:    "request_code_bsky_social",
			hostURL: func(*harness) string { return "https://bsky.social" }, // coves:allow-public-host: non-Coves PDS host matched as a string, never dialled
			call: func(s *Service, session *oauth.ClientSessionData) error {
				return s.RequestCode(context.Background(), session, testPassword)
			},
		},
		{
			name:    "delete_account_bsky_social",
			hostURL: func(*harness) string { return "https://bsky.social" }, // coves:allow-public-host: non-Coves PDS host matched as a string, never dialled
			call: func(s *Service, session *oauth.ClientSessionData) error {
				return s.DeleteAccount(context.Background(), session, testPassword, testCode)
			},
		},
		{
			name:    "request_code_non_coves_reachable_pds",
			hostURL: func(h *harness) string { return h.pds.server.URL },
			call: func(s *Service, session *oauth.ClientSessionData) error {
				return s.RequestCode(context.Background(), session, testPassword)
			},
		},
		{
			name:    "delete_account_non_coves_reachable_pds",
			hostURL: func(h *harness) string { return h.pds.server.URL },
			call: func(s *Service, session *oauth.ClientSessionData) error {
				return s.DeleteAccount(context.Background(), session, testPassword, testCode)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			service := NewService(prodIsCovesPDS, h.budget, h.eraser, WithClock(h.clock.Now), WithPrivateHostsAllowed())
			session := &oauth.ClientSessionData{AccountDID: syntax.DID(testDID), SessionID: "s", HostURL: tc.hostURL(h)}

			err := tc.call(service, session)
			require.ErrorIs(t, err, ErrNotCovesHosted)
			assert.Empty(t, h.pds.allRequests())
			assert.Empty(t, h.budget.allSpends())
			assert.Empty(t, h.eraser.erased())
		})
	}
}

// panickingTransport panics on every request while armed and otherwise
// passes requests to next.
type panickingTransport struct {
	next  http.RoundTripper
	armed bool
}

func (p *panickingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if p.armed {
		panic("fake PDS transport panic")
	}
	return p.next.RoundTrip(r)
}

// A panic during the PDS call (net/http recovers handler panics) must release
// the attempt slot without counting a failure, so maxFailedAttempts panics do
// not lock the DID out.
func TestAttemptLimit_PanicReleasesSlot(t *testing.T) {
	tests := []struct {
		name string
		call func(h *harness) error
	}{
		{"RequestCode", func(h *harness) error {
			return h.service.RequestCode(context.Background(), h.pds.sessionFor(testDID), testPassword)
		}},
		{"DeleteAccount", func(h *harness) error {
			return h.service.DeleteAccount(context.Background(), h.pds.sessionFor(testDID), testPassword, testCode)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			transport := &panickingTransport{next: h.service.httpClient.Transport, armed: true}
			if transport.next == nil {
				transport.next = http.DefaultTransport
			}
			h.service.httpClient.Transport = transport

			for attempt := 0; attempt < maxFailedAttempts; attempt++ {
				require.Panics(t, func() { _ = tt.call(h) }, "attempt %d", attempt+1)
			}

			transport.armed = false
			require.NoError(t, tt.call(h), "an attempt after the panics is admitted")
		})
	}
}
