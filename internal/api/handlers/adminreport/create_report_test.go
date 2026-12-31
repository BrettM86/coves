package adminreport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	ordinaryReporterDID = "did:plc:ordinaryreporter"
	ordinaryPostURI     = "at://did:plc:reportedauthor/social.coves.community.post/3mabcdef2345a"
	ordinaryPostV2URI   = "at://did:plc:reportedauthor/social.coves.community.postv2/3mabcdef2345a"
	ordinaryCommentURI  = "at://did:plc:reportedauthor/social.coves.community.comment/3mabcdef2345a"
	// ordinaryCallerCID is the CID callers send; nothing compares it with an
	// indexed CID.
	ordinaryCallerCID = "bafyreigh2akiscaildcqabsyg3dfr6chu3fgpregiymsck7e7aqa4s52zy"
)

// appealStoredAt is the creation time the repository fake assigns.
var appealStoredAt = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// ordinaryStoredAt is the creation time the repository fake assigns to an
// ordinary report.
var ordinaryStoredAt = time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)

// appealRepositoryFake stores appeals in memory, assigning ID 42 and
// appealStoredAt, or refuses every appeal with createAppealErr. It files
// ordinary reports the same way, assigning ID 77 and ordinaryStoredAt, or
// refuses every one with createErr; createAttempts counts filings tried.
type appealRepositoryFake struct {
	createAppealErr error
	appeals         []adminreports.Report
	createErr       error
	createAttempts  int
	reports         []adminreports.Report
}

func (f *appealRepositoryFake) Create(_ context.Context, report *adminreports.Report) error {
	f.createAttempts++
	if f.createErr != nil {
		return f.createErr
	}
	report.ID = 77
	report.CreatedAt = ordinaryStoredAt
	f.reports = append(f.reports, *report)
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

// reportableAnswer is what the reportable-subject fake says about one URI.
type reportableAnswer struct {
	reportable bool
	err        error
}

// reportableSubjectReaderFake answers from a fixed table; a URI it does not
// hold is not reportable. asked records every URI it was asked about.
type reportableSubjectReaderFake struct {
	answers map[string]reportableAnswer
	asked   []string
}

func (f *reportableSubjectReaderFake) ReportableSubject(_ context.Context, uri string) (bool, error) {
	f.asked = append(f.asked, uri)
	answer := f.answers[uri]
	return answer.reportable, answer.err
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
	reportable *reportableSubjectReaderFake
	sender     *recordingMessageSender
}

// newAppealHarness indexes the author's post (and an app.bsky post by the same
// author) at appealCurrentCID with an active instance nsfw label, and treats
// the ordinary post, postv2 and comment subjects as reportable.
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
		reportable: &reportableSubjectReaderFake{answers: map[string]reportableAnswer{
			ordinaryPostURI:    {reportable: true},
			ordinaryPostV2URI:  {reportable: true},
			ordinaryCommentURI: {reportable: true},
		}},
		sender: &recordingMessageSender{},
	}
}

