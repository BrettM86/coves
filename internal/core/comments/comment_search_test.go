package comments

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"Coves/internal/core/communities"
	coreerrors "Coves/internal/core/errors"
	"Coves/internal/core/posts"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The ranked page is A, B, C, which is reverse URI order, so a result list in
// any other order did not come from the ranking.
const (
	searchViewerDID     = "did:plc:searchviewer"
	searchCommenterDID  = "did:plc:searchcommenter"
	searchRootAuthorDID = "did:plc:searchrootauthor"
	searchCommentA      = "at://did:plc:searchcommenter/social.coves.community.comment/zzz"
	searchCommentB      = "at://did:plc:searchcommenter/social.coves.community.comment/mmm"
	searchCommentC      = "at://did:plc:searchcommenter/social.coves.community.comment/aaa"
	searchRootA         = "at://did:plc:searchrootauthor/social.coves.community.postv2/roota"
	searchRootB         = "at://did:plc:searchrootauthor/social.coves.community.postv2/rootb"
	searchRootC         = "at://did:plc:searchrootauthor/social.coves.community.postv2/rootc"
	searchCommunityA    = "did:plc:searchcommunitya"
	searchCommunityB    = "did:plc:searchcommunityb"
	searchCommunityC    = "did:plc:searchcommunityc"
	searchPageCursor    = "c1"
	searchRequestCursor = "this-page"
)

// fakeCommentSearchRepository answers SearchComments with a fixed page and
// records the request it received.
type fakeCommentSearchRepository struct {
	page   []CommentSearchRef
	cursor *string
	err    error
	got    *SearchCommentsRequest
}

func (r *fakeCommentSearchRepository) SearchComments(_ context.Context, req SearchCommentsRequest) ([]CommentSearchRef, *string, error) {
	captured := req
	r.got = &captured
	if r.err != nil {
		return nil, nil, r.err
	}
	return r.page, r.cursor, nil
}

// fakeSearchCommunityResolver resolves identifiers from a fixed map, or fails
// with err, and records each identifier it was asked for.
type fakeSearchCommunityResolver struct {
	dids  map[string]string
	err   error
	asked []string
}

func (r *fakeSearchCommunityResolver) ResolveCommunityIdentifier(_ context.Context, identifier string) (string, error) {
	r.asked = append(r.asked, identifier)
	if r.err != nil {
		return "", r.err
	}
	did, ok := r.dids[identifier]
	if !ok {
		return "", fmt.Errorf("community not found for handle %s: %w", identifier, communities.ErrCommunityNotFound)
	}
	return did, nil
}

// commentSearchFixture is a ranked page A, B, C, each a top-level comment on
// its own root post in its own community, all indexed and visible, so with no
// change the service serves the whole page.
type commentSearchFixture struct {
	commentRepo *mockCommentRepo
	postRepo    *mockPostRepo
	repository  *fakeCommentSearchRepository
	resolver    *fakeSearchCommunityResolver
	blocks      *likesAuthorBlocks
	// withoutBlockChecker builds the service with no block checker installed.
	withoutBlockChecker bool
}

func newCommentSearchFixture() *commentSearchFixture {
	cursor := searchPageCursor
	f := &commentSearchFixture{
		commentRepo: newMockCommentRepo(),
		postRepo:    newMockPostRepo(),
		repository: &fakeCommentSearchRepository{
			page: []CommentSearchRef{
				{URI: searchCommentA, RootURI: searchRootA, CommunityDID: searchCommunityA},
				{URI: searchCommentB, RootURI: searchRootB, CommunityDID: searchCommunityB},
				{URI: searchCommentC, RootURI: searchRootC, CommunityDID: searchCommunityC},
			},
			cursor: &cursor,
		},
		resolver: &fakeSearchCommunityResolver{dids: map[string]string{
			"gaming.community.coves.social": "did:plc:searchgaming",
		}},
		blocks: &likesAuthorBlocks{},
	}
	for _, comment := range []*Comment{
		createTestComment(searchCommentA, searchCommenterDID, "commenter.test", searchRootA, searchRootA, 0),
		createTestComment(searchCommentB, searchCommenterDID, "commenter.test", searchRootB, searchRootB, 0),
		createTestComment(searchCommentC, searchCommenterDID, "commenter.test", searchRootC, searchRootC, 0),
	} {
		f.commentRepo.comments[comment.URI] = comment
	}
	f.postRepo.views = map[string]*posts.PostView{}
	for _, uri := range []string{searchRootA, searchRootB, searchRootC} {
		f.postRepo.views[uri] = &posts.PostView{URI: uri, Author: &posts.AuthorView{DID: searchRootAuthorDID}}
	}
	return f
}

