package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"Coves/internal/api/middleware"
	"Coves/internal/atproto/oauth"
	"Coves/internal/core/media"
	"Coves/internal/core/users"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/go-chi/chi/v5"
)

// deleteProfileRecordUnsealer accepts one token for one sealed session.
type deleteProfileRecordUnsealer struct {
	token  string
	sealed oauth.SealedSession
}

func (u deleteProfileRecordUnsealer) UnsealSession(token string) (*oauth.SealedSession, error) {
	if token != u.token {
		return nil, oauth.ErrSessionNotFound
	}
	sealed := u.sealed
	return &sealed, nil
}

// deleteProfileRecordSessionStore serves the one OAuth session RequireAuth loads.
type deleteProfileRecordSessionStore struct {
	indigooauth.ClientAuthStore
	session indigooauth.ClientSessionData
}

func (s deleteProfileRecordSessionStore) GetSession(_ context.Context, did syntax.DID, sessionID string) (*indigooauth.ClientSessionData, error) {
	if s.session.AccountDID != did || s.session.SessionID != sessionID {
		return nil, oauth.ErrSessionNotFound
	}
	session := s.session
	return &session, nil
}

// deleteProfileRecordUserService records the account deletion.
type deleteProfileRecordUserService struct {
	users.UserService
	events *[]string
}

func (s deleteProfileRecordUserService) DeleteAccount(_ context.Context, did string) error {
	*s.events = append(*s.events, "delete-account "+did)
	return nil
}

func TestDeleteAccountRoute_PassesTheProfileRecordRemoverToTheHandler(t *testing.T) {
	const (
		did       = "did:plc:routedeleteprofile"
		sessionID = "session-route-delete-1"
		token     = "sealed-route-delete-token"
	)
	auth := middleware.NewOAuthAuthMiddleware(
		deleteProfileRecordUnsealer{token: token, sealed: oauth.SealedSession{DID: did, SessionID: sessionID}},
		deleteProfileRecordSessionStore{session: indigooauth.ClientSessionData{AccountDID: syntax.DID(did), SessionID: sessionID}},
	)
	pipeline, err := media.NewPipeline(media.Config{MaxConcurrent: 1, MaxLongEdge: media.DefaultMaxLongEdge})
	if err != nil {
		t.Fatalf("media pipeline: %v", err)
	}
	clientConfig := indigooauth.NewLocalhostConfig("http://127.0.0.1:0/oauth/callback", []string{"atproto"})

	var events []string
	router := chi.NewRouter()
	RegisterUserRoutesWithOptions(router, deleteProfileRecordUserService{events: &events}, auth,
		indigooauth.NewClientApp(&clientConfig, nil), &UserRouteOptions{
			MediaPipeline: pipeline,
			ProfileRecordRemover: func(_ context.Context, removerDID, removerSessionID string) {
				events = append(events, "remove-profile-record "+removerDID+" "+removerSessionID)
			},
		})

	request := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.actor.deleteAccount", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("expected deleteAccount to succeed, got %d: %s", response.Code, response.Body.String())
	}
	want := []string{
		"remove-profile-record " + did + " " + sessionID,
		"delete-account " + did,
	}
	if len(events) != len(want) || events[0] != want[0] || events[1] != want[1] {
		t.Fatalf("the registered deleteAccount route must remove the bare profile record through the caller's session, then erase the account:\nwant %q\ngot  %q", want, events)
	}
}
