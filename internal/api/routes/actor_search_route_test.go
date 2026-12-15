package routes

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"Coves/internal/api/middleware"
	"Coves/internal/core/users"

	"github.com/go-chi/chi/v5"
)

// fakeActorSearchService answers both people-search methods with an empty
// page.
type fakeActorSearchService struct{}

func (fakeActorSearchService) SearchActors(context.Context, users.ActorSearchRequest) (*users.SearchActorsResponse, error) {
	return &users.SearchActorsResponse{Actors: []users.ProfileView{}}, nil
}

func (fakeActorSearchService) SearchActorsTypeahead(context.Context, users.ActorSearchRequest) (*users.SearchActorsTypeaheadResponse, error) {
	return &users.SearchActorsTypeaheadResponse{Actors: []users.ProfileView{}}, nil
}

func actorSearchRouter() http.Handler {
	router := chi.NewRouter()
	RegisterActorSearchRoutes(router, fakeActorSearchService{}, middleware.NewOAuthAuthMiddleware(nil, nil))
	return router
}

const (
	searchActorsRoutePath          = "/xrpc/social.coves.actor.searchActors?q=alice"
	searchActorsTypeaheadRoutePath = "/xrpc/social.coves.actor.searchActorsTypeahead?q=al"
)

func TestActorSearchRoutes_ServeAnonymousAndUnusableCredentials(t *testing.T) {
	router := actorSearchRouter()

	requests := []struct {
		path, anonymousClient, credentialClient string
	}{
		{path: searchActorsRoutePath, anonymousClient: "10.0.3.1", credentialClient: "10.0.4.1"},
		{path: searchActorsTypeaheadRoutePath, anonymousClient: "10.0.3.2", credentialClient: "10.0.4.2"},
	}
	for _, request := range requests {
		path := request.path
		anonymous := communityFeedRequest(t, router, path, request.anonymousClient)
		if anonymous.Code != http.StatusOK {
			t.Errorf("anonymous GET %s status = %d, want 200: people search is a public read. Body: %s", path, anonymous.Code, anonymous.Body.String())
		}

		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Real-IP", request.credentialClient)
		req.Header.Set("Authorization", "not-a-bearer-token")
		withBadCredential := httptest.NewRecorder()
		router.ServeHTTP(withBadCredential, req)
		if withBadCredential.Code != http.StatusOK {
			t.Errorf("GET %s with an unusable Authorization header status = %d, want 200 as an anonymous read. Body: %s", path, withBadCredential.Code, withBadCredential.Body.String())
		}
	}
}

func TestActorSearchRoutes_RateLimitsAreNamedAndPerClient(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		budget      int
		limiterName string
		firstClient string
		otherClient string
	}{
		{name: "searchActors", path: searchActorsRoutePath, budget: 30, limiterName: "actorSearch", firstClient: "10.0.5.1", otherClient: "10.0.5.2"},
		{name: "searchActorsTypeahead", path: searchActorsTypeaheadRoutePath, budget: 60, limiterName: "actorSearchTypeahead", firstClient: "10.0.6.1", otherClient: "10.0.6.2"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			router := actorSearchRouter()

			var rateLimitLogs bytes.Buffer
			previousLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&rateLimitLogs, nil)))
			t.Cleanup(func() { slog.SetDefault(previousLogger) })

			for requestNumber := 1; requestNumber <= test.budget; requestNumber++ {
				rec := communityFeedRequest(t, router, test.path, test.firstClient)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s request %d from %s status = %d, want 200: each client gets %d requests per minute. Body: %s", test.name, requestNumber, test.firstClient, rec.Code, test.budget, rec.Body.String())
				}
			}

			limited := communityFeedRequest(t, router, test.path, test.firstClient)
			if limited.Code != http.StatusTooManyRequests {
				t.Errorf("%s request %d from %s status = %d, want 429", test.name, test.budget+1, test.firstClient, limited.Code)
			}
			if want := `"limiter":"` + test.limiterName + `"`; !strings.Contains(rateLimitLogs.String(), want) {
				t.Errorf("rate-limit log = %q, want limiter identity %s", rateLimitLogs.String(), test.limiterName)
			}

			otherClient := communityFeedRequest(t, router, test.path, test.otherClient)
			if otherClient.Code != http.StatusOK {
				t.Errorf("first %s request from %s status = %d, want 200: the cap is per client. Body: %s", test.name, test.otherClient, otherClient.Code, otherClient.Body.String())
			}
		})
	}
}
