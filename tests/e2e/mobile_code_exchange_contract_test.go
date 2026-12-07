//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// TestMobileCodeExchangeContract pins the mobile sign-in end to end against the
// real AppView and PDS: a login started with a code challenge and an app state
// ends on a deep link that carries a one-time code and the app's state but no
// credential, and only the code plus its verifier buys the sealed session,
// exactly once.
//
// Values that are secrets (the code, the verifier, the sealed token) are only
// ever asserted through booleans or lengths, so a failure never prints one.
func TestMobileCodeExchangeContract(t *testing.T) {
	p := newPipeline(t)

	// Given an account the AppView has indexed through signup.
	account := p.IndexedAccount(t, "mobx")

	// When it signs in through the mobile flow with a challenge and app state.
	pkce := testkit.NewMobilePKCE(t)
	link := p.AppView.MobileSignIn(t, account, pkce)

	// Then the deep link is the app's callback, carrying a code and the app's
	// state and no credential.
	require.Equal(t, "social.coves", link.Scheme, "the callback page must open the app's deep link")
	require.Equal(t, "/callback", link.Path, "the callback page must open the app's callback path")
	query := link.Query()
	require.True(t, query.Get("code") != "", "the deep link must carry a one-time code")
	require.Equal(t, pkce.State, query.Get("state"), "the deep link must return the app's own state")
	for _, name := range []string{"token", "did", "session_id"} {
		require.False(t, query.Has(name), "the deep link must not carry %s", name)
	}

	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	// When the app redeems the code with its verifier.
	redeemed, err := p.AppView.RedeemMobileCodeE(ctx, query.Get("code"), pkce.Verifier)
	require.NoError(t, err, "redeeming the mobile code")

	// Then it receives a sealed session for that account.
	require.Equal(t, http.StatusOK, redeemed.Status, "redeeming a fresh code with its verifier must succeed (error %q)", redeemed.Error)
	require.True(t, redeemed.SealedToken != "", "the redemption must return a sealed_token")
	require.Equal(t, account.DID, redeemed.DID, "the redemption must name the signed-in account")

	// And RequireAuth accepts that sealed token as the account.
	var me struct {
		DID string `json:"did"`
	}
	require.NoError(t, p.AppView.As(redeemed.SealedToken).Get(ctx, "/api/me", &me),
		"GET /api/me with the redeemed sealed token must be accepted by RequireAuth")
	require.Equal(t, account.DID, me.DID, "/api/me must identify the signed-in account")

	// And the code cannot be redeemed a second time.
	replay, err := p.AppView.RedeemMobileCodeE(ctx, query.Get("code"), pkce.Verifier)
	require.NoError(t, err, "redeeming the mobile code a second time")
	require.Equal(t, http.StatusBadRequest, replay.Status, "a replayed code must be refused")
	require.Equal(t, "invalid_grant", replay.Error, "a replayed code must be refused as invalid_grant")
	require.False(t, replay.SealedToken != "", "a replayed code must not return a sealed_token")
}
