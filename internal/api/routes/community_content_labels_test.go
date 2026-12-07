package routes_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"Coves/internal/api/middleware"
	"Coves/internal/api/routes"
	"Coves/internal/core/moderation"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	contentLabelModeratorDID = "did:plc:labelmoderator1"
	contentLabelSubjectURI   = "at://did:plc:labelauthor1/social.coves.community.postv2/3kjzl5kcb2c2v"
	contentLabelSubjectCID   = "bafyreialabelsubjectaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	contentLabelRecordURI    = "at://did:plc:labelcommunity1/social.coves.community.contentLabel/4lkade3qvbscv3bbotyzz4u45b42aqu65aefgkc5kkdgmm2djtxa"
)

// communityContentLabelService answers both label procedures with one
// configured result or error and records the requests it received.
type communityContentLabelService struct {
	mu              sync.Mutex
	result          *moderation.CommunityActionResult
	err             error
	labelRequests   []moderation.CommunityLabelContentRequest
	retractRequests []moderation.CommunityRetractContentLabelRequest
}

func (s *communityContentLabelService) LabelContent(_ context.Context, req moderation.CommunityLabelContentRequest) (*moderation.CommunityActionResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.labelRequests = append(s.labelRequests, req)
	if s.err != nil {
		return nil, s.err
	}
	return s.result, nil
}

func (s *communityContentLabelService) RetractContentLabel(_ context.Context, req moderation.CommunityRetractContentLabelRequest) (*moderation.CommunityActionResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retractRequests = append(s.retractRequests, req)
	if s.err != nil {
		return nil, s.err
	}
	return s.result, nil
}

func (s *communityContentLabelService) set(result *moderation.CommunityActionResult, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.result, s.err = result, err
	s.labelRequests, s.retractRequests = nil, nil
}

func (s *communityContentLabelService) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.labelRequests) + len(s.retractRequests)
}

// communityContentLabelServer serves the two label procedures through their
// route registration and returns a POST helper; caller "" sends no
// credentials.
func communityContentLabelServer(t *testing.T, service *communityContentLabelService) func(t *testing.T, procedure, body, caller string) (int, string) {
	t.Helper()
	sessions := newViewerAuthoritySessions()
	authority := moderation.NewAllowlistAuthority([]string{"did:plc:instanceadmin"})
	mux := chi.NewRouter()
	routes.RegisterCommunityContentLabelRoutes(mux,
		middleware.NewInstanceAdminMiddleware(sessions, sessions, nil, authority), service)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return func(t *testing.T, procedure, body, caller string) (int, string) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			server.URL+"/xrpc/"+procedure, strings.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		if caller != "" {
			request.Header.Set("Authorization", "Bearer "+sessions.add(caller))
		}
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		responseBody, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, string(responseBody)
	}
}