// serve sends body as callerDID through the real service and handler.
func (h *appealHarness) serve(t *testing.T, callerDID string, body any) *httptest.ResponseRecorder {
	t.Helper()
	service := adminreports.NewService(h.repository,
		adminreports.WithNotifier(adminreports.NewMessageNotifier(h.sender, nil, "")),
		adminreports.WithAppealSubjectReader(h.reader),
		adminreports.WithReportableSubjectReader(h.reportable),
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
				"reasonType": "com.atproto.moderation.defs#reasonBogus",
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

// ordinaryBody is a createReport input reporting the strongRef uri at cid
// with reasonType and reason; an empty reason is left out.
func ordinaryBody(reasonType, reason, uri, cid string) map[string]any {
	body := map[string]any{
		"reasonType": reasonType,
		"subject":    map[string]any{"$type": strongRefType, "uri": uri, "cid": cid},
	}
	if reason != "" {
		body["reason"] = reason
	}
	return body
}

// requireNothingFiled asserts no report or appeal was stored and no operator
// was alerted.
func requireNothingFiled(t *testing.T, harness *appealHarness) {
	t.Helper()
	assert.Empty(t, harness.repository.reports, "no report filed")
	assert.Empty(t, harness.repository.appeals, "no appeal stored")
	assert.Empty(t, harness.sender.messages, "no operator alert")
}

func TestCreateReportOrdinaryReasons(t *testing.T) {
	for _, test := range []struct {
		name           string
		reasonType     string
		reason         string
		uri            string
		wantReason     adminreports.Reason
		wantTargetType adminreports.TargetType
		refused        bool
	}{
		{
			name: "spam on a post", reasonType: "com.atproto.moderation.defs#reasonSpam",
			reason: "selling followers", uri: ordinaryPostURI,
			wantReason: adminreports.ReasonSpam, wantTargetType: adminreports.TargetTypePost,
		},
		{
			name: "rude on a postv2", reasonType: "com.atproto.moderation.defs#reasonRude",
			reason: "insults the author", uri: ordinaryPostV2URI,
			wantReason: adminreports.ReasonHarassment, wantTargetType: adminreports.TargetTypePost,
		},
		{
			name: "violation on a comment", reasonType: "com.atproto.moderation.defs#reasonViolation",
			reason: "breaks the rules", uri: ordinaryCommentURI,
			wantReason: adminreports.ReasonOther, wantTargetType: adminreports.TargetTypeComment,
		},
		{
			name: "misleading on a postv2 without a reason", reasonType: "com.atproto.moderation.defs#reasonMisleading",
			uri:        ordinaryPostV2URI,
			wantReason: adminreports.ReasonOther, wantTargetType: adminreports.TargetTypePost,
		},
		{
			name: "sexual on a comment", reasonType: "com.atproto.moderation.defs#reasonSexual",
			reason: "unlabelled nudity", uri: ordinaryCommentURI,
			wantReason: adminreports.ReasonOther, wantTargetType: adminreports.TargetTypeComment,
		},
		{
			name: "other on a post", reasonType: "com.atproto.moderation.defs#reasonOther",
			reason: "something else", uri: ordinaryPostURI,
			wantReason: adminreports.ReasonOther, wantTargetType: adminreports.TargetTypePost,
		},
		{
			name: "ozone child-safety reason is refused", reasonType: "tools.ozone.report.defs#reasonChildSafetyCSAM",
			reason: "please review", uri: ordinaryPostURI, refused: true,
		},
		{
			name: "unknown atproto reason is refused", reasonType: "com.atproto.moderation.defs#reasonBogus",
			reason: "please review", uri: ordinaryPostURI, refused: true,
		},
		{
			name: "empty reasonType is refused", reasonType: "",
			reason: "please review", uri: ordinaryPostURI, refused: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := newAppealHarness()

			response := harness.serve(t, ordinaryReporterDID,
				ordinaryBody(test.reasonType, test.reason, test.uri, ordinaryCallerCID))

			if test.refused {
				requireXRPCError(t, response, http.StatusBadRequest, "InvalidRequest")
				requireNothingFiled(t, harness)
				return
			}

			require.Equal(t, http.StatusOK, response.Code, "body: %s", response.Body.String())
			var output map[string]any
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &output), "output must be JSON: %q", response.Body.String())
			assert.Equal(t, float64(77), output["id"])
			assert.Equal(t, test.reasonType, output["reasonType"])
			if test.reason == "" {
				assert.NotContains(t, output, "reason", "an empty reason is omitted")
			} else {
				assert.Equal(t, test.reason, output["reason"])
			}
			assert.Equal(t, map[string]any{"$type": strongRefType, "uri": test.uri, "cid": ordinaryCallerCID}, output["subject"])
			assert.Equal(t, ordinaryReporterDID, output["reportedBy"])
			if createdAt, ok := output["createdAt"].(string); assert.True(t, ok, "createdAt is a string") {
				parsed, err := time.Parse(time.RFC3339Nano, createdAt)
				if assert.NoError(t, err, "createdAt must be an RFC 3339 datetime") {
					assert.True(t, ordinaryStoredAt.Equal(parsed), "createdAt = %s, want 2026-12-01T09:30:00Z", createdAt)
				}
			}

			require.Len(t, harness.repository.reports, 1, "exactly one report filed")
			filed := harness.repository.reports[0]
			assert.Equal(t, test.wantReason, filed.Reason)
			assert.Equal(t, test.wantTargetType, filed.TargetType)
			assert.Equal(t, ordinaryReporterDID, filed.ReporterDID)
			assert.Equal(t, test.uri, filed.TargetURI)
			assert.Equal(t, test.reason, filed.Explanation)
			assert.Equal(t, adminreports.StatusOpen, filed.Status)
			assert.Nil(t, filed.SubjectCID, "an ordinary report stores no CID")
			assert.Empty(t, harness.repository.appeals, "no appeal stored")
			assert.Len(t, harness.sender.messages, 1, "one operator alert for the filed report")
		})
	}
}