// searchRequest is the request search sends for community.
func searchRequest(community string) SearchCommentsRequest {
	cursor := searchRequestCursor
	return SearchCommentsRequest{
		Query: "quick", Community: community, Sort: "relevance", Limit: 15, Cursor: &cursor, ViewerDID: searchViewerDID,
	}
}

func (f *commentSearchFixture) search(t *testing.T, community string) (*SearchCommentsResponse, error) {
	t.Helper()
	return f.searchWith(t, searchRequest(community))
}

func (f *commentSearchFixture) searchWith(t *testing.T, req SearchCommentsRequest) (*SearchCommentsResponse, error) {
	t.Helper()
	userRepo := newMockUserRepo()
	userRepo.users[searchCommenterDID] = createTestUser(searchCommenterDID, "commenter.test")
	options := []CommentServiceOption{WithCommentSearch(f.repository, f.resolver)}
	if !f.withoutBlockChecker {
		options = append(options, WithBlockChecker(f.blocks))
	}
	service := NewCommentService(f.commentRepo, userRepo, f.postRepo, newMockCommunityRepo(), nil, nil, nil, options...)
	return service.SearchComments(context.Background(), req)
}

// searchPairs renders each result as "comment URI @ post URI | community".
func searchPairs(response *SearchCommentsResponse) []string {
	pairs := make([]string, 0, len(response.Comments))
	for _, result := range response.Comments {
		var commentURI, communityDID, postURI string
		if result.Comment != nil {
			commentURI, communityDID = result.Comment.URI, result.Comment.CommunityDID
		}
		if result.Post != nil {
			postURI = result.Post.URI
		}
		pairs = append(pairs, commentURI+" @ "+postURI+" | "+communityDID)
	}
	return pairs
}

func TestSearchComments_ResolvesTheCommunityFilter(t *testing.T) {
	t.Run("a community identifier reaches the repository as its resolved DID", func(t *testing.T) {
		f := newCommentSearchFixture()

		response, err := f.search(t, "gaming.community.coves.social")

		require.NoError(t, err)
		require.NotNil(t, response)
		assert.Equal(t, []string{"gaming.community.coves.social"}, f.resolver.asked)
		require.NotNil(t, f.repository.got, "the repository was never asked")
		cursor := searchRequestCursor
		assert.Equal(t, SearchCommentsRequest{
			Query: "quick", Community: "did:plc:searchgaming", Sort: "relevance", Limit: 15, Cursor: &cursor, ViewerDID: searchViewerDID,
		}, *f.repository.got)
	})

	t.Run("no community: the resolver is not consulted and the repository gets no filter", func(t *testing.T) {
		f := newCommentSearchFixture()

		response, err := f.search(t, "")

		require.NoError(t, err)
		require.NotNil(t, response)
		assert.Empty(t, f.resolver.asked, "an absent community filter must not be resolved")
		require.NotNil(t, f.repository.got, "the repository was never asked")
		assert.Equal(t, "", f.repository.got.Community)
	})

	t.Run("a community that does not resolve is ErrCommunityNotFound", func(t *testing.T) {
		f := newCommentSearchFixture()

		response, err := f.search(t, "missing.community.coves.social")

		assert.ErrorIs(t, err, ErrCommunityNotFound)
		assert.Nil(t, response)
		assert.Nil(t, f.repository.got, "the repository must not be asked for an unknown community")
	})

	t.Run("a malformed community identifier is a validation error", func(t *testing.T) {
		f := newCommentSearchFixture()
		f.resolver.err = communities.NewValidationError("identifier", "scoped identifier must include @ symbol (!name@instance)")

		response, err := f.search(t, "!gaming")

		require.Error(t, err)
		assert.True(t, coreerrors.IsValidationError(err),
			"a resolver validation error must stay a validation error (InvalidRequest), got %v", err)
		assert.NotErrorIs(t, err, ErrCommunityNotFound)
		assert.Nil(t, response)
		assert.Nil(t, f.repository.got, "the repository must not be asked for a malformed community")
	})
}

