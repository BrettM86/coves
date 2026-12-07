package adminreport

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/api/reqbody"
	"Coves/internal/api/xrpc"
	"Coves/internal/core/adminreports"
)

// communityAppealErrors maps the refusals of
// social.coves.community.appealContentLabel to its lexicon errors.
var communityAppealErrors = xrpc.NewMapper("community-appeal",
	xrpc.Sentinel(adminreports.ErrReporterErased, http.StatusUnauthorized, "AuthRequired",
		"Authentication required"),
	xrpc.SentinelDetail(adminreports.ErrInvalidAppeal, http.StatusBadRequest, "InvalidRequest"),
	xrpc.Sentinel(adminreports.ErrSubjectNotIndexed, http.StatusBadRequest, "InvalidRequest",
		"The appealed subject is not indexed by this instance"),
	xrpc.Sentinel(adminreports.ErrNotSubjectAuthor, http.StatusForbidden, "NotSubjectAuthor",
		"Only the author of the subject can appeal its community mark"),
	xrpc.Sentinel(adminreports.ErrNoActiveLabel, http.StatusBadRequest, "NoActiveLabel",
		"The subject has no active community mark to appeal"),
	xrpc.Sentinel(adminreports.ErrNotAppealable, http.StatusBadRequest, "NotAppealable",
		"The community that marked the subject is not hosted here or is removed"),
	xrpc.Sentinel(adminreports.ErrSubjectChanged, http.StatusBadRequest, "SubjectChanged",
		"The subject has changed since the given CID"),
	xrpc.Sentinel(adminreports.ErrAppealAlreadyOpen, http.StatusBadRequest, "AppealAlreadyOpen",
		"An appeal of this subject's community mark is already open"),
	xrpc.Sentinel(adminreports.ErrAlreadyAppealed, http.StatusBadRequest, "AlreadyAppealed",
		"This version of the subject has already been appealed to the community"),
)

// communityDenyAppealErrors maps the refusals of
// social.coves.community.denyAppeal to its lexicon errors.
var communityDenyAppealErrors = xrpc.NewMapper("community-deny-appeal",
	xrpc.SentinelDetail(adminreports.ErrInvalidAppeal, http.StatusBadRequest, "InvalidRequest"),
	xrpc.Sentinel(adminreports.ErrCommunityQueueForbidden, http.StatusForbidden, "Forbidden",
		"Not a moderator of the appeal's community, or the community is not hosted here or is removed"),
	xrpc.Sentinel(adminreports.ErrCommunityAuthorityUnavailable, http.StatusServiceUnavailable, "ModerationUnavailable",
		"The moderation service is temporarily unavailable"),
	xrpc.Sentinel(adminreports.ErrAppealNotFound, http.StatusBadRequest, "AppealNotFound",
		"No community appeal has the given appealId"),
	xrpc.Sentinel(adminreports.ErrAppealAlreadyResolved, http.StatusConflict, "AppealAlreadyResolved",
		"The appeal was already decided"),
)

// CommunityAppealHandler serves social.coves.community.appealContentLabel.
type CommunityAppealHandler struct {
	service adminreports.Service
}

// NewCommunityAppealHandler builds the appealContentLabel handler.
func NewCommunityAppealHandler(service adminreports.Service) *CommunityAppealHandler {
	return &CommunityAppealHandler{service: service}
}

type appealContentLabelInput struct {
	Subject struct {
		URI string `json:"uri"`
		CID string `json:"cid"`
	} `json:"subject"`
	Reason string `json:"reason"`
}

type appealContentLabelOutput struct {
	AppealID  string `json:"appealId"`
	CreatedAt string `json:"createdAt"`
}

// HandleAppealContentLabel files the authenticated caller's appeal of the
// community mark on their post or comment.
func (h *CommunityAppealHandler) HandleAppealContentLabel(w http.ResponseWriter, r *http.Request) {
	callerDID := middleware.GetUserDID(r)
	if callerDID == "" {
		xrpc.WriteError(w, http.StatusUnauthorized, "AuthRequired", "Authentication required")
		return
	}
	// The medium tier admits a reason at the lexicon's 20,000-byte ceiling,
	// even when JSON escaping inflates it.
	var input appealContentLabelInput
	if !xrpc.DecodeJSON(w, r, reqbody.LimitMedium, &input) {
		return
	}
	appeal, err := h.service.SubmitCommunityAppeal(r.Context(), adminreports.AppealRequest{
		ReporterDID: callerDID,
		SubjectURI:  input.Subject.URI,
		SubjectCID:  input.Subject.CID,
		Reason:      input.Reason,
	})
	if err != nil {
		communityAppealErrors.Write(w, err)
		return
	}
	xrpc.WriteJSON(w, http.StatusOK, appealContentLabelOutput{
		AppealID:  strconv.FormatInt(appeal.ID, 10),
		CreatedAt: appeal.CreatedAt.UTC().Format(time.RFC3339Nano),
	})
}

// CommunityAppealDenier denies community appeals.
// *adminreports.CommunityAppealDenialService satisfies it.
type CommunityAppealDenier interface {
	DenyAppeal(ctx context.Context, req adminreports.DenyCommunityAppealRequest) (*adminreports.Report, error)
}

// CommunityDenyAppealHandler serves social.coves.community.denyAppeal.
type CommunityDenyAppealHandler struct {
	service CommunityAppealDenier
}

// NewCommunityDenyAppealHandler builds the community denyAppeal handler.
func NewCommunityDenyAppealHandler(service CommunityAppealDenier) *CommunityDenyAppealHandler {
	return &CommunityDenyAppealHandler{service: service}
}

// HandleDenyAppeal denies a community appeal as the authenticated caller.
func (h *CommunityDenyAppealHandler) HandleDenyAppeal(w http.ResponseWriter, r *http.Request) {
	callerDID := middleware.GetUserDID(r)
	if callerDID == "" {
		xrpc.WriteError(w, http.StatusUnauthorized, "AuthRequired", "Authentication required")
		return
	}
	var input denyAppealInput
	if !xrpc.DecodeJSON(w, r, reqbody.LimitSmall, &input) {
		return
	}
	denied, err := h.service.DenyAppeal(r.Context(), adminreports.DenyCommunityAppealRequest{
		AppealID:       input.AppealID,
		CallerDID:      callerDID,
		IdempotencyKey: input.IdempotencyKey,
	})
	if err != nil {
		communityDenyAppealErrors.Write(w, err)
		return
	}
	output := denyAppealOutput{AppealID: strconv.FormatInt(denied.ID, 10), Status: string(denied.Status)}
	if denied.AppealOutcome != nil {
		output.Outcome = *denied.AppealOutcome
	}
	if denied.ResolvedAt != nil {
		output.ResolvedAt = denied.ResolvedAt.UTC().Format(time.RFC3339Nano)
	}
	xrpc.WriteJSON(w, http.StatusOK, output)
}
