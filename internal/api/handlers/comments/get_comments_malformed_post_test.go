package comments

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"Coves/internal/core/comments"
	"Coves/internal/core/feedgen"
	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"
)

// notFoundPostReader answers every post lookup with posts.ErrNotFound. Any
// other PostReader method is the nil embedded interface and panics if called,
// so a test using it also proves GetComments touched nothing else first.
type notFoundPostReader struct {
	comments.PostReader
}

func (notFoundPostReader) GetRawIndexedRow(context.Context, string) (*posts.Post, error) {
	return nil, posts.ErrNotFound
}

// unusedCommentGenerator satisfies the registry's comments-hot builtin; no row
// here reaches the point of asking it for replies.
type unusedCommentGenerator struct{}

func (unusedCommentGenerator) CommentSkeleton(context.Context, feedgen.CommentSkeletonRequest) (feedgen.CommentSkeletonPage, error) {
	return feedgen.CommentSkeletonPage{}, nil
}

// A malformed post parameter is a client error. This drives the real core
// comments service (no database: validation runs before any repository call)
// behind the real ServiceAdapter, handler and error mapper, as production wires
// them, so it fails whichever half of the defect is left unfixed — an unmapped
// service error, or a validation that only checks the at:// prefix.
func TestGetComments_MalformedPostIsInvalidRequest(t *testing.T) {
	tests := []struct {
		name       string
		post       string
		wantStatus int
		wantCode   string
	}{
		{"post without the at:// scheme", "x", http.StatusBadRequest, "InvalidRequest"},
		{"at:// prefix with an invalid authority", "at://garbage", http.StatusBadRequest, "InvalidRequest"},
		{"at:// prefix with spaces in the authority", "at://not a uri/x", http.StatusBadRequest, "InvalidRequest"},
		{"well-formed AT-URI for a post that is not indexed", testPostURI, http.StatusNotFound, "RootNotFound"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			registry := feedgen.NewRegistry("did:web:instance.test",
				feedgen.CommentsHotBuiltin(unusedCommentGenerator{}))
			core := comments.NewCommentService(nil, nil, notFoundPostReader{}, nil, nil, nil, nil,
				comments.WithFeedRegistry(registry))

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet,
				"/xrpc/social.coves.community.comment.getComments?"+url.Values{"post": {tt.post}}.Encode(), nil)
			NewGetCommentsHandler(NewServiceAdapter(core), nil, moderation.NewAllowlistAuthority(nil), "did:plc:testinstance").
				HandleGetComments(rec, req)

			assertXRPCError(t, rec, tt.wantStatus, tt.wantCode)
		})
	}
}
