//go:build integration

package users_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/signupemail"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// acceptingSignupTickets is a ticket store that accepts every ticket as a
// skipped (unverified) one and every claim and release.
type acceptingSignupTickets struct{}

func (acceptingSignupTickets) Check(context.Context, string, string, *string) (bool, error) {
	return false, nil
}
func (acceptingSignupTickets) Claim(context.Context, string) error   { return nil }
func (acceptingSignupTickets) Release(context.Context, string) error { return nil }

// startHostedAccountPDS is a fake PDS that mints an invite, creates the
// account it is asked for under did, and accepts the verification request.
// When creates is not nil it counts the createAccount calls.
func startHostedAccountPDS(t *testing.T, did string, creates *atomic.Int32) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/xrpc/com.atproto.server.createInviteCode":
			_, _ = w.Write([]byte(`{"code":"integration-invite-code"}`))
		case "/xrpc/com.atproto.server.createAccount":
			if creates != nil {
				creates.Add(1)
			}
			body, _ := io.ReadAll(r.Body)
			var in struct {
				Handle string `json:"handle"`
			}
			_ = json.Unmarshal(body, &in)
			_, _ = fmt.Fprintf(w, `{"did":%q,"handle":%q,"accessJwt":"integration-access","refreshJwt":"integration-refresh"}`,
				did, in.Handle)
		case "/xrpc/com.atproto.server.requestEmailConfirmation":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"MethodNotImplemented"}`))
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// TestCreateHostedAccount_PersistsAcceptedTerms drives the real service over
// the real repository: the accepted terms version and time must land on the
// users row in the same write that creates it.
func TestCreateHostedAccount_PersistsAcceptedTerms(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()

	label := testkit.UniqueID(t)
	did := "did:plc:" + label
	handle := label + ".coves.social"
	pds := startHostedAccountPDS(t, did, nil)

	userRepo := postgres.NewUserRepository(db)
	resolver := identity.NewResolver(db, identity.DefaultConfig())
	userService := users.NewUserService(userRepo, resolver, pds.URL, acceptingSignupTickets{}, "integration-admin-password",
		users.WithInstanceDomain("coves.social"))

	before := time.Now()
	resp, err := userService.CreateHostedAccount(ctx, users.CreateHostedAccountRequest{
		Handle:               handle,
		Email:                label + "@example.com",
		Password:             "integration-password-1",
		AcceptedTermsVersion: "2026-11-14",
		SignupTicket:         "integration-signup-ticket",
	})
	after := time.Now()
	require.NoError(t, err, "CreateHostedAccount")
	require.NotNil(t, resp, "CreateHostedAccount returned no response")
	assert.Equal(t, did, resp.DID)
	assert.Equal(t, handle, resp.Handle)

	got, err := userRepo.GetByDID(ctx, did)
	require.NoError(t, err, "GetByDID after CreateHostedAccount")
	assert.Equal(t, "2026-11-14", got.TermsVersion, "terms_version on the new users row")
	require.NotNil(t, got.TermsAcceptedAt, "terms_accepted_at on the new users row")
	accepted := *got.TermsAcceptedAt
	// Postgres keeps microseconds, so the bounds are truncated the same way.
	assert.False(t, accepted.Before(before.Truncate(time.Microsecond)),
		"terms_accepted_at %v is before the call started at %v", accepted, before)
	assert.False(t, accepted.After(after),
		"terms_accepted_at %v is after the call returned at %v", accepted, after)
}

// TestIndexing_LeavesAcceptedTermsUnchanged: neither the OAuth-login door,
// the firehose door, nor a handle change (the identity-event path) may touch
// the terms the account accepted at signup.
func TestIndexing_LeavesAcceptedTermsUnchanged(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx := context.Background()

	userRepo := postgres.NewUserRepository(db)
	resolver := identity.NewResolver(db, identity.DefaultConfig())
	userService := users.NewUserService(userRepo, resolver, testPDSURL(), nil, "")

	label := testkit.UniqueIDWithPrefix(t, "keepterms")
	did := "did:plc:" + label
	acceptedAt := time.Date(2026, time.November, 14, 9, 15, 0, 0, time.UTC)

	_, err := userRepo.CreateAccountWithTerms(ctx, &users.User{
		DID:    did,
		Handle: label + ".test.coves.dev",
		PDSURL: testPDSURL(),
	}, "2026-11-14", acceptedAt, false)
	require.NoError(t, err, "seeding the row with accepted terms")
	seeded, err := userRepo.GetByDID(ctx, did)
	require.NoError(t, err, "reading the seeded row")
	require.Equal(t, "2026-11-14", seeded.TermsVersion, "seed precondition: terms_version")
	require.NotNil(t, seeded.TermsAcceptedAt, "seed precondition: terms_accepted_at")

	assertTermsUnchanged := func(step string) *users.User {
		t.Helper()
		got, err := userRepo.GetByDID(ctx, did)
		require.NoError(t, err, "GetByDID after %s", step)
		assert.Equal(t, "2026-11-14", got.TermsVersion, "%s changed terms_version", step)
		if assert.NotNil(t, got.TermsAcceptedAt, "%s cleared terms_accepted_at", step) {
			assert.True(t, got.TermsAcceptedAt.Equal(acceptedAt),
				"%s changed terms_accepted_at from %v to %v", step, acceptedAt, got.TermsAcceptedAt)
		}
		return got
	}

	steps := []struct {
		name   string
		handle string
		index  func(ctx context.Context, did, handle, pdsURL string) error
	}{
		{name: "OAuth login (IndexAuthenticatedUser)", handle: label + "-login.test.coves.dev", index: userService.IndexAuthenticatedUser},
		{name: "firehose (IndexUser)", handle: label + "-fire.test.coves.dev", index: userService.IndexUser},
	}
	for _, step := range steps {
		require.NoError(t, step.index(ctx, did, step.handle, testPDSURL()), step.name)
		assertTermsUnchanged(step.name)
	}

	newHandle := label + "-moved.test.coves.dev"
	_, err = userService.UpdateHandle(ctx, did, newHandle)
	require.NoError(t, err, "UpdateHandle")
	got := assertTermsUnchanged("handle change (UpdateHandle)")
	assert.Equal(t, newHandle, got.Handle, "UpdateHandle must apply the handle change")
}

// checkBarrierTickets passes every call to the real redeemer, but holds each
// Check until every expected caller has checked, so concurrent sign-ups all
// pass Check before any of them claims.
type checkBarrierTickets struct {
	*signupemail.TicketRedeemer
	checked    sync.WaitGroup
	allChecked chan struct{}
}

func newCheckBarrierTickets(redeemer *signupemail.TicketRedeemer, callers int) *checkBarrierTickets {
	b := &checkBarrierTickets{TicketRedeemer: redeemer, allChecked: make(chan struct{})}
	b.checked.Add(callers)
	go func() {
		b.checked.Wait()
		close(b.allChecked)
	}()
	return b
}

func (b *checkBarrierTickets) Check(ctx context.Context, ticket, email string, code *string) (bool, error) {
	verified, err := b.TicketRedeemer.Check(ctx, ticket, email, code)
	b.checked.Done()
	select {
	case <-b.allChecked:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	return verified, err
}

// B6: two sign-ups racing on one ticket with the correct code both pass
// Check, but only one claims it: exactly one account reaches the PDS, the
// other call fails with ErrInvalidTicket, and the ticket is used.
func TestCreateHostedAccount_ConcurrentSignupsOnOneTicket(t *testing.T) {
	t.Parallel()

	db := testkit.DB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	ticketRepo := postgres.NewSignupEmailTicketRepository(db)
	codeHash := "b9c6af9a4396b8c92c09cde9ac71d47aade63c73da4847ec3593b85414c8d16d"
	require.NoError(t, ticketRepo.Create(ctx, signupemail.Ticket{
		TicketHash: "9542e81ae7eb276f7cef6f7c06257dcfbf8ca80bf9f5c4f73821f3f9ec36a205",
		EmailHash:  "c50e3d5af42bc720ab3adf95eac275a99f8324917ab691c0c7b27297282d77e2",
		CodeHash:   &codeHash,
		ExpiresAt:  time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC),
	}), "seeding the sent ticket")
	now := func() time.Time { return time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) }
	tickets := newCheckBarrierTickets(
		signupemail.NewTicketRedeemer(ticketRepo, "signup-test-cursor-secret-0123456789", now), 2)

	label := testkit.UniqueID(t)
	did := "did:plc:" + label
	var creates atomic.Int32
	pds := startHostedAccountPDS(t, did, &creates)

	userService := users.NewUserService(postgres.NewUserRepository(db), identity.NewResolver(db, identity.DefaultConfig()),
		pds.URL, tickets, "integration-admin-password", users.WithInstanceDomain("coves.social"))

	code := "042917"
	request := users.CreateHostedAccountRequest{
		Handle:               label + ".coves.social",
		Email:                "new.member@example.com",
		Password:             "integration-password-1",
		AcceptedTermsVersion: "2026-11-14",
		SignupTicket:         "dGlja2V0LW9uZS0wMTIzNDU2Nzg5YWJjZGVmZ2hpams",
		EmailCode:            &code,
	}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := userService.CreateHostedAccount(ctx, request)
			results <- err
		}()
	}

	var succeeded, invalidTicket int
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, signupemail.ErrInvalidTicket):
			invalidTicket++
		default:
			t.Errorf("unexpected CreateHostedAccount error: %v", err)
		}
	}
	assert.Equal(t, int32(1), creates.Load(), "exactly one account reaches the PDS")
	assert.Equal(t, 1, succeeded, "exactly one sign-up succeeds")
	assert.Equal(t, 1, invalidTicket, "the other sign-up fails with ErrInvalidTicket")

	var usedAt sql.NullTime
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT used_at FROM signup_email_tickets WHERE ticket_hash = $1`,
		"9542e81ae7eb276f7cef6f7c06257dcfbf8ca80bf9f5c4f73821f3f9ec36a205").Scan(&usedAt))
	require.True(t, usedAt.Valid, "the ticket is used after the race")
	assert.True(t, usedAt.Time.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)), "used_at = %v", usedAt.Time)
}
