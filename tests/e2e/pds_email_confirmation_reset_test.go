//go:build e2e

package e2e

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// The CI PDS requires invite codes as production does, so every account the
// hermetic tier creates proves testkit's CreateAccount mints one.
//
// Hermetic stack only: the dev PDS stays invites-off, so `make test-e2e-dev`
// excludes this test by name (the Makefile's -skip list), not by a t.Skip.
func TestCIPDSRequiresInviteCodes(t *testing.T) {
	pds := testkit.NewPDS(t)

	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	var server struct {
		InviteCodeRequired bool `json:"inviteCodeRequired"`
	}
	require.NoError(t, pds.Anon.Query(ctx, "com.atproto.server.describeServer", nil, &server),
		"com.atproto.server.describeServer on the CI PDS")
	require.True(t, server.InviteCodeRequired,
		"the CI PDS must require invite codes as production does; check PDS_INVITE_REQUIRED in docker-compose.ci.yml")
}

// The PDS email contract: the stack's PDS sends real email to the stack's mail
// catcher, and the codes in it work. Runs on both the hermetic and dev stacks.
//
// Confirmation and password reset share one test and one Mailbox: the mailbox
// remembers which messages it has handed back, so the reset code it returns
// cannot be the confirmation code read a second time.
func TestPDSEmailConfirmationAndPasswordReset(t *testing.T) {
	pds := testkit.NewPDS(t)

	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	account := pds.CreateAccount(t, testkit.WithHandlePrefix("mail"))
	mailbox := testkit.NewMailbox(testkit.Endpoints().MailCatcher.BaseURL)
	require.NotNil(t, mailbox, "testkit.NewMailbox returned nil")

	// Given a fresh account, when it asks its PDS for an email confirmation,
	// then the catcher receives a code that confirmEmail accepts.
	require.NoError(t,
		account.XRPC().Procedure(ctx, "com.atproto.server.requestEmailConfirmation", nil, nil),
		"com.atproto.server.requestEmailConfirmation for %s", account.Handle)
	confirmation := mailbox.AwaitCode(t, account.Email)
	require.NotEmpty(t, confirmation, "no confirmation code was read from the mail catcher for %s", account.Email)
	require.NoError(t,
		account.XRPC().Procedure(ctx, "com.atproto.server.confirmEmail", map[string]string{
			"email": account.Email,
			"token": confirmation,
		}, nil),
		"com.atproto.server.confirmEmail with the code mailed to %s", account.Email)

	var session struct {
		EmailConfirmed bool `json:"emailConfirmed"`
	}
	require.NoError(t, account.XRPC().Query(ctx, "com.atproto.server.getSession", nil, &session),
		"com.atproto.server.getSession for %s", account.Handle)
	require.True(t, session.EmailConfirmed, "getSession must report emailConfirmed after confirmEmail")

	// When the account requests a password reset and uses the mailed code,
	// then the new password opens a session and the old one does not.
	require.NoError(t,
		pds.Anon.Procedure(ctx, "com.atproto.server.requestPasswordReset", map[string]string{
			"email": account.Email,
		}, nil),
		"com.atproto.server.requestPasswordReset for %s", account.Email)
	reset := mailbox.AwaitCode(t, account.Email)
	require.NotEmpty(t, reset, "no password reset code was read from the mail catcher for %s", account.Email)
	require.NotEqual(t, confirmation, reset, "the reset code must come from a new message, not the confirmation email")

	const newPassword = "test-password-reset-456"
	require.NoError(t,
		pds.Anon.Procedure(ctx, "com.atproto.server.resetPassword", map[string]string{
			"token":    reset,
			"password": newPassword,
		}, nil),
		"com.atproto.server.resetPassword with the code mailed to %s", account.Email)

	renewed := pds.Login(t, account.Handle, newPassword)
	require.Equal(t, account.DID, renewed.DID, "a session with the new password must be for the same account")

	err := pds.Anon.Procedure(ctx, "com.atproto.server.createSession", map[string]string{
		"identifier": account.Handle,
		"password":   account.Password,
	}, nil)
	require.Error(t, err, "createSession with the old password must fail after resetPassword")
	var statusErr *testkit.StatusError
	require.True(t, errors.As(err, &statusErr), "createSession with the old password: want an XRPC error, got %v", err)
	require.Equal(t, http.StatusUnauthorized, statusErr.StatusCode, "createSession with the old password: %v", err)
	require.Equal(t, "AuthenticationRequired", statusErr.XRPCError, "createSession with the old password: %v", err)
}
