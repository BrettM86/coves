package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/atproto/oauth"
	"Coves/internal/config"
	"Coves/internal/core/users"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errProfileRecordWiringNoClient = errors.New("profile record wiring test: no PDS client")

// profileRecordSessionRecorder is a session client factory that records the
// sessions it was asked to act through and builds no client, so RemoveIfBare
// stops right after reaching it.
type profileRecordSessionRecorder struct {
	mu       sync.Mutex
	sessions []string
}

func (r *profileRecordSessionRecorder) factory(_ context.Context, did, sessionID string) (users.CovesProfileRecordSessionClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions = append(r.sessions, did+" "+sessionID)
	return nil, errProfileRecordWiringNoClient
}

func (r *profileRecordSessionRecorder) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.sessions...)
}

// profileRecordWiringRepo is never reached: removal reads no candidate.
type profileRecordWiringRepo struct {
	users.CovesProfileRecordRepository
}

// profileRecordWiringUserService serves the signed-in user to the delete page
// and accepts the account deletion the web submit performs after the removal
// hook.
type profileRecordWiringUserService struct {
	users.UserService
	deleted []string
}

func (s *profileRecordWiringUserService) GetUserByDID(_ context.Context, did string) (*users.User, error) {
	return &users.User{DID: did, Handle: "webwiring.test"}, nil
}

func (s *profileRecordWiringUserService) DeleteAccount(_ context.Context, did string) error {
	s.deleted = append(s.deleted, did)
	return nil
}

func TestUserRouteOptionsCarryProfileRecordRemover(t *testing.T) {
	recorder := &profileRecordSessionRecorder{}
	a := &application{
		cfg:                 &config.Config{},
		covesProfileRecords: users.NewCovesProfileRecords(&profileRecordWiringRepo{}, recorder.factory),
	}

	options := a.userRouteOptions()
	require.NotNil(t, options)
	require.NotNilf(t, options.ProfileRecordRemover,
		"the deleteAccount route gets no profile record remover, so the deployed server never removes a bare Coves profile record on account deletion")

	options.ProfileRecordRemover(context.Background(), "did:plc:xrpcwiringremove", "session-xrpc-wiring")
	assert.Equal(t, []string{"did:plc:xrpcwiringremove session-xrpc-wiring"}, recorder.recorded(),
		"the route's remover must act through the server's Coves profile records")
}

func TestUserRouteOptionsOmitProfileRecordRemoverWithoutProfileRecords(t *testing.T) {
	a := &application{cfg: &config.Config{}}

	options := a.userRouteOptions()
	require.NotNil(t, options)
	assert.Nil(t, options.ProfileRecordRemover)
}

func TestWebDeleteAccountRemovesTheProfileRecordThroughRegisteredRoutes(t *testing.T) {
	const (
		did       = "did:plc:webwiringremove"
		sessionID = "session-web-wiring"
	)
	store := indigooauth.NewMemStore()
	require.NoError(t, store.SaveSession(context.Background(), indigooauth.ClientSessionData{
		AccountDID: syntax.DID(did),
		SessionID:  sessionID,
		HostURL:    "https://bsky.social", // coves:allow-public-host: non-Coves PDS host matched as a string, never dialled
	}))
	oauthClient := &oauth.OAuthClient{
		SealSecret: []byte("0123456789abcdef0123456789abcdef"),
		ClientApp:  &indigooauth.ClientApp{Store: store},
	}
	sealed, err := oauthClient.SealSession(did, sessionID, time.Hour)
	require.NoError(t, err)

	recorder := &profileRecordSessionRecorder{}
	userService := &profileRecordWiringUserService{}
	cfg := &config.Config{}
	cfg.OAuth.PublicURL = "https://coves.social"
	a := &application{
		cfg:                 cfg,
		oauthClient:         oauthClient,
		authMiddleware:      middleware.NewOAuthAuthMiddleware(oauthClient, store),
		userService:         userService,
		covesProfileRecords: users.NewCovesProfileRecords(&profileRecordWiringRepo{}, recorder.factory),
	}
	router := chi.NewRouter()
	registerWebRoutes(router, a)

	// The submit carries the CSRF token the delete page renders for this
	// session.
	pageRequest := httptest.NewRequest(http.MethodGet, "/delete-account", nil)
	pageRequest.AddCookie(&http.Cookie{Name: "coves_session", Value: sealed})
	pageResponse := httptest.NewRecorder()
	router.ServeHTTP(pageResponse, pageRequest)
	require.Equal(t, http.StatusOK, pageResponse.Code)
	csrfMatch := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindStringSubmatch(pageResponse.Body.String())
	require.NotNil(t, csrfMatch, "the delete page must render a csrf_token for the signed-in session")

	request := httptest.NewRequest(http.MethodPost, "/delete-account", strings.NewReader(url.Values{"confirm": {"true"}, "csrf_token": {csrfMatch[1]}}.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", "https://coves.social")
	request.AddCookie(&http.Cookie{Name: "coves_session", Value: sealed})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	require.Equal(t, http.StatusFound, response.Code)
	require.Equal(t, "/delete-account/success", response.Header().Get("Location"))
	assert.Equalf(t, []string{did + " " + sessionID}, recorder.recorded(),
		"the registered /delete-account route erased the account without removing the bare Coves profile record through the user's session")
	assert.Equal(t, []string{did}, userService.deleted)
}