// B15: social.coves.community.labelContent and retractContentLabel decode
// their input into the service request (the actor is the authenticated
// caller, never the body's), answer {uri, version, actionId?,
// alreadyApplied}, and require authentication.
func TestCommunityContentLabelRoutes(t *testing.T) {
	service := &communityContentLabelService{}
	post := communityContentLabelServer(t, service)

	procedures := []struct {
		name     string
		nsid     string
		body     string
		result   *moderation.CommunityActionResult
		wantBody string
		received func(t *testing.T)
	}{
		{
			name: "labelContent",
			nsid: "social.coves.community.labelContent",
			body: `{"actor":"did:plc:labelimposter1","subject":"` + contentLabelSubjectURI + `","cid":"` + contentLabelSubjectCID + `",` +
				`"labelValue":"nsfw","expectedVersion":4,"idempotencyKey":"label-content-1"}`,
			result: &moderation.CommunityActionResult{
				CommunityDID: "did:plc:labelcommunity1", RecordURI: contentLabelRecordURI,
				ActionID: "community-action-21", Version: 5,
			},
			wantBody: `{"uri":"` + contentLabelRecordURI + `","version":5,"actionId":"community-action-21","alreadyApplied":false}`,
			received: func(t *testing.T) {
				service.mu.Lock()
				defer service.mu.Unlock()
				assert.Equal(t, []moderation.CommunityLabelContentRequest{{
					ActorDID: contentLabelModeratorDID, SubjectURI: contentLabelSubjectURI, SubjectCID: contentLabelSubjectCID,
					LabelValue: "nsfw", ExpectedVersion: 4, IdempotencyKey: "label-content-1",
				}}, service.labelRequests, "the authenticated caller is the actor; the body's actor is ignored")
				assert.Empty(t, service.retractRequests)
			},
		},
		{
			name: "retractContentLabel",
			nsid: "social.coves.community.retractContentLabel",
			body: `{"actor":"did:plc:labelimposter1","subject":"` + contentLabelSubjectURI + `",` +
				`"labelValue":"nsfw","expectedVersion":5,"idempotencyKey":"retract-content-label-1"}`,
			result: &moderation.CommunityActionResult{
				CommunityDID: "did:plc:labelcommunity1", RecordURI: contentLabelRecordURI,
				Version: 5, AlreadyApplied: true,
			},
			// No mark standing: no action was written, so actionId is absent.
			wantBody: `{"uri":"` + contentLabelRecordURI + `","version":5,"alreadyApplied":true}`,
			received: func(t *testing.T) {
				service.mu.Lock()
				defer service.mu.Unlock()
				assert.Equal(t, []moderation.CommunityRetractContentLabelRequest{{
					ActorDID: contentLabelModeratorDID, SubjectURI: contentLabelSubjectURI,
					LabelValue: "nsfw", ExpectedVersion: 5, IdempotencyKey: "retract-content-label-1",
				}}, service.retractRequests, "the authenticated caller is the actor; the body's actor is ignored")
				assert.Empty(t, service.labelRequests)
			},
		},
	}

	for _, procedure := range procedures {
		t.Run(procedure.name, func(t *testing.T) {
			t.Run("success", func(t *testing.T) {
				service.set(procedure.result, nil)

				status, body := post(t, procedure.nsid, procedure.body, contentLabelModeratorDID)

				assert.Equal(t, http.StatusOK, status, "body: %s", body)
				assert.JSONEq(t, procedure.wantBody, body)
				procedure.received(t)
			})

			t.Run("unauthenticated", func(t *testing.T) {
				service.set(procedure.result, nil)

				status, body := post(t, procedure.nsid, procedure.body, "")

				assert.Equal(t, http.StatusUnauthorized, status, "body: %s", body)
				assert.Equal(t, "AuthRequired", xrpcErrorName(t, body))
				assert.Zero(t, service.calls(), "the service must not run without authentication")
			})
		})
	}
}

// B15: each label refusal maps to its XRPC error name and status on both
// procedures.
func TestCommunityContentLabelRoutesMapRefusals(t *testing.T) {
	service := &communityContentLabelService{}
	post := communityContentLabelServer(t, service)

	refusals := []struct {
		err        error
		wantStatus int
		wantError  string
	}{
		{err: moderation.ErrUnsupportedLabel, wantStatus: http.StatusBadRequest, wantError: "UnsupportedLabel"},
		{err: moderation.ErrContentChanged, wantStatus: http.StatusConflict, wantError: "ContentChanged"},
		{err: moderation.ErrSubjectRemoved, wantStatus: http.StatusConflict, wantError: "SubjectRemoved"},
		{err: moderation.ErrRateLimited, wantStatus: http.StatusTooManyRequests, wantError: "RateLimitExceeded"},
		{err: moderation.ErrForbidden, wantStatus: http.StatusForbidden, wantError: "Forbidden"},
	}

	for _, procedure := range []struct {
		name, nsid, body string
	}{
		{
			name: "labelContent",
			nsid: "social.coves.community.labelContent",
			body: `{"subject":"` + contentLabelSubjectURI + `","cid":"` + contentLabelSubjectCID + `","labelValue":"nsfw","expectedVersion":4,"idempotencyKey":"label-content-2"}`,
		},
		{
			name: "retractContentLabel",
			nsid: "social.coves.community.retractContentLabel",
			body: `{"subject":"` + contentLabelSubjectURI + `","labelValue":"nsfw","expectedVersion":5,"idempotencyKey":"retract-content-label-2"}`,
		},
	} {
		t.Run(procedure.name, func(t *testing.T) {
			for _, refusal := range refusals {
				t.Run(refusal.wantError, func(t *testing.T) {
					service.set(nil, fmt.Errorf("%w: refused by the service", refusal.err))

					status, body := post(t, procedure.nsid, procedure.body, contentLabelModeratorDID)

					assert.Equal(t, refusal.wantStatus, status, "body: %s", body)
					assert.Equal(t, refusal.wantError, xrpcErrorName(t, body))
				})
			}
		})
	}
}
