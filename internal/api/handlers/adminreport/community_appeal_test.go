package adminreport

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/api/middleware"
	"Coves/internal/core/adminreports"
)

const (
	communityAppealAuthorDID    = "did:plc:queueauthor"
	communityAppealSubjectCID   = "bafyreigh2akiscaildcqabsyg3dfr6chu3fgpregiymsck7e7aqa4s52zy"
	communityAppealReason       = "the post is not adult content"
	communityDenyIdempotencyKey = "community-deny-key-1"
)

func requestAppealContentLabel(handler *CommunityAppealHandler, callerDID, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.community.appealContentLabel", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if callerDID != "" {
		request = request.WithContext(middleware.SetTestUserDID(request.Context(), callerDID))
	}
	recorder := httptest.NewRecorder()
	handler.HandleAppealContentLabel(recorder, request)
	return recorder
}

func appealContentLabelBody() string {
	return `{"subject":{"uri":"` + queuePostURI + `","cid":"` + communityAppealSubjectCID + `"},"reason":"` + communityAppealReason + `"}`
}

// B2: appealContentLabel files the appeal as the authenticated caller and
// answers {appealId, createdAt}, matching the lexicon.
func TestAppealContentLabelSubmitsAsTheCaller(t *testing.T) {
	service := &mockService{submitCommunityAppealFunc: func(_ context.Context, req adminreports.AppealRequest) (*adminreports.Report, error) {
		cid := req.SubjectCID
		return &adminreports.Report{
			ID: 42, ReporterDID: req.ReporterDID, TargetURI: req.SubjectURI, TargetType: adminreports.TargetTypePost,
			Reason: adminreports.ReasonAppeal, Explanation: req.Reason, Status: adminreports.StatusOpen,
			CreatedAt: time.Date(2026, 11, 12, 10, 15, 0, 0, time.UTC), SubjectCID: &cid,
		}, nil
	}}

	response := requestAppealContentLabel(NewCommunityAppealHandler(service), communityAppealAuthorDID, appealContentLabelBody())

	require.Equal(t, http.StatusOK, response.Code, "body: %s", response.Body.String())
	assert.JSONEq(t, `{"appealId":"42","createdAt":"2026-11-12T10:15:00Z"}`, response.Body.String())
	assert.Equal(t, []adminreports.AppealRequest{{
		ReporterDID: communityAppealAuthorDID, SubjectURI: queuePostURI,
		SubjectCID: communityAppealSubjectCID, Reason: communityAppealReason,
	}}, service.communityAppealRequests, "the authenticated caller is the appellant")
	requireValidQueueOutput(t, response.Body.Bytes(), "social.coves.community.appealContentLabel#output")
}

// B2: each appeal refusal maps to its lexicon error name and status, and an
// unauthenticated request never reaches the service.
func TestAppealContentLabelMapsRefusals(t *testing.T) {
	for _, test := range []queueErrorCase{
		{name: "not appealable", viewerDID: communityAppealAuthorDID, err: adminreports.ErrNotAppealable, status: http.StatusBadRequest, errorName: "NotAppealable"},
		{name: "no active label", viewerDID: communityAppealAuthorDID, err: adminreports.ErrNoActiveLabel, status: http.StatusBadRequest, errorName: "NoActiveLabel"},
		{name: "not subject author", viewerDID: communityAppealAuthorDID, err: adminreports.ErrNotSubjectAuthor, status: http.StatusForbidden, errorName: "NotSubjectAuthor"},
		{name: "appeal already open", viewerDID: communityAppealAuthorDID, err: adminreports.ErrAppealAlreadyOpen, status: http.StatusBadRequest, errorName: "AppealAlreadyOpen"},
		{name: "already appealed", viewerDID: communityAppealAuthorDID, err: adminreports.ErrAlreadyAppealed, status: http.StatusBadRequest, errorName: "AlreadyAppealed"},
		{name: "subject changed", viewerDID: communityAppealAuthorDID, err: adminreports.ErrSubjectChanged, status: http.StatusBadRequest, errorName: "SubjectChanged"},
		{name: "subject not indexed", viewerDID: communityAppealAuthorDID, err: adminreports.ErrSubjectNotIndexed, status: http.StatusBadRequest, errorName: "InvalidRequest"},
		{name: "invalid appeal", viewerDID: communityAppealAuthorDID, err: adminreports.ErrInvalidAppeal, status: http.StatusBadRequest, errorName: "InvalidRequest"},
		{name: "unauthenticated", status: http.StatusUnauthorized, errorName: "AuthRequired"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &mockService{submitCommunityAppealFunc: func(context.Context, adminreports.AppealRequest) (*adminreports.Report, error) {
				return nil, fmt.Errorf("%w: refused by the service", test.err)
			}}

			response := requestAppealContentLabel(NewCommunityAppealHandler(service), test.viewerDID, appealContentLabelBody())

			assertQueueError(t, response, test)
			if test.viewerDID == "" {
				assert.Empty(t, service.communityAppealRequests, "the service must not run without authentication")
			}
		})
	}
}

