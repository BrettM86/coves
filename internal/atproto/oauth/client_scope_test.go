package oauth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// B1, B2: the client declares exactly its base scopes, in both the production
// metadata document and the dev localhost client ID.
func TestOAuthClient_DeclaresOnlyBaseScopes(t *testing.T) {
	t.Run("production client metadata document", func(t *testing.T) {
		config := guardTestConfig("https://plc.example.invalid", false)
		config.Scopes = []string{"atproto", "transition:generic"}
		client, err := NewOAuthClient(config, indigooauth.NewMemStore())
		require.NoError(t, err)

		response := httptest.NewRecorder()
		NewOAuthHandler(client, indigooauth.NewMemStore()).HandleClientMetadata(response, httptest.NewRequest(http.MethodGet, "/oauth-client-metadata.json", nil))
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var metadata struct {
			Scope string `json:"scope"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &metadata))
		assert.ElementsMatch(t, []string{"atproto", "transition:generic"}, strings.Fields(metadata.Scope))
		assert.Equal(t, []string{"atproto", "transition:generic"}, client.ClientApp.Config.Scopes)
	})

	t.Run("dev localhost client ID", func(t *testing.T) {
		config := guardTestConfig("https://plc.example.invalid", true)
		config.DevMode = true
		config.PublicURL = "http://127.0.0.1"
		config.Scopes = []string{"atproto", "transition:generic"}
		client, err := NewOAuthClient(config, indigooauth.NewMemStore())
		require.NoError(t, err)

		clientID, err := url.Parse(client.ClientApp.Config.ClientID)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"atproto", "transition:generic"}, strings.Fields(clientID.Query().Get("scope")))
		assert.Equal(t, []string{"atproto", "transition:generic"}, client.ClientApp.Config.Scopes)
	})
}
