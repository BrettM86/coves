package adminreport

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"Coves/internal/api/xrpc"
	"Coves/internal/core/adminreports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	appealAuthorDID    = "did:plc:appealauthor"
	appealStrangerDID  = "did:plc:appealstranger"
	appealPostURI      = "at://did:plc:appealauthor/social.coves.community.post/3lappealpost"
	appealBlueskyURI   = "at://did:plc:appealauthor/app.bsky.feed.post/3lappealpost"
	appealUnindexedURI = "at://did:plc:appealauthor/social.coves.community.post/3lunindexed"
	appealCurrentCID   = "bafyreib6tbnql2ux3whnfysbzabthaj2vvck53nimhbi5g5a7jgvgr5eqm"
	appealStaleCID     = "bafyreigj3fwnwjuzr35k2kuzmb5dixxczrzjhqkr5srlqplsh6gq3bj3si"
	appealLabelAction  = "3lnsfwlabelaction"
	createReportPath   = "/xrpc/com.atproto.moderation.createReport"
	reasonAppealType   = "com.atproto.moderation.defs#reasonAppeal"
	strongRefType      = "com.atproto.repo.strongRef"
)

// appealStoredAt is the creation time the repository fake assigns.
var appealStoredAt = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// appealRepositoryFake stores appeals in memory, assigning ID 42 and
// appealStoredAt, or refuses every appeal with createAppealErr.
type appealRepositoryFake struct {
	createAppealErr error
	appeals         []adminreports.Report
}

func (f *appealRepositoryFake) Create(context.Context, *adminreports.Report) error {
	return nil
}

func (f *appealRepositoryFake) ListByStatus(context.Context, string, int, int) ([]*adminreports.Report, error) {
	return nil, nil
}

func (f *appealRepositoryFake) UpdateStatus(context.Context, int64, string, string, string) error {
	return nil
}

func (f *appealRepositoryFake) CreateAppeal(_ context.Context, report *adminreports.Report) error {
	if f.createAppealErr != nil {
		return f.createAppealErr
	}
	report.ID = 42
	report.CreatedAt = appealStoredAt
	f.appeals = append(f.appeals, *report)
	return nil
}

// appealSubjectReaderFake answers from an in-memory index; a URI it does not
// hold is not indexed.
type appealSubjectReaderFake map[string]*adminreports.AppealSubject

func (f appealSubjectReaderFake) AppealSubject(_ context.Context, uri string) (*adminreports.AppealSubject, error) {
	subject, ok := f[uri]
	if !ok {
		return nil, adminreports.ErrSubjectNotIndexed
	}
	copied := *subject
	return &copied, nil
}

// recordingMessageSender records every operator alert that would reach Telegram.
type recordingMessageSender struct {
	messages []string
}

func (s *recordingMessageSender) SendMessage(_ context.Context, text string) error {
	s.messages = append(s.messages, text)
	return nil
}

type appealHarness struct {
	repository *appealRepositoryFake
	reader     appealSubjectReaderFake
	sender     *recordingMessageSender
}

// newAppealHarness indexes the author's post (and an app.bsky post by the same
// author) at appealCurrentCID with an active instance nsfw label.
func newAppealHarness() *appealHarness {
	return &appealHarness{
		repository: &appealRepositoryFake{},
		reader: appealSubjectReaderFake{
			appealPostURI: {
				URI: appealPostURI, CID: appealCurrentCID, AuthorDID: appealAuthorDID,
				TargetType: adminreports.TargetTypePost, ActiveLabelActionID: appealLabelAction,
			},
			appealBlueskyURI: {
				URI: appealBlueskyURI, CID: appealCurrentCID, AuthorDID: appealAuthorDID,
				TargetType: adminreports.TargetTypePost, ActiveLabelActionID: appealLabelAction,
			},
		},
		sender: &recordingMessageSender{},
	}
}

// serve sends body as callerDID through the real service and handler.
func (h *appealHarness) serve(t *testing.T, callerDID string, body any) *httptest.ResponseRecorder {
	t.Helper()
	service := adminreports.NewService(h.repository,
		adminreports.WithNotifier(adminreports.NewMessageNotifier(h.sender, nil)),
		adminreports.WithAppealSubjectReader(h.reader),
	)
	handler := NewCreateReportHandler(service)

	encoded, err := json.Marshal(body)
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, createReportPath, bytes.NewReader(encoded))
	request.Header.Set("Content-Type", "application/json")
	request = setTestUserDID(request, callerDID)
	recorder := httptest.NewRecorder()
	handler.HandleCreateReport(recorder, request)
	return recorder
}

