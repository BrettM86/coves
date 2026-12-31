package oauth

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrivateSavesWithdrawalStaysAvailableWhileEnrollmentDisabled(t *testing.T) {
	f := newSavesFixture(t)
	caller := f.Session(savesOwnerDID, "ordinary-web", true)
	grantFor(t, f, caller)
	pending := historicalPending(t, f.Private, caller).State
	disabled := NewOAuthHandler(f.Client, f.Handler.store, WithSavesAuthorization(SavesAuthorizationConfig{Store: f.Private}))

	disclosure := f.serve(disabled, (*OAuthHandler).HandleAuthorizationDisclosure, http.MethodGet, "/oauth/authorize?purpose=saves", caller, nil)
	assert.Equal(t, http.StatusNotFound, disclosure.Code, "enrollment stays off")
	assert.NotContains(t, disclosure.Body.String(), "enable_label")

	response := f.serve(disabled, (*OAuthHandler).HandleLogout, http.MethodPost, "/oauth/logout", caller, nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	for _, phase := range f.Private.phases() {
		assert.Equal(t, SavesPhaseRetired, phase)
	}
	assert.Empty(t, f.Private.liveSessions(), "the grant is removed")
	_, err := f.Private.GetAuthRequestInfo(context.Background(), pending)
	assert.Error(t, err, "the pending request is removed")
	assert.ErrorIs(t, f.Handler.CheckSavesPermission(context.Background(), caller.DID, caller.SessionID), ErrSavesNotAuthorized)
}
