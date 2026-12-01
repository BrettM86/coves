package adminreport

import (
	"context"
	"encoding/json"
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
	"Coves/internal/core/comments"
)

const (
	appealAdminDID     = "did:plc:appealqueueadmin"
	appealAppellantDID = "did:plc:queueauthor"
	appealPostCID      = "bafyreihgdyzzpkkzq2izfnhcmm77ycuacvkuziwbnqxfxtqsz7tmxwhnshi"
)

// appealServiceFake serves page or deny, or err, and stores the requests.
type appealServiceFake struct {
	page         *adminreports.AppealPage
	denied       *adminreports.Report
	err          error
	listRequests []adminreports.ListAppealsRequest
	denyRequests []adminreports.DenyAppealRequest
}

func (f *appealServiceFake) ListOpenAppeals(_ context.Context, req adminreports.ListAppealsRequest) (*adminreports.AppealPage, error) {
	f.listRequests = append(f.listRequests, req)
	if f.err != nil {
		return nil, f.err
	}
	return f.page, nil
}

func (f *appealServiceFake) DenyAppeal(_ context.Context, req adminreports.DenyAppealRequest) (*adminreports.Report, error) {
	f.denyRequests = append(f.denyRequests, req)
	if f.err != nil {
		return nil, f.err
	}
	return f.denied, nil
}

func appealStringPointer(value string) *string { return &value }

func queueAppeal(id int64, uri string, targetType adminreports.TargetType, actionID string, createdAt time.Time) *adminreports.Report {
	return &adminreports.Report{
		ID: id, ReporterDID: appealAppellantDID, TargetURI: uri, TargetType: targetType,
		Reason: adminreports.ReasonAppeal, Explanation: "the image is a painting",
		Status: adminreports.StatusOpen, CreatedAt: createdAt,
		SubjectCID: appealStringPointer(appealPostCID), AppealedActionID: appealStringPointer(actionID),
	}
}

func requestListAppeals(handler *ListAppealsHandler, query string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.moderation.listAppeals?"+query, nil)
	request = request.WithContext(middleware.SetTestUserDID(request.Context(), appealAdminDID))
	recorder := httptest.NewRecorder()
	handler.HandleListAppeals(recorder, request)
	return recorder
}

func requestDenyAppeal(handler *DenyAppealHandler, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.moderation.denyAppeal", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request = request.WithContext(middleware.SetTestUserDID(request.Context(), appealAdminDID))
	recorder := httptest.NewRecorder()
	handler.HandleDenyAppeal(recorder, request)
	return recorder
}

