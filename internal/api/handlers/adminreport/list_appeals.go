package adminreport

import (
	"net/http"
	"strconv"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/api/xrpc"
	"Coves/internal/core/adminreports"
	"Coves/internal/core/comments"
	"Coves/internal/core/posts"
)

// ListAppealsHandler serves social.coves.moderation.listAppeals.
type ListAppealsHandler struct {
	service adminreports.AppealQueueService
	viewer  ReportSubjectViewer
}

// NewListAppealsHandler builds the listAppeals handler.
func NewListAppealsHandler(service adminreports.AppealQueueService, viewer ReportSubjectViewer) *ListAppealsHandler {
	return &ListAppealsHandler{service: service, viewer: viewer}
}

// appealQueueEntryOutput is listAppeals#appealQueueEntry: a report queue
// entry for the appealed subject plus the appeal's own fields.
type appealQueueEntryOutput struct {
	reportQueueEntryOutput
	AppealID         string `json:"appealId"`
	AppealedActionID string `json:"appealedActionId"`
	SubjectCID       string `json:"subjectCid"`
	AppealReason     string `json:"appealReason,omitempty"`
	AppellantDID     string `json:"appellantDid"`
}

type listAppealsOutput struct {
	Appeals []appealQueueEntryOutput `json:"appeals"`
	Cursor  string                   `json:"cursor,omitempty"`
}

// HandleListAppeals answers the listAppeals query. Each entry carries the
// subject's current view as the calling admin sees it.
func (h *ListAppealsHandler) HandleListAppeals(w http.ResponseWriter, r *http.Request) {
	callerDID := middleware.GetUserDID(r)
	if callerDID == "" {
		xrpc.WriteError(w, http.StatusUnauthorized, "AuthRequired", "Authentication required")
		return
	}
	query := r.URL.Query()
	limit := 0
	if raw := query.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			xrpc.WriteError(w, http.StatusBadRequest, "InvalidRequest", "limit must be an integer")
			return
		}
		limit = parsed
	}
	page, err := h.service.ListOpenAppeals(r.Context(), adminreports.ListAppealsRequest{Limit: limit, Cursor: query.Get("cursor")})
	if err != nil {
		handleServiceError(w, err)
		return
	}

	var postURIs, commentURIs []string
	for _, appeal := range page.Appeals {
		switch appeal.TargetType {
		case adminreports.TargetTypePost:
			postURIs = append(postURIs, appeal.TargetURI)
		case adminreports.TargetTypeComment:
			commentURIs = append(commentURIs, appeal.TargetURI)
		}
	}
	postResults := map[string]*posts.PostResult{}
	if len(postURIs) > 0 {
		if postResults, err = h.viewer.PostResults(r.Context(), callerDID, postURIs); err != nil {
			handleServiceError(w, err)
			return
		}
	}
	commentViews := map[string]*comments.CommentView{}
	commentBlocked := map[string]bool{}
	if len(commentURIs) > 0 {
		if commentViews, commentBlocked, err = h.viewer.CommentViews(r.Context(), callerDID, commentURIs); err != nil {
			handleServiceError(w, err)
			return
		}
	}

	output := listAppealsOutput{Appeals: make([]appealQueueEntryOutput, 0, len(page.Appeals)), Cursor: page.Cursor}
	for _, appeal := range page.Appeals {
		filedAt := appeal.CreatedAt.UTC().Format(time.RFC3339Nano)
		item := appealQueueEntryOutput{
			reportQueueEntryOutput: reportQueueEntryOutput{
				Subject:         appeal.TargetURI,
				SubjectType:     string(appeal.TargetType),
				Reasons:         []string{string(adminreports.ReasonAppeal)},
				ReportCount:     1,
				FirstReportedAt: filedAt,
				LastReportedAt:  filedAt,
			},
			AppealID:     strconv.FormatInt(appeal.ID, 10),
			AppealReason: appeal.Explanation,
			AppellantDID: appeal.ReporterDID,
		}
		if appeal.AppealedActionID != nil {
			item.AppealedActionID = *appeal.AppealedActionID
		}
		if appeal.SubjectCID != nil {
			item.SubjectCID = *appeal.SubjectCID
		}
		switch appeal.TargetType {
		case adminreports.TargetTypePost:
			item.Post, item.PostState = servedPost(postResults[appeal.TargetURI])
		case adminreports.TargetTypeComment:
			if commentBlocked[appeal.TargetURI] {
				item.CommentState = reportCommentStateBlocked
			} else {
				item.Comment = commentViews[appeal.TargetURI]
			}
		}
		output.Appeals = append(output.Appeals, item)
	}
	xrpc.WriteJSON(w, http.StatusOK, output)
}
