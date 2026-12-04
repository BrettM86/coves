//go:build e2e

package e2e

import (
	"context"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestE2E_RequestSignupEmailCode is the acceptance contract for
// social.coves.actor.requestSignupEmailCode: an unauthenticated client asks
// for a code for a fresh address, gets back a signup ticket with the code
// marked sent, and the AppView mails the address a six-digit code from the
// configured from-address.
func TestE2E_RequestSignupEmailCode(t *testing.T) {
	appView := testkit.NewAppView(t, testkit.WithAppViewClientIP(testkit.SyntheticClientIP("signup-email-code/happy")))

	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	email := testkit.UniqueID(t) + "@example.com"

	var resp struct {
		SignupTicket string `json:"signupTicket"`
		Verification string `json:"verification"`
	}
	require.NoError(t, appView.Procedure(ctx, "social.coves.actor.requestSignupEmailCode", map[string]string{
		"email":          email,
		"turnstileToken": "e2e-turnstile",
	}, &resp), "social.coves.actor.requestSignupEmailCode")

	assert.NotEmpty(t, resp.SignupTicket, "requestSignupEmailCode returned no signup ticket")
	assert.Equal(t, "codeSent", resp.Verification, "requestSignupEmailCode verification")

	code, from := testkit.NewMailbox(testkit.Endpoints().MailCatcher.BaseURL).AwaitSignupCode(t, email)
	assert.Len(t, code, 6, "the signup email carries a six-digit code")
	assert.Equal(t, "no-reply@coves.test", from, "the signup email's from-address")
}