// TestListAppealsComposesQueueEntries: each open appeal is served as a report
// queue entry (one "appeal" reason, a count of one, both report times the
// appeal's) with the appeal's own fields; a post that no longer hydrates is
// served as notFound and a comment by a blocked author as blocked. The body
// matches the lexicon.
func TestListAppealsComposesQueueEntries(t *testing.T) {
	postCreated := time.Date(2026, 11, 21, 9, 30, 0, 0, time.UTC)
	commentCreated := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	service := &appealServiceFake{page: &adminreports.AppealPage{
		Appeals: []*adminreports.Report{
			queueAppeal(12, queuePostURI, adminreports.TargetTypePost, "3lpostlabel", postCreated),
			queueAppeal(7, queueCommentURI, adminreports.TargetTypeComment, "3lcommentlabel", commentCreated),
		},
		Cursor: "next-appeals",
	}}
	viewer := &queueViewerFake{
		comments: map[string]*comments.CommentView{queueCommentURI: queueCommentView(queueCommentURI)},
		blocked:  map[string]bool{queueCommentURI: true},
	}

	response := requestListAppeals(NewListAppealsHandler(service, viewer), "limit=10&cursor=page-two")

	require.Equal(t, http.StatusOK, response.Code, "body: %s", response.Body.String())
	assert.Equal(t, []adminreports.ListAppealsRequest{{Limit: 10, Cursor: "page-two"}}, service.listRequests)
	var page struct {
		Appeals []map[string]json.RawMessage `json:"appeals"`
		Cursor  string                       `json:"cursor"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page), "body: %s", response.Body.String())
	assert.Equal(t, "next-appeals", page.Cursor)
	require.Len(t, page.Appeals, 2)

	post := page.Appeals[0]
	assert.JSONEq(t, `"`+queuePostURI+`"`, string(post["subject"]))
	assert.JSONEq(t, `"post"`, string(post["subjectType"]))
	assert.JSONEq(t, `["appeal"]`, string(post["reasons"]))
	assert.JSONEq(t, `1`, string(post["reportCount"]))
	assert.JSONEq(t, `"2026-11-21T09:30:00Z"`, string(post["firstReportedAt"]))
	assert.JSONEq(t, `"2026-11-21T09:30:00Z"`, string(post["lastReportedAt"]))
	assert.JSONEq(t, `"12"`, string(post["appealId"]))
	assert.JSONEq(t, `"3lpostlabel"`, string(post["appealedActionId"]))
	assert.JSONEq(t, `"`+appealPostCID+`"`, string(post["subjectCid"]))
	assert.JSONEq(t, `"the image is a painting"`, string(post["appealReason"]))
	assert.JSONEq(t, `"`+appealAppellantDID+`"`, string(post["appellantDid"]))
	assert.NotContains(t, post, "post", "a post that no longer hydrates carries no view")
	if assert.Contains(t, post, "postState") {
		assert.JSONEq(t, `"notFound"`, string(post["postState"]))
	}

	comment := page.Appeals[1]
	assert.JSONEq(t, `"`+queueCommentURI+`"`, string(comment["subject"]))
	assert.JSONEq(t, `"comment"`, string(comment["subjectType"]))
	assert.JSONEq(t, `"7"`, string(comment["appealId"]))
	assert.JSONEq(t, `"3lcommentlabel"`, string(comment["appealedActionId"]))
	assert.NotContains(t, comment, "comment", "a comment by a blocked author carries no view")
	if assert.Contains(t, comment, "commentState") {
		assert.JSONEq(t, `"blocked"`, string(comment["commentState"]))
	}

	requireValidQueueOutput(t, response.Body.Bytes(), "social.coves.moderation.listAppeals#output")
}

// TestDenyAppealHandler: a denial reaches the service as the caller and
// answers the decided appeal; refusals map to their named errors.
func TestDenyAppealHandler(t *testing.T) {
	t.Run("denies as the caller", func(t *testing.T) {
		resolvedAt := time.Date(2026, 11, 22, 14, 0, 0, 0, time.UTC)
		denied := queueAppeal(7, queueCommentURI, adminreports.TargetTypeComment, "3lcommentlabel", time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC))
		denied.Status = adminreports.StatusResolved
		denied.AppealOutcome = appealStringPointer(adminreports.AppealOutcomeDenied)
		denied.ResolvedBy = appealStringPointer(appealAdminDID)
		denied.ResolvedAt = &resolvedAt
		service := &appealServiceFake{denied: denied}

		response := requestDenyAppeal(NewDenyAppealHandler(service), `{"appealId":"7","idempotencyKey":"deny-1"}`)

		require.Equal(t, http.StatusOK, response.Code, "body: %s", response.Body.String())
		assert.Equal(t, []adminreports.DenyAppealRequest{{AppealID: 7, AdminDID: appealAdminDID, IdempotencyKey: "deny-1"}},
			service.denyRequests)
		assert.JSONEq(t, `{"appealId":"7","status":"resolved","outcome":"denied","resolvedAt":"2026-11-22T14:00:00Z"}`,
			response.Body.String())
		requireValidQueueOutput(t, response.Body.Bytes(), "social.coves.moderation.denyAppeal#output")
	})

	for _, test := range []struct {
		queueErrorCase
		body string
	}{
		{queueErrorCase: queueErrorCase{
			name: "already resolved", err: fmt.Errorf("appeal 7: %w", adminreports.ErrAppealAlreadyResolved),
			status: http.StatusConflict, errorName: "AppealAlreadyResolved",
		}, body: `{"appealId":"7","idempotencyKey":"deny-2"}`},
		{queueErrorCase: queueErrorCase{
			name: "not found", err: fmt.Errorf("appeal 7: %w", adminreports.ErrAppealNotFound),
			status: http.StatusBadRequest, errorName: "AppealNotFound",
		}, body: `{"appealId":"7","idempotencyKey":"deny-1"}`},
		{queueErrorCase: queueErrorCase{
			name: "invalid appeal", err: fmt.Errorf("%w: idempotency key required", adminreports.ErrInvalidAppeal),
			status: http.StatusBadRequest, errorName: "InvalidRequest",
		}, body: `{"appealId":"7","idempotencyKey":""}`},
		{queueErrorCase: queueErrorCase{
			name: "appeal ID that is not a number", status: http.StatusBadRequest, errorName: "InvalidRequest",
		}, body: `{"appealId":"seven","idempotencyKey":"deny-1"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &appealServiceFake{err: test.err}
			response := requestDenyAppeal(NewDenyAppealHandler(service), test.body)
			assertQueueError(t, response, test.queueErrorCase)
		})
	}
}
