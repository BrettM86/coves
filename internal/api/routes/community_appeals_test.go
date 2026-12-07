package routes_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/api/routes"
	"Coves/internal/core/adminreports"
	"Coves/internal/core/moderation"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	communityAppealAuthorDID    = "did:plc:communityappealauthor"
	communityAppealModeratorDID = "did:plc:communityappealmoderator"
	communityAppealSubjectURI   = "at://did:plc:communityappealauthor/social.coves.community.post/3kappealpost"
	communityAppealSubjectCID   = "bafyreigh2akiscaildcqabsyg3dfr6chu3fgpregiymsck7e7aqa4s52zy"
	// communityAppealServiceJWT has the shape of a service JWT; the
	// validator below accepts it as issued by the author.
	communityAppealServiceJWT = "eyJhbGciOiJFUzI1NksifQ.eyJpc3MiOiJkaWQ6cGxjOmNvbW11bml0eWFwcGVhbGF1dGhvciJ9.c2lnbmF0dXJl"
)

// communityAppealService records the community appeals and denials it is
// given and answers each with a fixed result.
type communityAppealService struct {
	adminreports.Service

	mu       sync.Mutex
	appeals  []adminreports.AppealRequest
	denials  []adminreports.DenyCommunityAppealRequest
	accepted time.Time
}

func (s *communityAppealService) SubmitCommunityAppeal(_ context.Context, req adminreports.AppealRequest) (*adminreports.Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appeals = append(s.appeals, req)
	return &adminreports.Report{ID: 42, ReporterDID: req.ReporterDID, TargetURI: req.SubjectURI, CreatedAt: s.accepted}, nil
}

func (s *communityAppealService) DenyAppeal(_ context.Context, req adminreports.DenyCommunityAppealRequest) (*adminreports.Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.denials = append(s.denials, req)
	outcome := adminreports.AppealOutcomeDenied
	resolvedAt := s.accepted
	return &adminreports.Report{ID: 41, Status: adminreports.StatusResolved, AppealOutcome: &outcome, ResolvedAt: &resolvedAt}, nil
}

func (s *communityAppealService) received() ([]adminreports.AppealRequest, []adminreports.DenyCommunityAppealRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]adminreports.AppealRequest(nil), s.appeals...), append([]adminreports.DenyCommunityAppealRequest(nil), s.denials...)
}

// acceptingServiceValidator accepts communityAppealServiceJWT for any
// method as issued by the author.
type acceptingServiceValidator struct{}

func (acceptingServiceValidator) Validate(_ context.Context, token string, _ *syntax.NSID) (syntax.DID, error) {
	if token != communityAppealServiceJWT {
		return "", errors.New("unknown service JWT")
	}
	return syntax.DID(communityAppealAuthorDID), nil
}

// B2: appealContentLabel takes a Coves session only. A sealed session reaches
// the service as the appellant; a service JWT the stack's validator accepts,
// and that denyAppeal accepts, is refused 401 before the service (PRD § 12).
func TestCommunityAppealRoutes(t *testing.T) {
	sessions := newViewerAuthoritySessions()
	service := &communityAppealService{accepted: time.Date(2026, 11, 12, 10, 15, 0, 0, time.UTC)}
	mux := chi.NewRouter()
	routes.RegisterCommunityAppealRoutes(mux,
		middleware.NewOAuthAuthMiddleware(sessions, sessions),
		middleware.NewInstanceAdminMiddleware(sessions, sessions, acceptingServiceValidator{}, moderation.NewAllowlistAuthority(nil)),
		service, service)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	post := func(t *testing.T, procedure, body, token string) (int, string) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/xrpc/"+procedure, strings.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		responseBody, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, string(responseBody)
	}
	appealBody := `{"subject":{"uri":"` + communityAppealSubjectURI + `","cid":"` + communityAppealSubjectCID + `"},"reason":"not adult content"}`
	denyBody := `{"appealId":"41","idempotencyKey":"community-deny-route-1"}`

	t.Run("service JWT refused at appealContentLabel", func(t *testing.T) {
		status, body := post(t, "social.coves.community.appealContentLabel", appealBody, communityAppealServiceJWT)

		assert.Equal(t, http.StatusUnauthorized, status, "body: %s", body)
		appeals, _ := service.received()
		assert.Empty(t, appeals, "a service JWT must never reach the appeal service")
	})

	t.Run("the same service JWT is accepted at denyAppeal", func(t *testing.T) {
		status, body := post(t, "social.coves.community.denyAppeal", denyBody, communityAppealServiceJWT)

		assert.Equal(t, http.StatusOK, status, "body: %s", body)
		_, denials := service.received()
		assert.Equal(t, []adminreports.DenyCommunityAppealRequest{{
			AppealID: "41", CallerDID: communityAppealAuthorDID, IdempotencyKey: "community-deny-route-1",
		}}, denials)
	})

	t.Run("a Coves session files the appeal as the caller", func(t *testing.T) {
		status, body := post(t, "social.coves.community.appealContentLabel", appealBody, sessions.add(communityAppealAuthorDID))

		assert.Equal(t, http.StatusOK, status, "body: %s", body)
		assert.JSONEq(t, `{"appealId":"42","createdAt":"2026-11-12T10:15:00Z"}`, body)
		appeals, _ := service.received()
		assert.Equal(t, []adminreports.AppealRequest{{
			ReporterDID: communityAppealAuthorDID, SubjectURI: communityAppealSubjectURI,
			SubjectCID: communityAppealSubjectCID, Reason: "not adult content",
		}}, appeals)
	})

	t.Run("a Coves session denies as the caller", func(t *testing.T) {
		status, body := post(t, "social.coves.community.denyAppeal", denyBody, sessions.add(communityAppealModeratorDID))

		assert.Equal(t, http.StatusOK, status, "body: %s", body)
		_, denials := service.received()
		require.NotEmpty(t, denials)
		assert.Equal(t, communityAppealModeratorDID, denials[len(denials)-1].CallerDID)
	})
}
