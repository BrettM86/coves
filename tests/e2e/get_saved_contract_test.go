//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"Coves/tests/testkit"
)

func TestGetSavedRequiresConsent(t *testing.T) {
	p := newPipeline(t)
	account := p.IndexedAccount(t, "svd")
	client := p.AppView.As(p.AppView.SignIn(t, account))
	ctx, cancel := context.WithTimeout(t.Context(), contractBudget)
	defer cancel()
	err := client.Query(ctx, "social.coves.actor.getSaved", nil, nil)
	var status *testkit.StatusError
	require.ErrorAs(t, err, &status)
	require.Equal(t, 4, status.StatusCode/100)
	require.Equal(t, "ConsentRequired", status.XRPCError)
	require.Equal(t, []string{"private, no-store"}, status.Header.Values("Cache-Control"))
	var body map[string]string
	require.NoError(t, json.Unmarshal([]byte(status.Body), &body))
	delete(body, "error")
	delete(body, "message")
	require.Empty(t, body)
}
