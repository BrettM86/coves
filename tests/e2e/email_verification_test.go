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

// TestE2E_EmailVerificationThroughTheAppView is the acceptance contract for
// social.coves.actor.requestEmailVerification and confirmEmailVerification: an
// unverified account on this instance's PDS, signed in with real OAuth, asks
// the AppView for a verification code, confirms it, and /api/me reports the
// email method as verified.
func TestE2E_EmailVerificationThroughTheAppView(t *testing.T) {
	appView := testkit.NewAppView(t, testkit.WithAppViewClientIP(testkit.SyntheticClientIP("email-verification/happy")))

	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	pds := testkit.NewPDS(t)
	label := testkit.UniqueIDWithPrefix(t, "emailverify")
	email := label + "@email-verification.test"
	// Created directly on this instance's PDS: an account made through the
	// AppView's createAccount is already verified by its sign-up code.
	account := pds.CreateAccount(t, testkit.WithHandle(pds.Endpoint.Handle(label)), testkit.WithEmail(email))
	handle := account.Handle

	// Signing in indexes the account; nothing else announces a PDS-made
	// account to the AppView here.
	viewer := appView.As(appView.SignIn(t, account))

	testkit.WaitFor(t, contractBudget, func() (bool, error) {
		var profile struct {
			DID string `json:"did"`
		}
		if err := appView.Query(ctx, "social.coves.actor.getProfile", url.Values{"actor": {account.DID}}, &profile); err != nil {
			return false, nil
		}
		return profile.DID == account.DID, nil
	},
		testkit.WithPollInterval(contractPollInterval),
		testkit.WithDescription("social.coves.actor.getProfile to serve the created account %s", account.DID))

	var before map[string]any
	require.NoError(t, viewer.Get(ctx, "/api/me", &before), "GET /api/me before verification")
	require.Equal(t, account.DID, before["did"], "/api/me must identify the signed-in account")
	require.Contains(t, before, "verifiedMethods", "/api/me must report verifiedMethods for a Coves-hosted account")
	assert.Equal(t, []any{}, before["verifiedMethods"], "a new account has no verified methods")
	assert.NotContains(t, before, "emailConfirmed", "/api/me must not report emailConfirmed")

	var requested map[string]any
	require.NoError(t, viewer.Procedure(ctx, "social.coves.actor.requestEmailVerification", nil, &requested),
		"social.coves.actor.requestEmailVerification for %s", handle)
	assert.Empty(t, requested, "requestEmailVerification answers {}")

	code, _ := testkit.NewMailbox(testkit.Endpoints().MailCatcher.BaseURL).AwaitSignupCode(t, email)
	require.Len(t, code, 6, "the verification email carries a six-digit code")

	var confirmed map[string]any
	require.NoError(t, viewer.Procedure(ctx, "social.coves.actor.confirmEmailVerification", map[string]string{
		"code": code,
	}, &confirmed), "social.coves.actor.confirmEmailVerification with the mailed code for %s", handle)
	assert.Empty(t, confirmed, "confirmEmailVerification answers {}")

	var after map[string]any
	require.NoError(t, viewer.Get(ctx, "/api/me", &after), "GET /api/me after verification")
	assert.Equal(t, []any{"email"}, after["verifiedMethods"], "/api/me must report the email method verified")
	assert.NotContains(t, after, "emailConfirmed", "/api/me must not report emailConfirmed")
}