// TestSearchComments_DropsResultsHydrationNoLongerServes proves the service
// keeps the ranking order, pairs each comment with its root post, carries the
// ranked row's community onto the comment view, drops a result whose comment
// or root post hydration no longer serves (it became invisible between
// ranking and hydration), and returns the ranking cursor unchanged.
func TestSearchComments_DropsResultsHydrationNoLongerServes(t *testing.T) {
	resultA := searchCommentA + " @ " + searchRootA + " | " + searchCommunityA
	resultB := searchCommentB + " @ " + searchRootB + " | " + searchCommunityB
	resultC := searchCommentC + " @ " + searchRootC + " | " + searchCommunityC
	tests := []struct {
		name   string
		change func(f *commentSearchFixture)
		want   []string
	}{
		{
			name:   "nothing to drop: ranking order, each comment with its root post and community",
			change: func(*commentSearchFixture) {},
			want:   []string{resultA, resultB, resultC},
		},
		{
			name:   "comment B no longer indexed",
			change: func(f *commentSearchFixture) { delete(f.commentRepo.comments, searchCommentB) },
			want:   []string{resultA, resultC},
		},
		{
			name: "comment C deleted after ranking (placeholder view)",
			change: func(f *commentSearchFixture) {
				deletedAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
				reason := DeletionReasonAuthor
				f.commentRepo.comments[searchCommentC].DeletedAt = &deletedAt
				f.commentRepo.comments[searchCommentC].DeletionReason = &reason
			},
			want: []string{resultA, resultB},
		},
		{
			name: "comment C's author blocked by the viewer after ranking",
			change: func(f *commentSearchFixture) {
				f.commentRepo.blockedCommentURIs = map[string]bool{searchCommentC: true}
			},
			want: []string{resultA, resultB},
		},
		{
			name:   "comment C's root post no longer served",
			change: func(f *commentSearchFixture) { delete(f.postRepo.views, searchRootC) },
			want:   []string{resultA, resultB},
		},
		{
			name: "comment B's root post author blocked by the viewer after ranking",
			change: func(f *commentSearchFixture) {
				blockedAuthor := "did:plc:searchblockedrootauthor"
				f.postRepo.views[searchRootB].Author = &posts.AuthorView{DID: blockedAuthor}
				f.blocks.blocked = map[string]bool{blockedAuthor: true}
			},
			want: []string{resultA, resultC},
		},
		{
			name: "comment B re-created at the same URI under a different root after ranking",
			change: func(f *commentSearchFixture) {
				otherRoot := "at://did:plc:searchrootauthor/social.coves.community.postv2/otherroot"
				f.commentRepo.comments[searchCommentB] = createTestComment(searchCommentB, searchCommenterDID, "commenter.test", otherRoot, otherRoot, 0)
				f.postRepo.views[otherRoot] = &posts.PostView{URI: otherRoot, Author: &posts.AuthorView{DID: searchRootAuthorDID}}
			},
			want: []string{resultA, resultC},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCommentSearchFixture()
			tt.change(f)

			response, err := f.search(t, "")

			require.NoError(t, err)
			require.NotNil(t, response)
			assert.Equal(t, tt.want, searchPairs(response))
			require.NotNil(t, response.Cursor, "the ranking cursor must survive dropped results")
			assert.Equal(t, searchPageCursor, *response.Cursor)
		})
	}
}

func TestSearchComments_RepositoryErrorsFailTheRequest(t *testing.T) {
	lookupFailed := errors.New("lookup failed")
	tests := []struct {
		name    string
		err     error
		wantErr error
	}{
		{name: "the repository rejects the cursor", err: fmt.Errorf("decode comment search cursor: %w", ErrInvalidCursor), wantErr: ErrInvalidCursor},
		{name: "the repository query fails", err: lookupFailed, wantErr: lookupFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCommentSearchFixture()
			f.repository.err = tt.err

			response, err := f.search(t, "")

			assert.ErrorIs(t, err, tt.wantErr)
			assert.Nil(t, response)
		})
	}
}

