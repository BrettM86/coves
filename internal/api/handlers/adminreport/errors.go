package adminreport

import (
	"net/http"

	"Coves/internal/api/xrpc"
	"Coves/internal/core/adminreports"
)

// errorMapper maps admin report service errors to XRPC responses.
//
// Each validation sentinel gets a static message: the enumerated values in
// these are the useful part, and spelling them out beats echoing the error.
var errorMapper = xrpc.NewMapper("adminreport",
	xrpc.Sentinel(adminreports.ErrInvalidReason, http.StatusBadRequest, "InvalidReason",
		"Invalid report reason. Must be one of: csam, doxing, harassment, spam, illegal, other"),
	xrpc.Sentinel(adminreports.ErrInvalidStatus, http.StatusBadRequest, "InvalidStatus",
		"Invalid report status. Must be one of: open, reviewing, resolved, dismissed"),
	xrpc.Sentinel(adminreports.ErrInvalidTarget, http.StatusBadRequest, "InvalidTarget",
		"Invalid target URI. Must be a valid AT Protocol URI starting with at://"),
	xrpc.Sentinel(adminreports.ErrExplanationTooLong, http.StatusBadRequest, "ExplanationTooLong",
		"Explanation exceeds maximum length of 1000 characters"),
	xrpc.Sentinel(adminreports.ErrReporterRequired, http.StatusBadRequest, "ReporterRequired",
		"Reporter DID is required"),
	xrpc.Sentinel(adminreports.ErrInvalidTargetType, http.StatusBadRequest, "InvalidTargetType",
		"Invalid target type. Must be one of: post, comment"),
	xrpc.Sentinel(adminreports.ErrReporterErased, http.StatusUnauthorized, "AuthRequired",
		"Authentication required"),

	// Appeal refusals (com.atproto.moderation.createReport).
	xrpc.SentinelDetail(adminreports.ErrInvalidAppeal, http.StatusBadRequest, "InvalidRequest"),
	xrpc.Sentinel(adminreports.ErrSubjectNotIndexed, http.StatusBadRequest, "InvalidRequest",
		"The appealed subject is not indexed by this instance"),
	xrpc.Sentinel(adminreports.ErrNotSubjectAuthor, http.StatusForbidden, "NotSubjectAuthor",
		"Only the author of the subject can appeal its label"),
	xrpc.Sentinel(adminreports.ErrNoActiveLabel, http.StatusBadRequest, "NoActiveLabel",
		"The subject has no active label from this instance to appeal"),
	xrpc.Sentinel(adminreports.ErrSubjectChanged, http.StatusBadRequest, "SubjectChanged",
		"The subject has changed since the given CID"),
	xrpc.Sentinel(adminreports.ErrAppealAlreadyOpen, http.StatusBadRequest, "AppealAlreadyOpen",
		"An appeal for this subject is already open"),
	xrpc.Sentinel(adminreports.ErrAlreadyAppealed, http.StatusBadRequest, "AlreadyAppealed",
		"This version of the subject has already been appealed"),

	// Appeal decisions (social.coves.moderation.denyAppeal).
	xrpc.Sentinel(adminreports.ErrAppealNotFound, http.StatusBadRequest, "AppealNotFound",
		"No appeal has the given appealId"),
	xrpc.Sentinel(adminreports.ErrAppealAlreadyResolved, http.StatusConflict, "AppealAlreadyResolved",
		"The appeal was already decided"),

	xrpc.Match(adminreports.IsNotFound, http.StatusNotFound,
		"NotFound", "Report not found"),

	// Catch-all so a validation sentinel added to the domain without a rule
	// above still answers 400 rather than 500.
	xrpc.Match(adminreports.IsValidationError, http.StatusBadRequest,
		"InvalidRequest", "The request contains invalid data"),
)

// writeError writes a JSON error response with the given status code.
func writeError(w http.ResponseWriter, statusCode int, errorType, message string) {
	xrpc.WriteError(w, statusCode, errorType, message)
}

// handleServiceError maps service-layer errors to HTTP responses.
func handleServiceError(w http.ResponseWriter, err error) {
	errorMapper.Write(w, err)
}