// communityDenierFake answers community denials with one result or error and
// records the requests it was given.
type communityDenierFake struct {
	result   *adminreports.Report
	err      error
	requests []adminreports.DenyCommunityAppealRequest
}

func (f *communityDenierFake) DenyAppeal(_ context.Context, req adminreports.DenyCommunityAppealRequest) (*adminreports.Report, error) {
	f.requests = append(f.requests, req)
	if f.err != nil {
		return nil, f.err
	}
	return f.result, nil
}

func requestCommunityDenyAppeal(handler *CommunityDenyAppealHandler, callerDID, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.community.denyAppeal", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if callerDID != "" {
		request = request.WithContext(middleware.SetTestUserDID(request.Context(), callerDID))
	}
	recorder := httptest.NewRecorder()
	handler.HandleDenyAppeal(recorder, request)
	return recorder
}

const communityDenyBody = `{"appealId":"41","idempotencyKey":"` + communityDenyIdempotencyKey + `"}`

// B2: community denyAppeal denies as the authenticated caller and answers
// {appealId, status, outcome, resolvedAt}, matching the lexicon.
func TestCommunityDenyAppealRendersTheDecision(t *testing.T) {
	outcome := adminreports.AppealOutcomeDenied
	resolvedAt := time.Date(2026, 11, 13, 11, 0, 0, 0, time.UTC)
	denier := &communityDenierFake{result: &adminreports.Report{
		ID: 41, Reason: adminreports.ReasonAppeal, Status: adminreports.StatusResolved,
		AppealOutcome: &outcome, ResolvedAt: &resolvedAt,
	}}

	response := requestCommunityDenyAppeal(NewCommunityDenyAppealHandler(denier), queueModeratorDID, communityDenyBody)

	require.Equal(t, http.StatusOK, response.Code, "body: %s", response.Body.String())
	assert.JSONEq(t, `{"appealId":"41","status":"resolved","outcome":"denied","resolvedAt":"2026-11-13T11:00:00Z"}`,
		response.Body.String())
	assert.Equal(t, []adminreports.DenyCommunityAppealRequest{{
		AppealID: "41", CallerDID: queueModeratorDID, IdempotencyKey: communityDenyIdempotencyKey,
	}}, denier.requests, "the authenticated caller is the denying moderator")
	requireValidQueueOutput(t, response.Body.Bytes(), "social.coves.community.denyAppeal#output")
}

// B2: each community denial refusal maps to its lexicon error name and
// status, and an unauthenticated request never reaches the service.
func TestCommunityDenyAppealMapsRefusals(t *testing.T) {
	for _, test := range []queueErrorCase{
		{name: "forbidden", viewerDID: queueModeratorDID, err: adminreports.ErrCommunityQueueForbidden, status: http.StatusForbidden, errorName: "Forbidden"},
		{name: "authority unavailable", viewerDID: queueModeratorDID, err: adminreports.ErrCommunityAuthorityUnavailable, status: http.StatusServiceUnavailable, errorName: "ModerationUnavailable"},
		{name: "appeal not found", viewerDID: queueModeratorDID, err: adminreports.ErrAppealNotFound, status: http.StatusBadRequest, errorName: "AppealNotFound"},
		{name: "appeal already resolved", viewerDID: queueModeratorDID, err: adminreports.ErrAppealAlreadyResolved, status: http.StatusConflict, errorName: "AppealAlreadyResolved"},
		{name: "invalid request", viewerDID: queueModeratorDID, err: adminreports.ErrInvalidAppeal, status: http.StatusBadRequest, errorName: "InvalidRequest"},
		{name: "unauthenticated", status: http.StatusUnauthorized, errorName: "AuthRequired"},
	} {
		t.Run(test.name, func(t *testing.T) {
			denier := &communityDenierFake{err: fmt.Errorf("%w: refused by the service", test.err)}

			response := requestCommunityDenyAppeal(NewCommunityDenyAppealHandler(denier), test.viewerDID, communityDenyBody)

			assertQueueError(t, response, test)
			if test.viewerDID == "" {
				assert.Empty(t, denier.requests, "the service must not run without authentication")
			}
		})
	}
}