// TestSearchComments_HydrationErrorsFailTheRequest proves a failure to
// hydrate the ranked page, or to check the viewer's blocks on its root post
// authors, fails the request rather than serving an empty page with a live
// cursor, as does a signed-in viewer on a service with no block checker.
func TestSearchComments_HydrationErrorsFailTheRequest(t *testing.T) {
	lookupFailed := errors.New("lookup failed")
	tests := []struct {
		name    string
		change  func(f *commentSearchFixture)
		wantErr error
	}{
		{
			name:    "comment hydration fails",
			change:  func(f *commentSearchFixture) { f.commentRepo.getByURIsBatchErr = lookupFailed },
			wantErr: lookupFailed,
		},
		{
			name:    "root post hydration fails",
			change:  func(f *commentSearchFixture) { f.postRepo.viewsErr = lookupFailed },
			wantErr: lookupFailed,
		},
		{
			name:    "root post author block check fails",
			change:  func(f *commentSearchFixture) { f.blocks.err = lookupFailed },
			wantErr: lookupFailed,
		},
		{
			name:   "signed-in viewer on a service with no block checker",
			change: func(f *commentSearchFixture) { f.withoutBlockChecker = true },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCommentSearchFixture()
			tt.change(f)

			response, err := f.search(t, "")

			require.Error(t, err)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			}
			assert.Nil(t, response)
		})
	}
}

// TestSearchComments_ValidatesParameters proves the service itself trims the
// query and applies the sort and limit defaults before the repository sees
// them, and rejects out-of-range parameters as validation errors without
// asking the resolver or the repository.
func TestSearchComments_ValidatesParameters(t *testing.T) {
	t.Run("normalizes the request the repository receives", func(t *testing.T) {
		tests := []struct {
			name   string
			change func(req *SearchCommentsRequest)
			want   func(req *SearchCommentsRequest)
		}{
			{
				name:   "query is trimmed",
				change: func(req *SearchCommentsRequest) { req.Query = "  quick \t" },
				want:   func(req *SearchCommentsRequest) { req.Query = "quick" },
			},
			{
				name:   "empty sort defaults to relevance",
				change: func(req *SearchCommentsRequest) { req.Sort = "" },
				want:   func(req *SearchCommentsRequest) { req.Sort = "relevance" },
			},
			{
				name:   "zero limit defaults to 15",
				change: func(req *SearchCommentsRequest) { req.Limit = 0 },
				want:   func(req *SearchCommentsRequest) { req.Limit = 15 },
			},
			{
				name:   "a 500-byte query, sort top and limit 50 are accepted",
				change: func(req *SearchCommentsRequest) { req.Query, req.Sort, req.Limit = strings.Repeat("a", 500), "top", 50 },
				want:   func(req *SearchCommentsRequest) { req.Query, req.Sort, req.Limit = strings.Repeat("a", 500), "top", 50 },
			},
			{
				name:   "sort new and limit 1 are accepted",
				change: func(req *SearchCommentsRequest) { req.Sort, req.Limit = "new", 1 },
				want:   func(req *SearchCommentsRequest) { req.Sort, req.Limit = "new", 1 },
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				f := newCommentSearchFixture()
				req := searchRequest("")
				tt.change(&req)
				want := searchRequest("")
				tt.want(&want)

				response, err := f.searchWith(t, req)

				require.NoError(t, err)
				require.NotNil(t, response)
				require.NotNil(t, f.repository.got, "the repository was never asked")
				assert.Equal(t, want, *f.repository.got)
			})
		}
	})

	t.Run("rejects invalid parameters", func(t *testing.T) {
		tests := []struct {
			name   string
			change func(req *SearchCommentsRequest)
		}{
			{name: "empty query", change: func(req *SearchCommentsRequest) { req.Query = "" }},
			{name: "whitespace-only query", change: func(req *SearchCommentsRequest) { req.Query = " \t\n " }},
			{name: "501-byte query", change: func(req *SearchCommentsRequest) { req.Query = strings.Repeat("a", 501) }},
			{name: "unknown sort", change: func(req *SearchCommentsRequest) { req.Sort = "hot" }},
			{name: "negative limit", change: func(req *SearchCommentsRequest) { req.Limit = -1 }},
			{name: "limit 51", change: func(req *SearchCommentsRequest) { req.Limit = 51 }},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				f := newCommentSearchFixture()
				req := searchRequest("gaming.community.coves.social")
				tt.change(&req)

				response, err := f.searchWith(t, req)

				require.Error(t, err)
				assert.True(t, coreerrors.IsValidationError(err), "want a validation error, got %v", err)
				assert.Nil(t, response)
				assert.Empty(t, f.resolver.asked, "an invalid request must not resolve its community")
				assert.Nil(t, f.repository.got, "an invalid request must not reach the repository")
			})
		}
	})
}
