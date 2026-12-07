package moderation

import (
	"context"
	"errors"
	"net/http"

	"Coves/internal/api/xrpc"
	"Coves/internal/core/moderation"
)

// CommunityContentLabelActions runs community content labels and their
// retractions.
type CommunityContentLabelActions interface {
	LabelContent(ctx context.Context, req moderation.CommunityLabelContentRequest) (*moderation.CommunityActionResult, error)
	RetractContentLabel(ctx context.Context, req moderation.CommunityRetractContentLabelRequest) (*moderation.CommunityActionResult, error)
}

// CommunityContentLabelHandler serves social.coves.community.labelContent and
// social.coves.community.retractContentLabel. Both answer with the post
// procedures' output: the contentLabel record's URI, the subject's community
// version after the action, the action written and whether the decision was
// already in place.
type CommunityContentLabelHandler struct {
	service CommunityContentLabelActions
}

// NewCommunityContentLabelHandler builds the handler over the service.
func NewCommunityContentLabelHandler(service CommunityContentLabelActions) *CommunityContentLabelHandler {
	return &CommunityContentLabelHandler{service: service}
}

// HandleLabelContent serves social.coves.community.labelContent: the
// authenticated caller, a moderator of the subject's community or an
// instance admin, marks a post or comment nsfw with the community's
// authority. It must run behind InstanceAdminMiddleware.RequireAuthenticated,
// which sets the caller DID.
func (h *CommunityContentLabelHandler) HandleLabelContent(w http.ResponseWriter, r *http.Request) {
	if !requireMutationPOSTJSON(w, r) {
		return
	}
	var input struct {
		Subject         string `json:"subject"`
		CID             string `json:"cid"`
		LabelValue      string `json:"labelValue"`
		ExpectedVersion *int64 `json:"expectedVersion"`
		IdempotencyKey  string `json:"idempotencyKey"`
	}
	if !decodeMutationRequest(w, r, &input) {
		return
	}
	actorDID, ok := requireCommunityPostInput(w, r, input.ExpectedVersion)
	if !ok {
		return
	}
	result, err := h.service.LabelContent(r.Context(), moderation.CommunityLabelContentRequest{
		ActorDID: actorDID, SubjectURI: input.Subject, SubjectCID: input.CID, LabelValue: input.LabelValue,
		ExpectedVersion: *input.ExpectedVersion, IdempotencyKey: input.IdempotencyKey,
	})
	writeCommunityContentLabelResult(w, "labelContent", result, err)
}

// HandleRetractContentLabel serves social.coves.community.retractContentLabel:
// the authenticated caller, a moderator of the community that marked the
// subject or an instance admin, retracts the mark. It must run behind
// InstanceAdminMiddleware.RequireAuthenticated.
func (h *CommunityContentLabelHandler) HandleRetractContentLabel(w http.ResponseWriter, r *http.Request) {
	if !requireMutationPOSTJSON(w, r) {
		return
	}
	var input struct {
		Subject         string `json:"subject"`
		LabelValue      string `json:"labelValue"`
		ExpectedVersion *int64 `json:"expectedVersion"`
		IdempotencyKey  string `json:"idempotencyKey"`
	}
	if !decodeMutationRequest(w, r, &input) {
		return
	}
	actorDID, ok := requireCommunityPostInput(w, r, input.ExpectedVersion)
	if !ok {
		return
	}
	result, err := h.service.RetractContentLabel(r.Context(), moderation.CommunityRetractContentLabelRequest{
		ActorDID: actorDID, SubjectURI: input.Subject, LabelValue: input.LabelValue,
		ExpectedVersion: *input.ExpectedVersion, IdempotencyKey: input.IdempotencyKey,
	})
	writeCommunityContentLabelResult(w, "retractContentLabel", result, err)
}

// writeCommunityContentLabelResult writes a label procedure's output, or its
// error: the label refusals here, the rest as the post and comment
// procedures map them.
func writeCommunityContentLabelResult(w http.ResponseWriter, procedure string, result *moderation.CommunityActionResult, err error) {
	switch {
	case err == nil:
		writeCommunityStandResult(w, procedure, "subject", result, nil)
	case errors.Is(err, moderation.ErrUnsupportedLabel):
		xrpc.WriteError(w, http.StatusBadRequest, "UnsupportedLabel", "A community may only set the nsfw label")
	case errors.Is(err, moderation.ErrContentChanged):
		xrpc.WriteError(w, http.StatusConflict, "ContentChanged", "The subject changed since it was reviewed; review the current version")
	case errors.Is(err, moderation.ErrSubjectRemoved):
		xrpc.WriteError(w, http.StatusConflict, "SubjectRemoved", "The subject is removed and cannot be marked")
	case errors.Is(err, moderation.ErrRateLimited):
		xrpc.WriteError(w, http.StatusTooManyRequests, "RateLimitExceeded", "Too many content labels; try again later")
	default:
		writeCommunityStandError(w, procedure, "subject", err)
	}
}