func TestCreateReportOrdinaryInputValidation(t *testing.T) {
	const spamType = "com.atproto.moderation.defs#reasonSpam"

	for _, test := range []struct {
		name     string
		body     map[string]any
		accepted bool
		// reportableURI is answered reportable by the reader fake, so only the
		// handler's own collection rule can refuse the row.
		reportableURI string
	}{
		{
			name: "subject is a repoRef",
			body: map[string]any{
				"reasonType": spamType,
				"subject":    map[string]any{"$type": "com.atproto.admin.defs#repoRef", "did": "did:plc:reportedauthor"},
			},
		},
		{
			name: "repoRef carrying a Coves uri and cid",
			body: map[string]any{
				"reasonType": spamType,
				"subject": map[string]any{
					"$type": "com.atproto.admin.defs#repoRef", "did": "did:plc:reportedauthor",
					"uri": ordinaryPostURI, "cid": ordinaryCallerCID,
				},
			},
		},
		{
			name:          "strongRef to a Bluesky post",
			body:          ordinaryBody(spamType, "", "at://did:plc:reportedauthor/app.bsky.feed.post/3mabcdef2345a", ordinaryCallerCID),
			reportableURI: "at://did:plc:reportedauthor/app.bsky.feed.post/3mabcdef2345a",
		},
		{
			name:          "strongRef to a community profile",
			body:          ordinaryBody(spamType, "", "at://did:plc:reportedauthor/social.coves.community.profile/self", ordinaryCallerCID),
			reportableURI: "at://did:plc:reportedauthor/social.coves.community.profile/self",
		},
		{
			name: "cid is not a CID",
			body: ordinaryBody(spamType, "", ordinaryPostURI, "shortnoncid"),
		},
		{
			name: "cid is empty",
			body: ordinaryBody(spamType, "", ordinaryPostURI, ""),
		},
		{
			name: "cid has the right length but forbidden characters",
			body: ordinaryBody(spamType, "", ordinaryPostURI, "b"+strings.Repeat("0", 58)),
		},
		{
			name: "cid one character short",
			body: ordinaryBody(spamType, "", ordinaryPostURI, "b"+strings.Repeat("a", 57)),
		},
		{
			name: "cid one character long",
			body: ordinaryBody(spamType, "", ordinaryPostURI, "b"+strings.Repeat("a", 59)),
		},
		{
			name: "explanation of 1001 runes",
			body: ordinaryBody(spamType, strings.Repeat("é", 1001), ordinaryPostURI, ordinaryCallerCID),
		},
		{
			name:     "explanation of 1000 multibyte runes is accepted",
			body:     ordinaryBody(spamType, strings.Repeat("é", 1000), ordinaryPostURI, ordinaryCallerCID),
			accepted: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := newAppealHarness()
			if test.reportableURI != "" {
				harness.reportable.answers[test.reportableURI] = reportableAnswer{reportable: true}
			}

			response := harness.serve(t, ordinaryReporterDID, test.body)

			if test.accepted {
				require.Equal(t, http.StatusOK, response.Code, "body: %s", response.Body.String())
				require.Len(t, harness.repository.reports, 1, "the report is filed")
				assert.Equal(t, strings.Repeat("é", 1000), harness.repository.reports[0].Explanation)
				return
			}
			requireXRPCError(t, response, http.StatusBadRequest, "InvalidRequest")
			requireNothingFiled(t, harness)
		})
	}
}

// A NUL character cannot be stored, so it is refused before the service runs
// rather than failing the insert.
func TestCreateReportOrdinaryReasonWithNULRefused(t *testing.T) {
	harness := newAppealHarness()

	response := harness.serve(t, ordinaryReporterDID,
		ordinaryBody("com.atproto.moderation.defs#reasonSpam", "bad\u0000text", ordinaryPostURI, ordinaryCallerCID))

	requireXRPCError(t, response, http.StatusBadRequest, "InvalidRequest")
	assert.Empty(t, harness.reportable.asked, "the service is not called")
	requireNothingFiled(t, harness)
}

func TestCreateReportOrdinaryServiceErrors(t *testing.T) {
	for _, test := range []struct {
		name       string
		arrange    func(h *appealHarness)
		wantStatus int
		wantError  string
		// wantCreateAttempted pins that the refusal came from the store, not an
		// earlier check; otherwise the refusal must come from the reader.
		wantCreateAttempted bool
	}{
		{
			name: "subject is not reportable",
			arrange: func(h *appealHarness) {
				h.reportable.answers[ordinaryPostURI] = reportableAnswer{reportable: false}
			},
			wantStatus: http.StatusBadRequest, wantError: "InvalidRequest",
		},
		{
			name: "reportable-subject read fails",
			arrange: func(h *appealHarness) {
				h.reportable.answers[ordinaryPostURI] = reportableAnswer{err: errors.New("connection reset")}
			},
			wantStatus: http.StatusBadRequest, wantError: "InvalidRequest",
		},
		{
			name: "store fails",
			arrange: func(h *appealHarness) {
				h.repository.createErr = errors.New("connection reset")
			},
			wantStatus: http.StatusBadRequest, wantError: "InvalidRequest", wantCreateAttempted: true,
		},
		{
			name: "reporter account is erased",
			arrange: func(h *appealHarness) {
				h.repository.createErr = fmt.Errorf("insert report: %w", adminreports.ErrReporterErased)
			},
			wantStatus: http.StatusUnauthorized, wantError: "AuthRequired", wantCreateAttempted: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := newAppealHarness()
			test.arrange(harness)

			response := harness.serve(t, ordinaryReporterDID,
				ordinaryBody("com.atproto.moderation.defs#reasonSpam", "selling followers", ordinaryPostURI, ordinaryCallerCID))

			requireXRPCError(t, response, test.wantStatus, test.wantError)
			if test.wantCreateAttempted {
				assert.Equal(t, 1, harness.repository.createAttempts, "the store was asked to file the report")
			} else {
				assert.Contains(t, harness.reportable.asked, ordinaryPostURI, "the reader was asked about the subject")
				assert.Zero(t, harness.repository.createAttempts, "the store was not asked to file the report")
			}
			requireNothingFiled(t, harness)
		})
	}
}