// appealBody is a createReport input appealing uri at cid with reason.
func appealBody(uri, cid, reason string) map[string]any {
	return map[string]any{
		"reasonType": reasonAppealType,
		"reason":     reason,
		"subject":    map[string]any{"$type": strongRefType, "uri": uri, "cid": cid},
	}
}

func requireXRPCError(t *testing.T, response *httptest.ResponseRecorder, wantStatus int, wantError string) {
	t.Helper()
	require.Equal(t, wantStatus, response.Code, "status; body: %s", response.Body.String())
	var body xrpc.Error
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body), "error body must be XRPC JSON: %q", response.Body.String())
	assert.Equal(t, wantError, body.Error)
}

func TestCreateReportAppealAccepted(t *testing.T) {
	harness := newAppealHarness()

	response := harness.serve(t, appealAuthorDID, appealBody(appealPostURI, appealCurrentCID, "please review"))

	require.Equal(t, http.StatusOK, response.Code, "body: %s", response.Body.String())
	var output struct {
		ID         int64             `json:"id"`
		ReasonType string            `json:"reasonType"`
		Reason     string            `json:"reason"`
		Subject    map[string]string `json:"subject"`
		ReportedBy string            `json:"reportedBy"`
		CreatedAt  string            `json:"createdAt"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &output), "output must be JSON: %q", response.Body.String())
	assert.Equal(t, int64(42), output.ID)
	assert.Equal(t, reasonAppealType, output.ReasonType)
	assert.Equal(t, "please review", output.Reason)
	assert.Equal(t, map[string]string{"$type": strongRefType, "uri": appealPostURI, "cid": appealCurrentCID}, output.Subject)
	assert.Equal(t, appealAuthorDID, output.ReportedBy)
	createdAt, err := time.Parse(time.RFC3339Nano, output.CreatedAt)
	if assert.NoError(t, err, "createdAt must be an RFC 3339 datetime") {
		assert.True(t, appealStoredAt.Equal(createdAt), "createdAt = %s, want 2026-11-29T12:00:00Z", output.CreatedAt)
	}

	require.Len(t, harness.repository.appeals, 1, "exactly one appeal stored")
	stored := harness.repository.appeals[0]
	assert.Equal(t, adminreports.ReasonAppeal, stored.Reason)
	assert.Equal(t, appealAuthorDID, stored.ReporterDID)
	assert.Equal(t, appealPostURI, stored.TargetURI)
	assert.Equal(t, adminreports.TargetTypePost, stored.TargetType)
	assert.Equal(t, "please review", stored.Explanation)
	assert.Equal(t, adminreports.StatusOpen, stored.Status)
	if assert.NotNil(t, stored.SubjectCID) {
		assert.Equal(t, appealCurrentCID, *stored.SubjectCID)
	}
	if assert.NotNil(t, stored.AppealedActionID) {
		assert.Equal(t, appealLabelAction, *stored.AppealedActionID)
	}
	assert.Len(t, harness.sender.messages, 1, "one operator alert for the stored appeal")
}

func TestCreateReportAppealRefusals(t *testing.T) {
	for _, test := range []struct {
		name       string
		callerDID  string
		cid        string
		uri        string
		arrange    func(h *appealHarness)
		wantStatus int
		wantError  string
	}{
		{
			name: "caller is not the subject author", callerDID: appealStrangerDID,
			wantStatus: http.StatusForbidden, wantError: "NotSubjectAuthor",
		},
		{
			name: "subject has no active instance label",
			arrange: func(h *appealHarness) {
				h.reader[appealPostURI].ActiveLabelActionID = ""
			},
			wantStatus: http.StatusBadRequest, wantError: "NoActiveLabel",
		},
		{
			name: "strongRef CID is not the indexed CID", cid: appealStaleCID,
			wantStatus: http.StatusBadRequest, wantError: "SubjectChanged",
		},
		{
			name: "subject is not indexed", uri: appealUnindexedURI,
			wantStatus: http.StatusBadRequest, wantError: "InvalidRequest",
		},
		{
			name: "an appeal for the URI is already open",
			arrange: func(h *appealHarness) {
				h.repository.createAppealErr = adminreports.ErrAppealAlreadyOpen
			},
			wantStatus: http.StatusBadRequest, wantError: "AppealAlreadyOpen",
		},
		{
			name: "this URI and CID were already appealed",
			arrange: func(h *appealHarness) {
				h.repository.createAppealErr = adminreports.ErrAlreadyAppealed
			},
			wantStatus: http.StatusBadRequest, wantError: "AlreadyAppealed",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := newAppealHarness()
			if test.arrange != nil {
				test.arrange(harness)
			}
			callerDID, uri, cid := appealAuthorDID, appealPostURI, appealCurrentCID
			if test.callerDID != "" {
				callerDID = test.callerDID
			}
			if test.uri != "" {
				uri = test.uri
			}
			if test.cid != "" {
				cid = test.cid
			}

			response := harness.serve(t, callerDID, appealBody(uri, cid, "please review"))

			requireXRPCError(t, response, test.wantStatus, test.wantError)
			assert.Empty(t, harness.repository.appeals, "nothing stored")
			assert.Empty(t, harness.sender.messages, "no operator alert")
		})
	}
}

func TestCreateReportAppealInputValidation(t *testing.T) {
	const toneThumbsUp = "\U0001F44D\U0001F3FD"       // one grapheme, two code points
	heavyGrapheme := "a" + strings.Repeat("́", 10001) // one grapheme, 20003 UTF-8 bytes

	for _, test := range []struct {
		name       string
		body       map[string]any
		wantStatus int
	}{
		{
			name: "reasonType is not reasonAppeal",
			body: map[string]any{
				"reasonType": "com.atproto.moderation.defs#reasonSpam",
				"reason":     "please review",
				"subject":    map[string]any{"$type": strongRefType, "uri": appealPostURI, "cid": appealCurrentCID},
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "subject is a repoRef",
			body: map[string]any{
				"reasonType": reasonAppealType,
				"reason":     "please review",
				"subject":    map[string]any{"$type": "com.atproto.admin.defs#repoRef", "did": appealAuthorDID},
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "subject with uri and cid typed as a repoRef",
			body: map[string]any{
				"reasonType": reasonAppealType,
				"reason":     "please review",
				"subject":    map[string]any{"$type": "com.atproto.admin.defs#repoRef", "uri": appealPostURI, "cid": appealCurrentCID},
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "subject with uri and cid has no $type",
			body: map[string]any{
				"reasonType": reasonAppealType,
				"reason":     "please review",
				"subject":    map[string]any{"uri": appealPostURI, "cid": appealCurrentCID},
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "strongRef has no cid",
			body: map[string]any{
				"reasonType": reasonAppealType,
				"reason":     "please review",
				"subject":    map[string]any{"$type": strongRefType, "uri": appealPostURI},
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "subject is in another collection",
			body:       appealBody(appealBlueskyURI, appealCurrentCID, "please review"),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "reason of 2000 graphemes is accepted",
			body:       appealBody(appealPostURI, appealCurrentCID, strings.Repeat(toneThumbsUp, 2000)),
			wantStatus: http.StatusOK,
		},
		{
			name:       "reason of 2001 graphemes",
			body:       appealBody(appealPostURI, appealCurrentCID, strings.Repeat(toneThumbsUp, 2001)),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "reason over 20000 UTF-8 bytes in one grapheme",
			body:       appealBody(appealPostURI, appealCurrentCID, heavyGrapheme),
			wantStatus: http.StatusBadRequest,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := newAppealHarness()

			response := harness.serve(t, appealAuthorDID, test.body)

			if test.wantStatus == http.StatusOK {
				require.Equal(t, http.StatusOK, response.Code, "body: %s", response.Body.String())
				assert.Len(t, harness.repository.appeals, 1, "the appeal is stored")
				return
			}
			requireXRPCError(t, response, test.wantStatus, "InvalidRequest")
			assert.Empty(t, harness.repository.appeals, "nothing stored")
			assert.Empty(t, harness.sender.messages, "no operator alert")
		})
	}
}
