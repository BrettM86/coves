package community

import (
	"errors"
	"log/slog"
	"net/http"

	"Coves/internal/api/xrpc"
	"Coves/internal/core/communities"
)

// errorMapper maps community service errors to XRPC responses.
//
// The PDS rules this package used to spell out by hand now come from xrpc's
// shared rules, along with dead sessions and request-lifecycle errors. That
// also closed two gaps: a rate-limited or oversized write to the PDS answered
// 500 here, because those two sentinels were the ones the hand-written switch
// happened to omit.
var errorMapper = xrpc.NewMapper("community",
	// Ahead of the generic conflict rule, which matches this sentinel too.
	xrpc.Sentinel(communities.ErrHandleTaken, http.StatusConflict,
		"NameTaken", "Community handle is already taken"),

	creationLimitRefusal,

	xrpc.Sentinel(communities.ErrSubscriptionConflict, http.StatusConflict,
		"SubscriptionConflict", "The subscription changed while it was being updated; try again"),

	xrpc.Sentinel(communities.ErrUnauthorized, http.StatusForbidden,
		"Forbidden", "You do not have permission to perform this action"),
	xrpc.Sentinel(communities.ErrCommunityBlockScopeRequired, http.StatusForbidden,
		"OAuthScopeRequired", "Sign out and back in to authorize community blocking."),
	xrpc.Sentinel(communities.ErrMemberBanned, http.StatusForbidden,
		"Blocked", "You are blocked from this community"),
	xrpc.Sentinel(communities.ErrCommunityRemoved, http.StatusForbidden,
		"CommunityRemoved", "This community has been removed by the instance"),
	// communities.ErrAmbiguousCommunity (name@origin matching more than one
	// row) is mapped by the shared rules: every handler that resolves a
	// community identifier can surface it, not just this one.

	// The domain's own predicates. Their sentinel text is written for the
	// client, so it doubles as the message.
	xrpc.MatchDetail(communities.IsNotFound, http.StatusNotFound, "NotFound"),
	xrpc.MatchDetail(communities.IsConflict, http.StatusConflict, "AlreadyExists"),
	xrpc.MatchDetail(communities.IsValidationError, http.StatusBadRequest, "InvalidRequest"),
)

// creationLimitRefusal answers a create refused by a community creation limit
// with 429, named after the limit that was reached.
func creationLimitRefusal(err error) (xrpc.Mapping, bool) {
	var limitErr *communities.CreationLimitError
	if !errors.As(err, &limitErr) {
		return xrpc.Mapping{}, false
	}
	code := "RateLimitExceeded"
	if limitErr.Code == communities.CreationLimitAccountWeekly {
		code = "TooManyCommunities"
	}
	return xrpc.Mapping{Status: http.StatusTooManyRequests, Code: code, Message: limitErr.Error()}, true
}

// writeError writes an XRPC error response.
func writeError(w http.ResponseWriter, status int, code, message string) {
	xrpc.WriteError(w, status, code, message)
}

// handleServiceError converts service errors to appropriate HTTP responses.
//
// ErrHostingRecordUnavailable is answered before the mapper: the server could
// not write the community's hosting record, so the create stopped before the
// profile and a retry resumes it. The mapper's dead-session check runs ahead
// of every rule, and a refused server login carries pds.ErrUnauthorized, which
// must not be answered as the creator's own session needing sign-in.
func handleServiceError(w http.ResponseWriter, err error) {
	if errors.Is(err, communities.ErrHostingRecordUnavailable) {
		// The answer carries no detail, so the cause is logged here. The
		// wrapped error holds PDS status text and record keys, never the
		// server password or session tokens.
		slog.Error("community create failed: hosting record unavailable", "error", err)
		writeError(w, http.StatusServiceUnavailable, "PDSUnavailable",
			"The community could not be created right now; try again")
		return
	}
	errorMapper.Write(w, err)
}
