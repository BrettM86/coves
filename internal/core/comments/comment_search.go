package comments

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"Coves/internal/core/communities"
	coreerrors "Coves/internal/core/errors"
	"Coves/internal/core/posts"
)

// SearchCommentsRequest asks for one page of social.coves.feed.searchComments.
// Community is a DID once the service has resolved it; Sort is relevance, new
// or top.
type SearchCommentsRequest struct {
	Cursor    *string
	Query     string
	Community string
	Sort      string
	ViewerDID string
	Limit     int
}

const (
	maxCommentSearchQueryBytes = 500
	defaultCommentSearchLimit  = 15
	maxCommentSearchLimit      = 50
	defaultCommentSearchSort   = "relevance"
)

// CommentSearchRef is one ranked row of a comment search page: the comment,
// its thread's root post, and the root post's community.
type CommentSearchRef struct {
	URI          string
	RootURI      string
	CommunityDID string
}

// SearchRepository ranks the comments matching a search request.
type SearchRepository interface {
	SearchComments(ctx context.Context, req SearchCommentsRequest) ([]CommentSearchRef, *string, error)
}

// CommentSearchResult is a matching comment with its thread's root post.
type CommentSearchResult struct {
	Comment *CommentView    `json:"comment"`
	Post    *posts.PostView `json:"post"`
}

// SearchCommentsResponse is one page of comment search results.
type SearchCommentsResponse struct {
	Cursor   *string                `json:"cursor,omitempty"`
	Comments []*CommentSearchResult `json:"comments"`
}

// CommunityResolver resolves a community identifier to its DID.
type CommunityResolver interface {
	ResolveCommunityIdentifier(ctx context.Context, identifier string) (string, error)
}

// WithCommentSearch installs the search repository and the community resolver
// SearchComments uses.
func WithCommentSearch(repo SearchRepository, resolver CommunityResolver) CommentServiceOption {
	return func(s *commentService) {
		s.searchRepo = repo
		s.communityResolver = resolver
	}
}

// SearchComments returns one page of comments matching req.Query, each with
// its thread's root post, in ranking order. The query is trimmed, sort
// defaults to relevance and limit to 15; an empty or over-500-byte query, an
// unknown sort or a limit outside 1-50 is a validation error. A community
// filter is resolved to its DID first: one that does not resolve is
// ErrCommunityNotFound, a malformed one a validation error. The repository
// page already applies the viewer's visibility rules, viewer blocks included;
// a result is still dropped when hydration no longer serves it whole (no
// comment view, a placeholder view, a commenter the viewer blocked, a comment
// now under a different root post, or a root post with no view or by an
// author the viewer blocked). The ranking cursor is returned unchanged so
// pagination never skips the rows that follow. A signed-in viewer on a
// service with no block checker fails the request.
func (s *commentService) SearchComments(ctx context.Context, req SearchCommentsRequest) (*SearchCommentsResponse, error) {
	if s.searchRepo == nil {
		return nil, errors.New("comment service has no search repository configured")
	}
	if err := normalizeSearchCommentsRequest(&req); err != nil {
		return nil, err
	}
	if req.ViewerDID != "" && s.blockChecker == nil {
		return nil, errors.New("searchComments for a signed-in viewer requires a block checker")
	}

	if req.Community != "" {
		if s.communityResolver == nil {
			return nil, errors.New("comment service has no community resolver configured")
		}
		communityDID, err := s.communityResolver.ResolveCommunityIdentifier(ctx, req.Community)
		if err != nil {
			if communities.IsNotFound(err) {
				return nil, ErrCommunityNotFound
			}
			if communities.IsValidationError(err) {
				return nil, coreerrors.NewValidationError("community", err.Error())
			}
			return nil, fmt.Errorf("failed to resolve community identifier: %w", err)
		}
		req.Community = communityDID
	}

	refs, cursor, err := s.searchRepo.SearchComments(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to search comments: %w", err)
	}
	results := make([]*CommentSearchResult, 0, len(refs))
	if len(refs) == 0 {
		return &SearchCommentsResponse{Comments: results, Cursor: cursor}, nil
	}

	commentURIs := make([]string, 0, len(refs))
	rootURIs := make([]string, 0, len(refs))
	for _, ref := range refs {
		commentURIs = append(commentURIs, ref.URI)
		rootURIs = append(rootURIs, ref.RootURI)
	}
	commentViews, _, err := s.GetCommentViewsByURIs(ctx, commentURIs, req.ViewerDID)
	if err != nil {
		return nil, fmt.Errorf("failed to hydrate matching comments: %w", err)
	}
	// The ranked page already left out root posts by authors the viewer
	// blocked; the root posts are checked again for a block made since.
	postViews, err := s.servablePostViews(ctx, rootURIs, req.ViewerDID)
	if err != nil {
		return nil, fmt.Errorf("failed to hydrate matching comments' root posts: %w", err)
	}

	for _, ref := range refs {
		commentView := commentViews[ref.URI]
		rootView := postViews[ref.RootURI]
		// A comment whose author the viewer blocked has no view.
		if commentView == nil || commentView.IsDeleted || rootView == nil {
			continue
		}
		// A comment deleted and re-created at the same URI under another
		// thread after ranking no longer belongs to the ranked root post.
		if commentView.Post == nil || commentView.Post.URI != ref.RootURI {
			continue
		}
		// Hydration does not resolve the comment's community; the ranked row
		// did.
		commentView.CommunityDID = ref.CommunityDID
		results = append(results, &CommentSearchResult{Comment: commentView, Post: rootView})
	}

	return &SearchCommentsResponse{Comments: results, Cursor: cursor}, nil
}

// normalizeSearchCommentsRequest trims the query, applies the sort and limit
// defaults, and rejects parameters outside their bounds.
func normalizeSearchCommentsRequest(req *SearchCommentsRequest) error {
	req.Query = strings.TrimSpace(req.Query)
	if req.Query == "" {
		return coreerrors.NewValidationError("q", "q parameter is required")
	}
	if len(req.Query) > maxCommentSearchQueryBytes {
		return coreerrors.NewValidationError("q", fmt.Sprintf("q must not exceed %d bytes", maxCommentSearchQueryBytes))
	}

	if req.Sort == "" {
		req.Sort = defaultCommentSearchSort
	}
	switch req.Sort {
	case "relevance", "new", "top":
	default:
		return coreerrors.NewValidationError("sort", "sort must be one of: relevance, new, top")
	}

	if req.Limit == 0 {
		req.Limit = defaultCommentSearchLimit
	}
	if req.Limit < 1 || req.Limit > maxCommentSearchLimit {
		return coreerrors.NewValidationError("limit", fmt.Sprintf("limit must be between 1 and %d", maxCommentSearchLimit))
	}
	return nil
}

// GetPost returns the result's root post, so the shared viewer-state helpers
// can populate it.
func (r *CommentSearchResult) GetPost() *posts.PostView { return r.Post }
