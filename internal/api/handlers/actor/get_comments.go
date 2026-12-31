package actor

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"Coves/internal/api/handlers/common"
	"Coves/internal/api/middleware"
	"Coves/internal/core/comments"
	"Coves/internal/core/moderation"
	"Coves/internal/core/users"
	"Coves/internal/core/votes"
)

// GetCommentsHandler handles actor comment retrieval
type GetCommentsHandler struct {
	commentService comments.Service
	userService    users.UserService
	voteService    votes.Service
	authority      moderation.Authority
	instanceDID    string
	communities    moderation.CommunityViewer
	SavedLookup    common.SavedLookup
}

// NewGetCommentsHandler creates a new actor comments handler
func NewGetCommentsHandler(
	commentService comments.Service,
	userService users.UserService,
	voteService votes.Service,
) *GetCommentsHandler {
	return &GetCommentsHandler{
		commentService: commentService,
		userService:    userService,
		voteService:    voteService,
	}
}

// WithViewerModeration makes the handler report, in viewer.moderation, the
// moderation actions an instance admin viewer may take on each comment.
func (h *GetCommentsHandler) WithViewerModeration(authority moderation.Authority, instanceDID string) *GetCommentsHandler {
	if authority == nil || instanceDID == "" {
		panic("actor.GetCommentsHandler.WithViewerModeration: authority and instanceDID are required")
	}
	h.authority = authority
	h.instanceDID = instanceDID
	return h
}

// HandleGetComments retrieves comments by an actor (user)
// GET /xrpc/social.coves.actor.getComments?actor={did_or_handle}&community=...&limit=50&cursor=...
func (h *GetCommentsHandler) HandleGetComments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Parse query parameters
	req, err := h.parseRequest(r)
	if err != nil {
		// More than one bridged user matches a name@host actor: 409 AmbiguousActor
		if errors.Is(err, users.ErrAmbiguousUser) {
			handleServiceError(w, err)
			return
		}

		// Check if it's an actor not found error (from handle resolution)
		var actorNotFound *actorNotFoundError
		if errors.As(err, &actorNotFound) {
			writeError(w, http.StatusNotFound, "ActorNotFound", "Actor not found")
			return
		}

		// Check if it's an infrastructure failure during resolution
		// (database down, DNS failures, network errors, etc.)
		var resolutionFailed *resolutionFailedError
		if errors.As(err, &resolutionFailed) {
			log.Printf("ERROR: Actor resolution infrastructure failure: %v", err)
			writeError(w, http.StatusInternalServerError, "InternalServerError", "Failed to resolve actor identity")
			return
		}

		writeError(w, http.StatusBadRequest, "InvalidRequest", err.Error())
		return
	}

	// Get viewer DID for populating viewer state (optional)
	viewerDID := middleware.GetUserDID(r)
	if viewerDID != "" {
		req.ViewerDID = &viewerDID
	}

	// Get actor comments from service
	response, err := h.commentService.GetActorComments(r.Context(), req)
	if err != nil {
		handleCommentServiceError(w, err)
		return
	}

	// Populate viewer vote state and moderation actions if authenticated
	if response != nil {
		var cards common.ResponseCards
		response = new(*response)
		response.Comments = slices.Clone(response.Comments)
		for i, comment := range response.Comments {
			response.Comments[i] = cards.Comment(comment)
		}
		h.populateViewerVoteState(r, response)
		common.PopulateCommentViewerModeration(r, h.authority, h.instanceDID, response.Comments)
		common.PopulateCommentCommunityViewerModeration(r, h.communities, response.Comments)
		h.SavedLookup.Populate(r, nil, response.Comments)
	}

	// Pre-encode response to buffer before writing headers
	// This ensures we can return a proper error if encoding fails
	responseBytes, err := json.Marshal(response)
	if err != nil {
		log.Printf("ERROR: Failed to encode actor comments response: %v", err)
		writeError(w, http.StatusInternalServerError, "InternalServerError", "Failed to encode response")
		return
	}

	// Return comments
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(responseBytes); err != nil {
		log.Printf("ERROR: Failed to write actor comments response: %v", err)
	}
}

// parseRequest parses query parameters into GetActorCommentsRequest
func (h *GetCommentsHandler) parseRequest(r *http.Request) (*comments.GetActorCommentsRequest, error) {
	req := &comments.GetActorCommentsRequest{}

	// Required: actor (handle or DID)
	actor := r.URL.Query().Get("actor")
	if actor == "" {
		return nil, &validationError{field: "actor", message: "actor parameter is required"}
	}
	// Validate actor length to prevent DoS via massive strings
	// Max DID length is ~2048 chars (did:plc: is 8 + 24 base32 = 32, but did:web: can be longer)
	// Max handle length is 253 chars (DNS limit)
	const maxActorLength = 2048
	if len(actor) > maxActorLength {
		return nil, &validationError{field: "actor", message: "actor parameter exceeds maximum length"}
	}

	// Resolve actor to DID if it's a handle
	actorDID, err := resolveActorDID(r.Context(), h.userService, actor)
	if err != nil {
		return nil, err
	}
	req.ActorDID = actorDID

	// Optional: community (handle or DID)
	req.Community = r.URL.Query().Get("community")

	// Optional: limit (default: 50, max: 100)
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		limit, err := strconv.Atoi(limitStr)
		if err != nil {
			return nil, &validationError{field: "limit", message: "limit must be a valid integer"}
		}
		req.Limit = limit
	}

	// Optional: cursor
	if cursor := r.URL.Query().Get("cursor"); cursor != "" {
		req.Cursor = &cursor
	}

	return req, nil
}

// populateViewerVoteState enriches comment views with the authenticated user's vote state
func (h *GetCommentsHandler) populateViewerVoteState(r *http.Request, response *comments.GetActorCommentsResponse) {
	if response == nil {
		return
	}
	common.PopulateCommentViewerVoteState(r, h.voteService, response.Comments)
}

// handleCommentServiceError maps service errors to HTTP responses
func handleCommentServiceError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}

	errStr := err.Error()

	// Check for validation errors
	if strings.Contains(errStr, "invalid request") {
		writeError(w, http.StatusBadRequest, "InvalidRequest", errStr)
		return
	}

	// Check for not found errors
	if comments.IsNotFound(err) || strings.Contains(errStr, "not found") {
		writeError(w, http.StatusNotFound, "NotFound", "Resource not found")
		return
	}

	// Check for authorization errors
	if errors.Is(err, comments.ErrNotAuthorized) {
		writeError(w, http.StatusForbidden, "NotAuthorized", "Not authorized")
		return
	}

	// Default to internal server error
	log.Printf("ERROR: Comment service error: %v", err)
	writeError(w, http.StatusInternalServerError, "InternalServerError", "An unexpected error occurred")
}

// validationError represents a validation error for a specific field
type validationError struct {
	field   string
	message string
}

func (e *validationError) Error() string {
	return e.message
}

// WithCommunityViewerModeration makes the handler report, in
// viewer.communityModeration, the community moderation actions the viewer may
// take on each comment.
func (h *GetCommentsHandler) WithCommunityViewerModeration(viewer moderation.CommunityViewer) *GetCommentsHandler {
	if viewer == nil {
		panic("actor.GetCommentsHandler.WithCommunityViewerModeration: viewer is required")
	}
	h.communities = viewer
	return h
}
