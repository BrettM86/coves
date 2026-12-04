package adminreport

import (
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"Coves/internal/api/middleware"
	"Coves/internal/api/reqbody"
	"Coves/internal/api/xrpc"
	"Coves/internal/core/adminreports"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

const (
	// appealReasonType routes a report to the appeal intake; every other
	// accepted reasonType files an ordinary report.
	appealReasonType = "com.atproto.moderation.defs#reasonAppeal"

	// strongRefSubjectType is the subject type an appeal must use: it names the
	// record version being appealed.
	strongRefSubjectType = "com.atproto.repo.strongRef"
)

// ordinaryReasons maps each accepted ordinary reasonType to the Coves reason
// the report is filed under.
var ordinaryReasons = map[string]adminreports.Reason{
	"com.atproto.moderation.defs#reasonSpam":       adminreports.ReasonSpam,
	"com.atproto.moderation.defs#reasonRude":       adminreports.ReasonHarassment,
	"com.atproto.moderation.defs#reasonViolation":  adminreports.ReasonOther,
	"com.atproto.moderation.defs#reasonMisleading": adminreports.ReasonOther,
	"com.atproto.moderation.defs#reasonSexual":     adminreports.ReasonOther,
	"com.atproto.moderation.defs#reasonOther":      adminreports.ReasonOther,
}

// ordinaryReportCollections are the record collections an ordinary report may
// name.
var ordinaryReportCollections = map[string]bool{
	"social.coves.community.post":    true,
	"social.coves.community.postv2":  true,
	"social.coves.community.comment": true,
}

// strictCIDPattern is a CIDv1 in lowercase base32, the only CID shape Coves
// records carry. syntax.ParseCID is more lenient than this.
var strictCIDPattern = regexp.MustCompile(`^b[a-z2-7]{58}$`)

// CreateReportHandler serves com.atproto.moderation.createReport: the appeal
// intake for instance labels and the ordinary report intake for Coves posts
// and comments.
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
		reason, ok := ordinaryReasons[input.ReasonType]
		if !ok {
			writeError(w, http.StatusBadRequest, "InvalidRequest",
				"This labeler does not accept "+input.ReasonType+" reports")
			return
		}
		h.handleOrdinaryReport(w, r, userDID, reason, input)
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

// handleOrdinaryReport files a non-appeal report on a Coves post or comment.
// Every refusal answers 400 InvalidRequest except an erased reporter, which
// gets the existing 401 AuthRequired refusal.
func (h *CreateReportHandler) handleOrdinaryReport(
	w http.ResponseWriter, r *http.Request, userDID string, reason adminreports.Reason, input createReportInput,
) {
	if message := validateOrdinarySubject(input); message != "" {
		writeError(w, http.StatusBadRequest, "InvalidRequest", message)
		return
	}

	report, err := h.service.SubmitOrdinaryReport(r.Context(), adminreports.OrdinaryReportRequest{
		ReporterDID: userDID,
		SubjectURI:  input.Subject.URI,
		Reason:      string(reason),
		Explanation: input.Reason,
	})
	if err != nil {
		if errors.Is(err, adminreports.ErrReporterErased) {
			handleServiceError(w, err)
			return
		}
		if !errors.Is(err, adminreports.ErrSubjectNotReportable) && !adminreports.IsValidationError(err) {
			slog.Error("ordinary report refused after a service failure",
				"subject_uri", input.Subject.URI, "error", err)
		}
		writeError(w, http.StatusBadRequest, "InvalidRequest", "This subject cannot be reported")
		return
	}

	xrpc.WriteJSON(w, http.StatusOK, createReportOutput{
		ID:         report.ID,
		ReasonType: input.ReasonType,
		Reason:     report.Explanation,
		Subject: strongRefOutput{
			Type: strongRefSubjectType,
			URI:  input.Subject.URI,
			CID:  input.Subject.CID,
		},
		ReportedBy: report.ReporterDID,
		CreatedAt:  report.CreatedAt.UTC().Format(time.RFC3339Nano),
	})
}

// validateOrdinarySubject returns why an ordinary report's input is refused,
// or "" when it is acceptable.
func validateOrdinarySubject(input createReportInput) string {
	if input.Subject.Type != strongRefSubjectType {
		return "A report subject must be a " + strongRefSubjectType
	}
	uri, err := syntax.ParseATURI(input.Subject.URI)
	if err != nil || uri.RecordKey() == "" || !ordinaryReportCollections[uri.Collection().String()] {
		return "A report subject must be a Coves post or comment"
	}
	if !strictCIDPattern.MatchString(input.Subject.CID) {
		return "The subject cid is not a CID"
	}
	if utf8.RuneCountInString(input.Reason) > adminreports.MaxExplanationLength {
		return "The reason exceeds 1000 characters"
	}
	// Postgres text cannot hold a NUL, so the insert would fail.
	if strings.ContainsRune(input.Reason, 0) {
		return "The reason contains a NUL character"
	}
	return ""
}
