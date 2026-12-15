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
	"Coves/internal/core/comments"
	"Coves/internal/core/moderation"

	"github.com/go-chi/chi/v5"
)

// fakeCommentSearchService serves SearchComments with an empty page; the
// embedded nil Service satisfies the rest of the interface and panics if
// reached.
type fakeCommentSearchService struct {
	comments.Service
	searchCalls int
}

func (f *fakeCommentSearchService) SearchComments(context.Context, comments.SearchCommentsRequest) (*comments.SearchCommentsResponse, error) {
	f.searchCalls++
	return &comments.SearchCommentsResponse{Comments: []*comments.CommentSearchResult{}}, nil
}

func commentSearchRouter(service comments.Service) http.Handler {
	router := chi.NewRouter()
	auth := middleware.NewOAuthAuthMiddleware(nil, nil)
	RegisterCommentSearchRoute(router, service, nil, nil, auth, moderation.NewAllowlistAuthority(nil), "did:plc:testinstance")
	return router
}

const commentSearchPath = "/xrpc/social.coves.feed.searchComments?q=needle"

func TestCommentSearchRoute_ServesAnonymousAndUnusableCredentials(t *testing.T) {
	service := &fakeCommentSearchService{}
	router := commentSearchRouter(service)

	anonymous := communityFeedRequest(t, router, commentSearchPath, "10.0.1.1")
	if anonymous.Code != http.StatusOK {
		t.Errorf("anonymous GET social.coves.feed.searchComments status = %d, want 200: comment search is a public read. Body: %s", anonymous.Code, anonymous.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, commentSearchPath, nil)
	req.Header.Set("X-Real-IP", "10.0.1.2")
	// OptionalAuth must treat an unusable credential as an anonymous request,
	// as it does for searchPosts.
	req.Header.Set("Authorization", "not-a-bearer-token")
	withBadCredential := httptest.NewRecorder()
	router.ServeHTTP(withBadCredential, req)
	if withBadCredential.Code != http.StatusOK {
		t.Errorf("GET social.coves.feed.searchComments with an unusable Authorization header status = %d, want 200 as an anonymous read. Body: %s", withBadCredential.Code, withBadCredential.Body.String())
	}

	if service.searchCalls != 2 {
		t.Errorf("SearchComments calls = %d, want 2: both requests must reach the search service", service.searchCalls)
	}
}

func TestCommentSearchRoute_RateLimitIsNamedAndPerClient(t *testing.T) {
	service := &fakeCommentSearchService{}
	router := commentSearchRouter(service)

	var rateLimitLogs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&rateLimitLogs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	const firstClient = "10.0.2.1"
	for requestNumber := 1; requestNumber <= 30; requestNumber++ {
		rec := communityFeedRequest(t, router, commentSearchPath, firstClient)
		if rec.Code != http.StatusOK {
			t.Fatalf("comment search request %d from %s status = %d, want 200: each client gets 30 requests per minute. Body: %s", requestNumber, firstClient, rec.Code, rec.Body.String())
		}
	}

	limited := communityFeedRequest(t, router, commentSearchPath, firstClient)
	if limited.Code != http.StatusTooManyRequests {
		t.Errorf("comment search request 31 from %s status = %d, want 429", firstClient, limited.Code)
	}
	if !strings.Contains(rateLimitLogs.String(), `"limiter":"commentSearch"`) {
		t.Errorf("rate-limit log = %q, want limiter identity commentSearch", rateLimitLogs.String())
	}

	const secondClient = "10.0.2.2"
	otherClient := communityFeedRequest(t, router, commentSearchPath, secondClient)
	if otherClient.Code != http.StatusOK {
		t.Errorf("first comment search from %s status = %d, want 200: the cap is per client. Body: %s", secondClient, otherClient.Code, otherClient.Body.String())
	}
}
