package feed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"Coves/internal/api/reqbody"
	"Coves/internal/api/xrpc"
	"Coves/internal/core/feedgen"
	"Coves/internal/core/posts"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

const (
	// maxInteractions is the most interactions one sendInteractions call may
	// carry. It is a runtime check: the published lexicon has no maxLength.
	maxInteractions = 100
	// maxSeenItemLength is the longest item URI that is stored as seen.
	maxSeenItemLength = 512
)

// seenEvents are the interaction events stored as seen. Short names do not
// match.
var seenEvents = map[string]bool{
	"social.coves.feed.defs#interactionSeen":  true,
	"social.coves.feed.defs#clickthroughItem": true,
}

// SeenPostWriter stores the posts a viewer has seen in a feed.
type SeenPostWriter interface {
	StoreSeenPosts(ctx context.Context, viewerDID string, postURIs []string) error
}

// SendInteractionsHandler serves POST /xrpc/social.coves.feed.sendInteractions.
type SendInteractionsHandler struct {
	registry *feedgen.Registry
	writer   SeenPostWriter
}

// NewSendInteractionsHandler creates a sendInteractions handler.
func NewSendInteractionsHandler(registry *feedgen.Registry, writer SeenPostWriter) *SendInteractionsHandler {
	return &SendInteractionsHandler{registry: registry, writer: writer}
}

type sendInteractionsInput struct {
	Feed         string        `json:"feed"`
	Interactions []interaction `json:"interactions"`
}

type interaction struct {
	Item  string `json:"item"`
	Event string `json:"event"`
}

// HandleSendInteractions handles POST social.coves.feed.sendInteractions. It
// stores seen and clickthrough events on post URIs for the signed-in viewer
// and accepts and drops every other interaction.
func (h *SendInteractionsHandler) HandleSendInteractions(w http.ResponseWriter, r *http.Request) {
	viewerDID := requestViewerDID(r)
	if viewerDID == "" {
		writeError(w, http.StatusUnauthorized, "AuthenticationRequired", "User must be authenticated to send interactions")
		return
	}

	var input sendInteractionsInput
	if !xrpc.DecodeJSON(w, r, reqbody.LimitLarge, &input) {
		return
	}

	if input.Feed == "" {
		writeError(w, http.StatusBadRequest, "InvalidRequest", "feed is required")
		return
	}
	if _, err := syntax.ParseATURI(input.Feed); err != nil {
		writeError(w, http.StatusBadRequest, "InvalidRequest", "feed must be an at-uri")
		return
	}
	builtin, ok := h.registry.Lookup(input.Feed)
	if !ok {
		writeError(w, http.StatusBadRequest, "UnknownFeed", "The requested feed is not a known feed generator")
		return
	}
	if !builtin.AcceptsInteractions {
		writeError(w, http.StatusBadRequest, "InvalidRequest", "The feed does not accept interactions")
		return
	}
	if input.Interactions == nil {
		writeError(w, http.StatusBadRequest, "InvalidRequest", "interactions is required")
		return
	}
	if len(input.Interactions) > maxInteractions {
		writeError(w, http.StatusBadRequest, "InvalidRequest",
			fmt.Sprintf("interactions accepts at most %d items", maxInteractions))
		return
	}

	postURIs := seenPostURIs(input.Interactions)
	if len(postURIs) > 0 {
		if err := h.writer.StoreSeenPosts(r.Context(), viewerDID, postURIs); err != nil {
			// Clients flush interactions as an app or tab backgrounds, so a
			// canceled or timed-out write is routine. The mapper's shared
			// request-lifecycle rules answer 400 RequestCanceled or 504 Timeout.
			if ctxErr := r.Context().Err(); ctxErr != nil {
				err = ctxErr
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				slog.Debug("sendInteractions: storing seen posts ended with the request", slog.String("error", err.Error()))
				errorMapper.Write(w, err)
				return
			}
			// The error is logged without the viewer DID or the post URIs, so
			// no log line ties a viewer to what they saw.
			slog.Error("sendInteractions: storing seen posts failed", slog.String("error", err.Error()))
			writeError(w, http.StatusInternalServerError, "InternalServerError", "Failed to store interactions")
			return
		}
	}

	xrpc.WriteJSON(w, http.StatusOK, struct{}{})
}

// seenPostURIs is the distinct item URIs of the seen and clickthrough events
// that name a post by a DID authority, in first-seen order.
func seenPostURIs(interactions []interaction) []string {
	uris := make([]string, 0, len(interactions))
	included := make(map[string]bool, len(interactions))
	for _, item := range interactions {
		if !seenEvents[item.Event] || len(item.Item) > maxSeenItemLength || included[item.Item] {
			continue
		}
		uri, err := syntax.ParseATURI(item.Item)
		if err != nil || !uri.Authority().IsDID() || !posts.IsPostCollection(uri.Collection().String()) || uri.RecordKey() == "" {
			continue
		}
		included[item.Item] = true
		uris = append(uris, item.Item)
	}
	return uris
}
