//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

func TestFreshAccountLocalSignIn(t *testing.T) {
	p := newPipeline(t)
	account := p.PDS.CreateAccount(t)
	ctx := context.Background()
	_, err := p.Profile(ctx, account.DID)
	var missing *testkit.StatusError
	require.ErrorAs(t, err, &missing, "PDS signup alone must not have indexed this account")
	require.Equal(t, http.StatusNotFound, missing.StatusCode)
	require.Equal(t, "ProfileNotFound", missing.XRPCError)

	p.AppView = p.AppView.As(p.AppView.SignIn(t, account))
	got, err := p.Profile(ctx, account.DID)
	require.NoError(t, err)
	require.Equal(t, account.DID, got.DID)
	require.Equal(t, account.Handle, got.Handle)
}
