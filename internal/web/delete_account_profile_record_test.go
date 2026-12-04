package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/atproto/oauth"
	"Coves/internal/core/users"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/go-chi/chi/v5"
)

// deletionRecordingUserService records DeleteAccount calls into a shared
// event log; every other method is unreachable from the submit handler.
type deletionRecordingUserService struct {
	users.UserService
	events *[]string
}

func (s *deletionRecordingUserService) DeleteAccount(_ context.Context, did string) error {
	*s.events = append(*s.events, "delete-account "+did)
	return nil
}

func TestDeleteAccountSubmit_RemovesTheProfileRecordBeforeDeletion(t *testing.T) {
	const (
		did       = "did:plc:webdeleteprofile"
		sessionID = "session-web-delete-1"
	)
	store := newStoredSessionStore(t, did, sessionID, "https://bsky.social") // coves:allow-public-host: non-Coves PDS host matched as a string, never dialled
	oauthClient := &oauth.OAuthClient{
		SealSecret: []byte("0123456789abcdef0123456789abcdef"),
		ClientApp:  &indigooauth.ClientApp{Store: store},
	}
	sealed, err := oauthClient.SealSession(did, sessionID, time.Hour)
	if err != nil {
		t.Fatalf("SealSession: %v", err)
	}

	var events []string
	handlers := NewHandlers(nil, oauthClient, &deletionRecordingUserService{events: &events}, "https://coves.social", "")
	handlers.SetProfileRecordRemover(func(_ context.Context, removerDID, removerSessionID string) {
		events = append(events, "remove-profile-record "+removerDID+" "+removerSessionID)
	})
	csrfToken, ok := handlers.deleteAccountCSRFToken(did, sessionID)
	if !ok {
		t.Fatalf("no CSRF key")
	}
	router := chi.NewRouter()
	router.With(middleware.NewOAuthAuthMiddleware(oauthClient, store).OptionalAuth).Post("/delete-account", handlers.DeleteAccountSubmitHandler)

	request := httptest.NewRequest(http.MethodPost, "/delete-account", strings.NewReader(url.Values{"confirm": {"true"}, "csrf_token": {csrfToken}}.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", "https://coves.social")
	request.AddCookie(&http.Cookie{Name: "coves_session", Value: sealed})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	if response.Code != http.StatusFound || response.Header().Get("Location") != "/delete-account/success" {
		t.Fatalf("expected a redirect to /delete-account/success, got %d %q", response.Code, response.Header().Get("Location"))
	}
	want := []string{
		"remove-profile-record did:plc:webdeleteprofile session-web-delete-1",
		"delete-account did:plc:webdeleteprofile",
	}
	if strings.Join(events, "\n") != strings.Join(want, "\n") {
		t.Fatalf("expected the profile record removal for the sealed session, then the account deletion:\nwant %q\ngot  %q", want, events)
	}
}
