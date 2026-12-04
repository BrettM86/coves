//go:build e2e

package e2e

import (
	"context"
	"net/url"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestE2E_CreateHostedAccount is the acceptance contract for
// social.coves.actor.createAccount: an unauthenticated client asks for a
// sign-up email code, reads the mailed code, and creates an account on this
// instance's PDS through the AppView with the signup ticket and the code. It
// gets back only the DID and handle, and the account, signed in with real
// OAuth, already reports the email method as verified.
func TestE2E_CreateHostedAccount(t *testing.T) {
	appView := testkit.NewAppView(t, testkit.WithAppViewClientIP(testkit.SyntheticClientIP("create-account/ticket-happy")))
	pds := testkit.NewPDS(t)

	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	label := testkit.UniqueID(t)
	handle := label + ".coves.social"
	email := label + "@create-account.test"
	const password = "e2e-create-account-pw"

	var requested struct {
		SignupTicket string `json:"signupTicket"`
		Verification string `json:"verification"`
	}
	require.NoError(t, appView.Procedure(ctx, "social.coves.actor.requestSignupEmailCode", map[string]string{
		"email":          email,
		"turnstileToken": "e2e-turnstile",
	}, &requested), "social.coves.actor.requestSignupEmailCode")
	require.NotEmpty(t, requested.SignupTicket, "requestSignupEmailCode returned no signup ticket")
	require.Equal(t, "codeSent", requested.Verification, "requestSignupEmailCode verification")

	code, _ := testkit.NewMailbox(testkit.Endpoints().MailCatcher.BaseURL).AwaitSignupCode(t, email)
	require.Len(t, code, 6, "the signup email carries a six-digit code")

	var created map[string]any
	require.NoError(t, appView.Procedure(ctx, "social.coves.actor.createAccount", map[string]string{
		"handle":               handle,
		"email":                email,
		"password":             password,
		"acceptedTermsVersion": "2026-11-14",
		"signupTicket":         requested.SignupTicket,
		"emailCode":            code,
	}, &created), "social.coves.actor.createAccount for %s", handle)

	require.Len(t, created, 2, "createAccount must return exactly did and handle, got %v", created)
	did, _ := created["did"].(string)
	require.NotEmpty(t, did, "createAccount response has no did: %v", created)
	assert.Equal(t, handle, created["handle"], "createAccount response handle")

	var resolved struct {
		DID string `json:"did"`
	}
	require.NoError(t, pds.Anon.Query(ctx, "com.atproto.identity.resolveHandle",
		url.Values{"handle": {handle}}, &resolved), "com.atproto.identity.resolveHandle for %s", handle)
	assert.Equal(t, did, resolved.DID, "the PDS resolves the new handle to the returned DID")

	var profile struct {
		DID    string `json:"did"`
		Handle string `json:"handle"`
	}
	testkit.WaitFor(t, contractBudget, func() (bool, error) {
		profile.DID, profile.Handle = "", ""
		if err := appView.Query(ctx, "social.coves.actor.getProfile", url.Values{"actor": {did}}, &profile); err != nil {
			return false, nil
		}
		return profile.DID == did, nil
	},
		testkit.WithPollInterval(contractPollInterval),
		testkit.WithDescription("social.coves.actor.getProfile to serve the created account %s", did))
	assert.Equal(t, handle, profile.Handle, "getProfile handle for the created account")

	token, err := appView.SignInE(ctx, handle, password)
	require.NoError(t, err, "signing %s in through the AppView's OAuth web flow", handle)

	var me map[string]any
	require.NoError(t, appView.As(token).Get(ctx, "/api/me", &me), "GET /api/me for the created account")
	require.Equal(t, did, me["did"], "/api/me must identify the created account")
	assert.Equal(t, []any{"email"}, me["verifiedMethods"], "an account created with a verified code reports the email method verified")
}
