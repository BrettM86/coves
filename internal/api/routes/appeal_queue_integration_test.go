//go:build integration

package routes_test

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"Coves/internal/api/handlers/adminreport"
	"Coves/internal/api/routes"
	"Coves/internal/core/adminreports"
	"Coves/internal/core/notifications"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// appealRowState is everything a refused denial must leave unchanged.
type appealRowState struct {
	status     string
	resolvedBy sql.NullString
	resolvedAt sql.NullTime
}

func readAppealRowState(t *testing.T, db *sql.DB, id int64) appealRowState {
	t.Helper()
	var state appealRowState
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT status, resolved_by, resolved_at FROM admin_reports WHERE id = $1`, id,
	).Scan(&state.status, &state.resolvedBy, &state.resolvedAt))
	return state
}

// TestAppealQueueRoutesRequireAdmin: an authenticated caller who is not an
// instance admin is refused listAppeals and denyAppeal with Forbidden through
// the real route registration, and the refused denial leaves the open appeal
// as it was.
func TestAppealQueueRoutesRequireAdmin(t *testing.T) {
	f := newContentLabelRouteFixture(t)
	postURI := f.insertPost("labelled post whose author appeals")
	f.label(t, postURI, "v0", "")

	gates, err := notifications.NewModerationOutcomeGates(f.instanceDID, notifications.TrustNoBridgeHosts{})
	require.NoError(t, err)
	reportRepo := postgres.NewAdminReportRepository(f.db, gates)
	subjectReader, ok := reportRepo.(adminreports.AppealSubjectReader)
	require.True(t, ok, "the admin report repository is the appeal subject reader")
	appealQueueRepo, ok := reportRepo.(adminreports.AppealQueueRepository)
	require.True(t, ok, "the admin report repository is the appeal queue repository")
	appeal, err := adminreports.NewService(reportRepo, adminreports.WithAppealSubjectReader(subjectReader)).SubmitAppeal(t.Context(),
		adminreports.AppealRequest{ReporterDID: f.authorDID, SubjectURI: postURI, SubjectCID: f.postCID, Reason: "the image is a painting"})
	require.NoError(t, err)
	require.NotNil(t, appeal)

	mux := chi.NewRouter()
	routes.RegisterAppealQueueRoutes(mux, f.adminAuth, adminreports.NewAppealQueueService(appealQueueRepo),
		adminreport.NewReportSubjectViewer(f.postService, f.commentService))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	before := readAppealRowState(t, f.db, appeal.ID)
	require.Equal(t, "open", before.status)

	listResponse := moderationAcceptanceRequest(t, server.Client(), http.MethodGet,
		server.URL+"/xrpc/social.coves.moderation.listAppeals", f.nonAdminToken, nil)
	requireXRPCError(t, listResponse, http.StatusForbidden, "Forbidden")

	denyResponse := moderationAcceptanceRequest(t, server.Client(), http.MethodPost,
		server.URL+"/xrpc/social.coves.moderation.denyAppeal", f.nonAdminToken, map[string]any{
			"appealId": strconv.FormatInt(appeal.ID, 10), "idempotencyKey": testkit.UniqueIDWithPrefix(t, "deny"),
		})
	requireXRPCError(t, denyResponse, http.StatusForbidden, "Forbidden")
	require.Equal(t, before, readAppealRowState(t, f.db, appeal.ID), "a refused denial must not change the appeal")
}

// TestAppealQueueListsOpenAppealsNewestFirst: through the real route
// registration, an admin's listAppeals serves the open post and comment
// appeals newest first as queue entries with their subject views and appeal
// fields, never the resolved one; limit=1 and the returned cursor page from
// the first to the second (I1, R6).
func TestAppealQueueListsOpenAppealsNewestFirst(t *testing.T) {
	f := newContentLabelRouteFixture(t)
	postURI := f.insertPost("appealed labelled post")
	postLabelID, _ := f.label(t, postURI, "v0", "")
	const commentCID = "bafyreiappealqueuecomment"
	commentURI := moderationAcceptanceInsertComment(t, f.db, f.authorDID, postURI, f.postCID, postURI, f.postCID,
		commentCID, "appealed labelled comment")
	commentLabel := moderationAcceptanceBody(t, f.post(t, contentLabelRouteLabelPath, f.adminToken, map[string]any{
		"subject": map[string]string{"uri": commentURI, "cid": commentCID}, "labelValue": "nsfw",
		"expectedVersion": "v0", "idempotencyKey": testkit.UniqueIDWithPrefix(t, "label"),
	}))
	require.Equal(t, "applied", commentLabel["outcome"])
	commentLabelID := modlogID(t, modlogAction(t, commentLabel["action"], true))
	resolvedURI := f.insertPost("resolved appeal post")
	f.label(t, resolvedURI, "v0", "")

	gates, err := notifications.NewModerationOutcomeGates(f.instanceDID, notifications.TrustNoBridgeHosts{})
	require.NoError(t, err)
	reportRepo := postgres.NewAdminReportRepository(f.db, gates)
	subjectReader, ok := reportRepo.(adminreports.AppealSubjectReader)
	require.True(t, ok, "the admin report repository is the appeal subject reader")
	appealQueueRepo, ok := reportRepo.(adminreports.AppealQueueRepository)
	require.True(t, ok, "the admin report repository is the appeal queue repository")
	appeals := adminreports.NewService(reportRepo, adminreports.WithAppealSubjectReader(subjectReader))
	submit := func(uri, cid, createdAt string) int64 {
		t.Helper()
		appeal, err := appeals.SubmitAppeal(t.Context(), adminreports.AppealRequest{
			ReporterDID: f.authorDID, SubjectURI: uri, SubjectCID: cid, Reason: "the image is a painting",
		})
		require.NoError(t, err)
		require.NotNil(t, appeal)
		_, err = f.db.ExecContext(t.Context(), `UPDATE admin_reports SET created_at = $2 WHERE id = $1`, appeal.ID, createdAt)
		require.NoError(t, err)
		return appeal.ID
	}
	postAppealID := submit(postURI, f.postCID, "2026-11-21T09:30:00Z")
	commentAppealID := submit(commentURI, commentCID, "2026-11-20T08:00:00Z")
	resolvedAppealID := submit(resolvedURI, f.postCID, "2026-11-22T10:00:00Z")
	require.NoError(t, reportRepo.UpdateStatus(t.Context(), resolvedAppealID, string(adminreports.StatusResolved), f.adminDID, "reviewed"))

	mux := chi.NewRouter()
	routes.RegisterAppealQueueRoutes(mux, f.adminAuth, adminreports.NewAppealQueueService(appealQueueRepo),
		adminreport.NewReportSubjectViewer(f.postService, f.commentService))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	list := func(query string) ([]any, any) {
		t.Helper()
		body := moderationAcceptanceBody(t, moderationAcceptanceRequest(t, server.Client(), http.MethodGet,
			server.URL+"/xrpc/social.coves.moderation.listAppeals"+query, f.adminToken, nil))
		return moderationAcceptanceArray(t, body["appeals"]), body["cursor"]
	}
	requirePostEntry := func(entry map[string]any) {
		t.Helper()
		assert.Equal(t, postURI, entry["subject"])
		assert.Equal(t, "post", entry["subjectType"])
		assert.Equal(t, []any{"appeal"}, entry["reasons"])
		assert.EqualValues(t, 1, entry["reportCount"])
		assert.Equal(t, "2026-11-21T09:30:00Z", entry["firstReportedAt"])
		assert.Equal(t, "2026-11-21T09:30:00Z", entry["lastReportedAt"])
		assert.Equal(t, strconv.FormatInt(postAppealID, 10), entry["appealId"])
		assert.Equal(t, postLabelID, entry["appealedActionId"])
		assert.Equal(t, f.postCID, entry["subjectCid"])
		assert.Equal(t, "the image is a painting", entry["appealReason"])
		assert.Equal(t, f.authorDID, entry["appellantDid"])
		assert.Equal(t, postURI, moderationAcceptanceObject(t, entry["post"])["uri"], "the post's view")
		assert.NotContains(t, entry, "postState")
	}
	requireCommentEntry := func(entry map[string]any) {
		t.Helper()
		assert.Equal(t, commentURI, entry["subject"])
		assert.Equal(t, "comment", entry["subjectType"])
		assert.Equal(t, "2026-11-20T08:00:00Z", entry["firstReportedAt"])
		assert.Equal(t, strconv.FormatInt(commentAppealID, 10), entry["appealId"])
		assert.Equal(t, commentLabelID, entry["appealedActionId"])
		assert.Equal(t, commentCID, entry["subjectCid"])
		assert.Equal(t, "the image is a painting", entry["appealReason"])
		assert.Equal(t, f.authorDID, entry["appellantDid"])
		assert.Equal(t, commentURI, moderationAcceptanceObject(t, entry["comment"])["uri"], "the comment's view")
		assert.NotContains(t, entry, "commentState")
	}

	all, _ := list("")
	require.Len(t, all, 2, "the two open appeals, not the resolved one")
	requirePostEntry(moderationAcceptanceObject(t, all[0]))
	requireCommentEntry(moderationAcceptanceObject(t, all[1]))

	first, cursor := list("?limit=1")
	require.Len(t, first, 1)
	requirePostEntry(moderationAcceptanceObject(t, first[0]))
	cursorText, ok := cursor.(string)
	require.True(t, ok, "a first page of one names a cursor, got %#v", cursor)
	require.NotEmpty(t, cursorText)
	second, _ := list("?" + url.Values{"limit": {"1"}, "cursor": {cursorText}}.Encode())
	require.Len(t, second, 1)
	requireCommentEntry(moderationAcceptanceObject(t, second[0]))
}
