//go:build dev

package oauth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// B8: with the dev resolver, a mobile login whose auth request cannot be saved
// fails instead of sending the browser to the PDS.
func TestHandleMobileLogin_DevAuthRequestSaveFailureStopsProviderNavigation(t *testing.T) {
	for _, saveFails := range []bool{false, true} {
		name := "auth request saved"
		if saveFails {
			name = "auth request save fails"
		}
		t.Run(name, func(t *testing.T) {
			handler, recording, _, _ := newCompletionHandler(t)
			handler.client.Config.DevMode = true
			handler.devAuthResolver = &DevAuthResolver{Client: handler.client.ClientApp.Client}
			store := attachDiagnosticStore(handler, recording)
			if saveFails {
				store.authSaveError = errors.New("auth request insert failed")
			}

			response := httptest.NewRecorder()
			handler.HandleMobileLogin(response, httptest.NewRequest(http.MethodGet, handler.client.Config.PublicURL+"/oauth/mobile/login?"+url.Values{"did": {completionDID}, "redirect_uri": {"social.coves:/callback"}}.Encode(), nil))

			location := response.Header().Get("Location")
			if !saveFails {
				require.Equal(t, http.StatusFound, response.Code, response.Body.String())
				require.Contains(t, location, "/authorize", "a saved dev login must redirect to the PDS")
				return
			}
			assert.False(t, strings.Contains(location, "/authorize"), "a failed auth request save must not redirect to the PDS")
			assert.NotContains(t, response.Body.String(), "/authorize")
		})
	}
}
