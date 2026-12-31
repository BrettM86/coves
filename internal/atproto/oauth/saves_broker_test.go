package oauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"
)

func TestBrokerPublicClientNeverMints(t *testing.T) {
	f := newSavesFixture(t)
	discoveryGrant(t, f, f.Session(savesOwnerDID, "web", true), "private-access")
	due, err := f.Handler.SavesDiscoveryWork(t.Context())
	require.NoError(t, err)
	require.Len(t, due, 1)
	_, err = f.Handler.savesDelegation(t.Context(), due[0], func(context.Context, string, syntax.DID, SavesResourceRequest) (string, error) {
		t.Error("public client reached the provider")
		return "unexpected", nil
	})
	require.Error(t, err)
}

func TestBrokerRenewalUsesCurrentPrivateSession(t *testing.T) {
	f := newSavesFixture(t)
	key, err := atcrypto.GeneratePrivateKeyP256()
	require.NoError(t, err)
	require.NoError(t, f.Client.ClientApp.Config.SetClientSecret(key, "test-key"))
	resource := installDiscoveryResource(f, false)
	grant := discoveryGrant(t, f, f.Session(savesOwnerDID, "web", true), "private-access")
	ctx := t.Context()
	due, err := f.Handler.SavesDiscoveryWork(ctx)
	require.NoError(t, err)
	require.Len(t, due, 1)
	var previous, id string
	for _, token := range []string{"first-proof", "replacement-proof"} {
		proof, err := f.Handler.savesDelegation(ctx, due[0], func(ctx context.Context, host string, owner syntax.DID, send SavesResourceRequest) (string, error) {
			require.Equal(t, savesOwnerDID, owner.String())
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"/xrpc/com.atproto.space.getDelegationToken?space="+url.QueryEscape("at:space/"+savesOwnerDID+"/social.coves.feed.saves/self"), nil)
			require.NoError(t, err)
			resp, err := send(req)
			require.NoError(t, err)
			return token, resp.Body.Close()
		})
		require.NoError(t, err)
		require.Equal(t, token, proof.DelegationToken)
		require.NotEmpty(t, proof.GrantID)
		require.NotContains(t, proof.GrantID, grant)
		require.NotContains(t, proof.GrantID, "private-access")
		if id != "" {
			require.Equal(t, id, proof.GrantID)
		}
		parts := strings.Split(proof.ClientAttestation, ".")
		require.Len(t, parts, 3)
		claims, err := base64.RawURLEncoding.DecodeString(parts[1])
		require.NoError(t, err)
		var payload struct {
			Audience string `json:"aud"` // Indigo uses the singleton JWT representation.
			ID       string `json:"jti"`
		}
		require.NoError(t, json.Unmarshal(claims, &payload))
		require.Equal(t, savesOwnerDID+"#atproto_pds", payload.Audience)
		require.NotEmpty(t, payload.ID)
		require.NotEqual(t, previous, payload.ID)
		id, previous = proof.GrantID, payload.ID
	}
	require.Equal(t, []string{"DPoP private-access", "DPoP private-access"}, resource.calls())
}
