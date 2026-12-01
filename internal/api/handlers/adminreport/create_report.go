package adminreport

import (
	"net/http"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/api/reqbody"
	"Coves/internal/api/xrpc"
	"Coves/internal/core/adminreports"
)

const (
	// appealReasonType is the only reasonType this instance labeler accepts;
	// other report reasons go through social.coves.admin.submitReport.
	appealReasonType = "com.atproto.moderation.defs#reasonAppeal"

	// strongRefSubjectType is the subject type an appeal must use: it names the
	// record version being appealed.
	strongRefSubjectType = "com.atproto.repo.strongRef"
)

// CreateReportHandler serves com.atproto.moderation.createReport, the appeal
// intake for instance labels.
type CreateReportHandler struct {
	service adminreports.Service
}

// NewCreateReportHandler creates a handler for com.atproto.moderation.createReport.
func NewCreateReportHandler(service adminreports.Service) *CreateReportHandler {
	return &CreateReportHandler{service: service}
}

// createReportInput is the upstream createReport input. modTool is accepted
// and ignored.
type createReportInput struct {
	ReasonType string              `json:"reasonType"`
	Reason     string              `json:"reason"`
	Subject    createReportSubject `json:"subject"`
}

// createReportSubject holds the fields of either union member; Type decides
// which one the caller sent.
type createReportSubject struct {
	Type string `json:"$type"`
	URI  string `json:"uri"`
	CID  string `json:"cid"`
}

// strongRefOutput is a com.atproto.repo.strongRef as an output union member.
type strongRefOutput struct {
	Type string `json:"$type"`
	URI  string `json:"uri"`
	CID  string `json:"cid"`
}

// createReportOutput is exactly the upstream createReport output: a PDS
// proxying this call validates the response against that lexicon.
type createReportOutput struct {
	ID         int64           `json:"id"`
	ReasonType string          `json:"reasonType"`
	Reason     string          `json:"reason,omitempty"`
	Subject    strongRefOutput `json:"subject"`
	ReportedBy string          `json:"reportedBy"`
	CreatedAt  string          `json:"createdAt"`
}

// HandleCreateReport handles POST /xrpc/com.atproto.moderation.createReport.
func (h *CreateReportHandler) HandleCreateReport(w http.ResponseWriter, r *http.Request) {
	// The medium tier admits a reason at the lexicon's 20,000-byte ceiling,
	// even when JSON escaping inflates it.
	var input createReportInput
	if !xrpc.DecodeJSON(w, r, reqbody.LimitMedium, &input) {
		return
	}

	userDID := middleware.GetUserDID(r)
	if userDID == "" {
		writeError(w, http.StatusUnauthorized, "AuthRequired", "Authentication required")
		return
	}

	if input.ReasonType != appealReasonType {
		writeError(w, http.StatusBadRequest, "InvalidRequest",
			"This labeler accepts only "+appealReasonType+" reports")
		return
	}
	if input.Subject.Type != strongRefSubjectType || input.Subject.URI == "" || input.Subject.CID == "" {
		writeError(w, http.StatusBadRequest, "InvalidRequest",
			"An appeal subject must be a "+strongRefSubjectType+" with uri and cid")
		return
	}

	report, err := h.service.SubmitAppeal(r.Context(), adminreports.AppealRequest{
		ReporterDID: userDID,
		SubjectURI:  input.Subject.URI,
		SubjectCID:  input.Subject.CID,
		Reason:      input.Reason,
	})
	if err != nil {
		handleServiceError(w, err)
		return
	}

	xrpc.WriteJSON(w, http.StatusOK, createReportOutput{
		ID:         report.ID,
		ReasonType: appealReasonType,
		Reason:     report.Explanation,
		Subject: strongRefOutput{
			Type: strongRefSubjectType,
			URI:  report.TargetURI,
			CID:  *report.SubjectCID,
		},
		ReportedBy: report.ReporterDID,
		CreatedAt:  report.CreatedAt.UTC().Format(time.RFC3339Nano),
	})
}
