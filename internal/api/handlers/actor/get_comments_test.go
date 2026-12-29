package actor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/core/comments"
	"Coves/internal/core/posts"
	"Coves/internal/core/users"
	"Coves/internal/core/votes"

	oauthlib "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// mockCommentService implements a comment service interface for testing
type mockCommentService struct {
	getActorCommentsFunc func(ctx context.Context, req *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error)
	getActorLikesFunc    func(ctx context.Context, req *comments.GetActorLikesRequest) (*comments.ActorLikesResponse, error)
}

func (m *mockCommentService) GetActorLikes(ctx context.Context, req *comments.GetActorLikesRequest) (*comments.ActorLikesResponse, error) {
	if m.getActorLikesFunc != nil {
		return m.getActorLikesFunc(ctx, req)
	}
	return &comments.ActorLikesResponse{Feed: []*comments.LikedItem{}}, nil
}

func (m *mockCommentService) GetActorComments(ctx context.Context, req *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error) {
	if m.getActorCommentsFunc != nil {
		return m.getActorCommentsFunc(ctx, req)
	}
	return &comments.GetActorCommentsResponse{
		Comments: []*comments.CommentView{},
		Cursor:   nil,
	}, nil
}

// Implement other Service methods as no-ops
func (m *mockCommentService) GetComments(ctx context.Context, req *comments.GetCommentsRequest) (*comments.GetCommentsResponse, error) {
	return nil, nil
}

func (m *mockCommentService) CreateComment(ctx context.Context, session *oauthlib.ClientSessionData, req comments.CreateCommentRequest) (*comments.CreateCommentResponse, error) {
	return nil, nil
}

func (m *mockCommentService) UpdateComment(ctx context.Context, session *oauthlib.ClientSessionData, req comments.UpdateCommentRequest) (*comments.UpdateCommentResponse, error) {
	return nil, nil
}

func (m *mockCommentService) DeleteComment(ctx context.Context, session *oauthlib.ClientSessionData, req comments.DeleteCommentRequest) error {
	return nil
}

func (m *mockCommentService) GetCommentViewsByURIs(ctx context.Context, uris []string, viewerDID string) (map[string]*comments.CommentView, map[string]bool, error) {
	return nil, nil, nil
}

func (m *mockCommentService) SearchComments(ctx context.Context, req comments.SearchCommentsRequest) (*comments.SearchCommentsResponse, error) {
	return nil, nil
}

// mockUserServiceForComments implements users.UserService for testing getComments
type mockUserServiceForComments struct {
	users.HydratedAuthorPromoter
	resolveHandleToDIDFunc func(ctx context.Context, handle string) (string, error)
	// resolveActorIdentifierToDIDFunc answers ResolveActorIdentifierToDID; when
	// nil the call falls back to ResolveHandleToDID so handle-only tests keep
	// one place to model resolution.
	resolveActorIdentifierToDIDFunc func(ctx context.Context, identifier string) (string, error)
}

func (m *mockUserServiceForComments) CreateUser(ctx context.Context, req users.CreateUserRequest) (*users.User, error) {
	return nil, nil
}

func (m *mockUserServiceForComments) GetUserByDID(ctx context.Context, did string) (*users.User, error) {
	return nil, nil
}

func (m *mockUserServiceForComments) GetUserByHandle(ctx context.Context, handle string) (*users.User, error) {
	return nil, nil
}

func (m *mockUserServiceForComments) UpdateHandle(ctx context.Context, did, newHandle string) (*users.User, error) {
	return nil, nil
}

func (m *mockUserServiceForComments) UpdateVerifiedIdentity(ctx context.Context, did, handle, pdsURL string) (*users.User, error) {
	return nil, nil
}

func (m *mockUserServiceForComments) ResolveHandleToDID(ctx context.Context, handle string) (string, error) {
	if m.resolveHandleToDIDFunc != nil {
		return m.resolveHandleToDIDFunc(ctx, handle)
	}
	return "did:plc:testuser", nil
}

func (m *mockUserServiceForComments) ResolveActorIdentifierToDID(ctx context.Context, identifier string) (string, error) {
	if m.resolveActorIdentifierToDIDFunc != nil {
		return m.resolveActorIdentifierToDIDFunc(ctx, identifier)
	}
	return m.ResolveHandleToDID(ctx, identifier)
}

func (m *mockUserServiceForComments) RegisterAccount(ctx context.Context, req users.RegisterAccountRequest) (*users.RegisterAccountResponse, error) {
	return nil, nil
}

func (m *mockUserServiceForComments) CreateHostedAccount(ctx context.Context, req users.CreateHostedAccountRequest) (*users.CreateHostedAccountResponse, error) {
	return nil, nil
}

func (m *mockUserServiceForComments) IndexHydratedAuthor(ctx context.Context, did, handle, pdsURL string) error {
	return nil
}

func (m *mockUserServiceForComments) IndexUser(ctx context.Context, did, handle, pdsURL string) error {
	return nil
}

// IndexAuthenticatedUser is on users.UserService and unreachable from
// getComments; it is here so this double still satisfies the interface.
func (m *mockUserServiceForComments) IndexAuthenticatedUser(ctx context.Context, did, handle, pdsURL string) error {
	return nil
}

// IsAccountDeleted is on users.UserService and unreachable from getComments;
// it is here so this double still satisfies the interface.
func (m *mockUserServiceForComments) IsAccountDeleted(ctx context.Context, did string) (bool, error) {
	return false, nil
}

func (m *mockUserServiceForComments) GetProfile(ctx context.Context, did string) (*users.ProfileViewDetailed, error) {
	return nil, nil
}

func (m *mockUserServiceForComments) GetProfileForViewer(ctx context.Context, did, viewerDID string) (*users.ProfileViewDetailed, error) {
	return nil, nil
}

func (m *mockUserServiceForComments) DeleteAccount(ctx context.Context, did string) error {
	return nil
}

func (m *mockUserServiceForComments) UpdateProfile(ctx context.Context, did string, input users.UpdateProfileInput) (*users.User, error) {
	return nil, nil
}

// mockVoteServiceForComments implements votes.Service for testing getComments.
// ViewerVotes answers from viewerVotes and counts its calls.
type mockVoteServiceForComments struct {
	viewerVotes      map[string]votes.ViewerVote
	viewerVotesCalls int
}

func (m *mockVoteServiceForComments) CreateVote(ctx context.Context, session *oauthlib.ClientSessionData, req votes.CreateVoteRequest) (*votes.CreateVoteResponse, error) {
	return nil, nil
}

func (m *mockVoteServiceForComments) DeleteVote(ctx context.Context, session *oauthlib.ClientSessionData, req votes.DeleteVoteRequest) error {
	return nil
}

func (m *mockVoteServiceForComments) ViewerVotes(ctx context.Context, viewerDID string, subjectURIs []string) (map[string]votes.ViewerVote, error) {
	m.viewerVotesCalls++
	return m.viewerVotes, nil
}

func TestGetCommentsHandler_Success(t *testing.T) {
	createdAt := time.Now().Format(time.RFC3339)
	indexedAt := time.Now().Format(time.RFC3339)

	mockComments := &mockCommentService{
		getActorCommentsFunc: func(ctx context.Context, req *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error) {
			return &comments.GetActorCommentsResponse{
				Comments: []*comments.CommentView{
					{
						URI: "at://did:plc:testuser/social.coves.community.comment/abc123",
						CID: "bafytest123",
						Record: &comments.CommentRecord{
							Type:      "social.coves.community.comment",
							Content:   "Test comment content",
							CreatedAt: createdAt,
						},
						CreatedAt: createdAt,
						IndexedAt: indexedAt,
						Author: &posts.AuthorView{
							DID:    "did:plc:testuser",
							Handle: "test.user",
						},
						Stats: &comments.CommentStats{
							Upvotes:    5,
							Downvotes:  1,
							Score:      4,
							ReplyCount: 2,
						},
					},
				},
			}, nil
		},
	}
	mockUsers := &mockUserServiceForComments{}
	mockVotes := &mockVoteServiceForComments{}

	handler := NewGetCommentsHandler(mockComments, mockUsers, mockVotes)

	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor=did:plc:testuser", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Expected status 200, got %d", rec.Code)
	}

	var response comments.GetActorCommentsResponse
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if len(response.Comments) != 1 {
		t.Errorf("Expected 1 comment in response, got %d", len(response.Comments))
	}

	if response.Comments[0].URI != "at://did:plc:testuser/social.coves.community.comment/abc123" {
		t.Errorf("Expected correct comment URI, got '%s'", response.Comments[0].URI)
	}

	// After JSON marshal/unmarshal, Record becomes map[string]interface{} instead
	// of the original *CommentRecord type because json.Unmarshal doesn't preserve
	// Go struct types for interface{} fields.
	if response.Comments[0].Record == nil {
		t.Fatal("Expected Record to be non-nil after JSON round-trip")
	}
	record, ok := response.Comments[0].Record.(map[string]interface{})
	if !ok {
		t.Fatalf("Expected Record to be map[string]interface{}, got %T", response.Comments[0].Record)
	}
	if record["content"] != "Test comment content" {
		t.Errorf("Expected correct comment content, got '%s'", record["content"])
	}
}

func TestGetCommentsHandler_MissingActor(t *testing.T) {
	handler := NewGetCommentsHandler(
		&mockCommentService{},
		&mockUserServiceForComments{},
		&mockVoteServiceForComments{},
	)

	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("Expected status 400, got %d", rec.Code)
	}

	var response ErrorResponse
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if response.Error != "InvalidRequest" {
		t.Errorf("Expected error 'InvalidRequest', got '%s'", response.Error)
	}
}

func TestGetCommentsHandler_InvalidLimit(t *testing.T) {
	handler := NewGetCommentsHandler(
		&mockCommentService{},
		&mockUserServiceForComments{},
		&mockVoteServiceForComments{},
	)

	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor=did:plc:test&limit=abc", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("Expected status 400, got %d", rec.Code)
	}

	var response ErrorResponse
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if response.Error != "InvalidRequest" {
		t.Errorf("Expected error 'InvalidRequest', got '%s'", response.Error)
	}
}

func TestGetCommentsHandler_ActorNotFound(t *testing.T) {
	mockUsers := &mockUserServiceForComments{
		resolveHandleToDIDFunc: func(ctx context.Context, handle string) (string, error) {
			return "", users.ErrUserNotFound
		},
	}

	handler := NewGetCommentsHandler(
		&mockCommentService{},
		mockUsers,
		&mockVoteServiceForComments{},
	)

	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor=nonexistent.user", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("Expected status 404, got %d", rec.Code)
	}

	var response ErrorResponse
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if response.Error != "ActorNotFound" {
		t.Errorf("Expected error 'ActorNotFound', got '%s'", response.Error)
	}
}

func TestGetCommentsHandler_ActorLengthExceedsMax(t *testing.T) {
	handler := NewGetCommentsHandler(
		&mockCommentService{},
		&mockUserServiceForComments{},
		&mockVoteServiceForComments{},
	)

	// Create an actor parameter that exceeds 2048 characters using valid URL characters
	longActorBytes := make([]byte, 2100)
	for i := range longActorBytes {
		longActorBytes[i] = 'a'
	}
	longActor := "did:plc:" + string(longActorBytes)
	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor="+longActor, nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("Expected status 400, got %d", rec.Code)
	}
}

func TestGetCommentsHandler_InvalidCursor(t *testing.T) {
	// The handleCommentServiceError function checks for "invalid request" in error message
	// to return a BadRequest. An invalid cursor error falls under this category.
	mockComments := &mockCommentService{
		getActorCommentsFunc: func(ctx context.Context, req *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error) {
			return nil, errors.New("invalid request: invalid cursor format")
		},
	}

	handler := NewGetCommentsHandler(
		mockComments,
		&mockUserServiceForComments{},
		&mockVoteServiceForComments{},
	)

	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor=did:plc:test&cursor=invalid", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("Expected status 400, got %d", rec.Code)
	}

	var response ErrorResponse
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if response.Error != "InvalidRequest" {
		t.Errorf("Expected error 'InvalidRequest', got '%s'", response.Error)
	}
}

func TestGetCommentsHandler_MethodNotAllowed(t *testing.T) {
	handler := NewGetCommentsHandler(
		&mockCommentService{},
		&mockUserServiceForComments{},
		&mockVoteServiceForComments{},
	)

	req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.actor.getComments", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("Expected status 405, got %d", rec.Code)
	}
}

func TestGetCommentsHandler_HandleResolution(t *testing.T) {
	resolvedDID := ""
	mockComments := &mockCommentService{
		getActorCommentsFunc: func(ctx context.Context, req *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error) {
			resolvedDID = req.ActorDID
			return &comments.GetActorCommentsResponse{Comments: []*comments.CommentView{}}, nil
		},
	}
	mockUsers := &mockUserServiceForComments{
		resolveHandleToDIDFunc: func(ctx context.Context, handle string) (string, error) {
			if handle == "test.user" {
				return "did:plc:resolveduser123", nil
			}
			return "", users.ErrUserNotFound
		},
	}

	handler := NewGetCommentsHandler(
		mockComments,
		mockUsers,
		&mockVoteServiceForComments{},
	)

	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor=test.user", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Expected status 200, got %d", rec.Code)
	}

	if resolvedDID != "did:plc:resolveduser123" {
		t.Errorf("Expected resolved DID 'did:plc:resolveduser123', got '%s'", resolvedDID)
	}
}

func TestGetCommentsHandler_DIDPassThrough(t *testing.T) {
	receivedDID := ""
	mockComments := &mockCommentService{
		getActorCommentsFunc: func(ctx context.Context, req *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error) {
			receivedDID = req.ActorDID
			return &comments.GetActorCommentsResponse{Comments: []*comments.CommentView{}}, nil
		},
	}

	handler := NewGetCommentsHandler(
		mockComments,
		&mockUserServiceForComments{},
		&mockVoteServiceForComments{},
	)

	// When actor is already a DID, it should pass through without resolution
	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor=did:plc:directuser", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Expected status 200, got %d", rec.Code)
	}

	if receivedDID != "did:plc:directuser" {
		t.Errorf("Expected DID 'did:plc:directuser', got '%s'", receivedDID)
	}
}

func TestGetCommentsHandler_EmptyCommentsArray(t *testing.T) {
	mockComments := &mockCommentService{
		getActorCommentsFunc: func(ctx context.Context, req *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error) {
			return &comments.GetActorCommentsResponse{
				Comments: []*comments.CommentView{},
			}, nil
		},
	}

	handler := NewGetCommentsHandler(
		mockComments,
		&mockUserServiceForComments{},
		&mockVoteServiceForComments{},
	)

	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor=did:plc:newuser", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Expected status 200, got %d", rec.Code)
	}

	var response comments.GetActorCommentsResponse
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if response.Comments == nil {
		t.Error("Expected comments array to be non-nil (empty array), got nil")
	}

	if len(response.Comments) != 0 {
		t.Errorf("Expected 0 comments for new user, got %d", len(response.Comments))
	}
}

func TestGetCommentsHandler_WithCursor(t *testing.T) {
	receivedCursor := ""
	mockComments := &mockCommentService{
		getActorCommentsFunc: func(ctx context.Context, req *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error) {
			if req.Cursor != nil {
				receivedCursor = *req.Cursor
			}
			nextCursor := "page2cursor"
			return &comments.GetActorCommentsResponse{
				Comments: []*comments.CommentView{},
				Cursor:   &nextCursor,
			}, nil
		},
	}

	handler := NewGetCommentsHandler(
		mockComments,
		&mockUserServiceForComments{},
		&mockVoteServiceForComments{},
	)

	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor=did:plc:test&cursor=testcursor123", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Expected status 200, got %d", rec.Code)
	}

	if receivedCursor != "testcursor123" {
		t.Errorf("Expected cursor 'testcursor123', got '%s'", receivedCursor)
	}

	var response comments.GetActorCommentsResponse
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if response.Cursor == nil || *response.Cursor != "page2cursor" {
		t.Error("Expected response to include next cursor")
	}
}

func TestGetCommentsHandler_WithLimit(t *testing.T) {
	receivedLimit := 0
	mockComments := &mockCommentService{
		getActorCommentsFunc: func(ctx context.Context, req *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error) {
			receivedLimit = req.Limit
			return &comments.GetActorCommentsResponse{
				Comments: []*comments.CommentView{},
			}, nil
		},
	}

	handler := NewGetCommentsHandler(
		mockComments,
		&mockUserServiceForComments{},
		&mockVoteServiceForComments{},
	)

	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor=did:plc:test&limit=25", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Expected status 200, got %d", rec.Code)
	}

	if receivedLimit != 25 {
		t.Errorf("Expected limit 25, got %d", receivedLimit)
	}
}

func TestGetCommentsHandler_WithCommunityFilter(t *testing.T) {
	receivedCommunity := ""
	mockComments := &mockCommentService{
		getActorCommentsFunc: func(ctx context.Context, req *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error) {
			receivedCommunity = req.Community
			return &comments.GetActorCommentsResponse{
				Comments: []*comments.CommentView{},
			}, nil
		},
	}

	handler := NewGetCommentsHandler(
		mockComments,
		&mockUserServiceForComments{},
		&mockVoteServiceForComments{},
	)

	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor=did:plc:test&community=did:plc:community123", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Expected status 200, got %d", rec.Code)
	}

	if receivedCommunity != "did:plc:community123" {
		t.Errorf("Expected community 'did:plc:community123', got '%s'", receivedCommunity)
	}
}

// TestGetCommentsHandler_ViewerDIDComesFromTheAuthMiddleware is the provenance
// pin for actor.getComments, and it became a security pin the moment the
// COMMUNITY FILTER started resolving each comment's root through the read-path
// visibility predicate (docs/POSTS.md §6.2).
//
// With `?community=` set, the repository only lists comments whose root that
// community admitted — except for the root's own AUTHOR, who keeps the carve-out
// over their pending / rejected / removed posts. The viewer DID is what selects
// that branch, so a caller who could name the viewer from the query string could
// ask for a victim's comment history in a community AS the victim and receive
// the threads rooted at posts the community never accepted.
func TestGetCommentsHandler_ViewerDIDComesFromTheAuthMiddleware(t *testing.T) {
	const victim = "did:plc:victimauthor"
	const adversarialQuery = "actor=" + victim +
		"&community=did:plc:community123" +
		"&viewer=" + victim +
		"&viewerDid=" + victim +
		"&viewer_did=" + victim +
		"&as=" + victim

	capture := func(t *testing.T, ctxDID string) *comments.GetActorCommentsRequest {
		t.Helper()

		var got *comments.GetActorCommentsRequest
		mockComments := &mockCommentService{
			getActorCommentsFunc: func(ctx context.Context, req *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error) {
				got = req
				return &comments.GetActorCommentsResponse{Comments: []*comments.CommentView{}}, nil
			},
		}
		handler := NewGetCommentsHandler(mockComments, &mockUserServiceForComments{}, &mockVoteServiceForComments{})

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?"+adversarialQuery, nil)
		if ctxDID != "" {
			req = req.WithContext(middleware.SetTestUserDID(req.Context(), ctxDID))
		}
		handler.HandleGetComments(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
		}
		if got == nil {
			t.Fatal("the service was never called")
		}
		return got
	}

	t.Run("an unauthenticated request carries no viewer, whatever it asks for", func(t *testing.T) {
		t.Parallel()

		got := capture(t, "")

		if got.ViewerDID != nil {
			t.Errorf("ViewerDID = %q for an UNAUTHENTICATED request, want nil. A query parameter became the viewer "+
				"identity, so an anonymous caller can read %q's comments rooted at posts the named community never "+
				"admitted", *got.ViewerDID, victim)
		}
	})

	t.Run("an authenticated request carries the context DID, and no parameter displaces it", func(t *testing.T) {
		t.Parallel()

		const authenticated = "did:plc:realsessionviewer"
		got := capture(t, authenticated)

		if got.ViewerDID == nil {
			t.Fatal("ViewerDID = nil; the DID the auth middleware put on the context was dropped, which downgrades an " +
				"author's own community-filtered history to an anonymous read")
		}
		if *got.ViewerDID != authenticated {
			t.Errorf("ViewerDID = %q, want %q — the viewer identity must come from the auth middleware and never from "+
				"the query string", *got.ViewerDID, authenticated)
		}
	})
}

func TestGetCommentsHandler_ServiceError_Returns500(t *testing.T) {
	// Test that generic service errors (database failures, etc.) return 500
	mockComments := &mockCommentService{
		getActorCommentsFunc: func(ctx context.Context, req *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error) {
			return nil, errors.New("database connection failed")
		},
	}

	handler := NewGetCommentsHandler(
		mockComments,
		&mockUserServiceForComments{},
		&mockVoteServiceForComments{},
	)

	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor=did:plc:test", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("Expected status 500, got %d", rec.Code)
	}

	var response ErrorResponse
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if response.Error != "InternalServerError" {
		t.Errorf("Expected error 'InternalServerError', got '%s'", response.Error)
	}

	// Verify error message doesn't leak internal details
	if response.Message == "database connection failed" {
		t.Error("Error message should not leak internal error details")
	}
}

func TestGetCommentsHandler_ResolutionFailedError_Returns500(t *testing.T) {
	// Test that infrastructure failures during handle resolution return 500, not 400
	mockUsers := &mockUserServiceForComments{
		resolveHandleToDIDFunc: func(ctx context.Context, handle string) (string, error) {
			// Simulate a database failure during resolution
			return "", errors.New("connection refused")
		},
	}

	handler := NewGetCommentsHandler(
		&mockCommentService{},
		mockUsers,
		&mockVoteServiceForComments{},
	)

	// Use a handle (not a DID) to trigger resolution
	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor=test.user", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	// Infrastructure failures should return 500, not 400 or 404
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("Expected status 500 for infrastructure failure, got %d", rec.Code)
	}

	var response ErrorResponse
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if response.Error != "InternalServerError" {
		t.Errorf("Expected error 'InternalServerError', got '%s'", response.Error)
	}
}

func TestGetCommentsHandler_DeletedComment_NilRecord(t *testing.T) {
	// Test that deleted comments are properly serialized with nil Record at the API layer.
	// This verifies the JSON response correctly handles deleted comments where content
	// has been removed but the comment shell remains for thread continuity.
	createdAt := time.Now().Format(time.RFC3339)
	indexedAt := time.Now().Format(time.RFC3339)
	deletedAt := time.Now().Format(time.RFC3339)
	deletionReason := "User deleted"

	mockComments := &mockCommentService{
		getActorCommentsFunc: func(ctx context.Context, req *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error) {
			return &comments.GetActorCommentsResponse{
				Comments: []*comments.CommentView{
					{
						URI:            "at://did:plc:testuser/social.coves.community.comment/deleted123",
						CID:            "bafydeleted",
						Record:         nil, // Deleted comments have nil Record
						IsDeleted:      true,
						DeletedAt:      &deletedAt,
						DeletionReason: &deletionReason,
						CreatedAt:      createdAt,
						IndexedAt:      indexedAt,
						Author: &posts.AuthorView{
							DID:    "did:plc:testuser",
							Handle: "test.user",
						},
						Post: &comments.CommentRef{
							URI: "at://did:plc:community/social.coves.community.post/parent123",
							CID: "bafyparent",
						},
						Stats: &comments.CommentStats{
							Upvotes:    0,
							Downvotes:  0,
							Score:      0,
							ReplyCount: 0,
						},
					},
				},
			}, nil
		},
	}
	mockUsers := &mockUserServiceForComments{}
	mockVotes := &mockVoteServiceForComments{}

	handler := NewGetCommentsHandler(mockComments, mockUsers, mockVotes)

	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor=did:plc:testuser", nil)
	rec := httptest.NewRecorder()

	handler.HandleGetComments(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Expected status 200, got %d", rec.Code)
	}

	var response comments.GetActorCommentsResponse
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if len(response.Comments) != 1 {
		t.Fatalf("Expected 1 comment, got %d", len(response.Comments))
	}

	deletedComment := response.Comments[0]

	// Verify deleted comment fields
	if !deletedComment.IsDeleted {
		t.Error("Expected IsDeleted to be true for deleted comment")
	}

	if deletedComment.Record != nil {
		t.Errorf("Expected Record to be nil for deleted comment, got %T", deletedComment.Record)
	}

	if deletedComment.DeletedAt == nil || *deletedComment.DeletedAt != deletedAt {
		t.Errorf("Expected DeletedAt to be %s, got %v", deletedAt, deletedComment.DeletedAt)
	}

	if deletedComment.DeletionReason == nil || *deletedComment.DeletionReason != deletionReason {
		t.Errorf("Expected DeletionReason to be %s, got %v", deletionReason, deletedComment.DeletionReason)
	}

	// Verify author info is still present (for attribution even on deleted comments)
	if deletedComment.Author == nil || deletedComment.Author.DID != "did:plc:testuser" {
		t.Error("Expected deleted comment to retain author information")
	}
}

func TestGetCommentsHandler_ViewerVotesReachResponse(t *testing.T) {
	const viewer = "did:plc:aaaaaaaaaaaaaaaaaaaaaaaa"
	const votedURI = "at://did:plc:testuser/social.coves.community.comment/voted"
	const unvotedURI = "at://did:plc:testuser/social.coves.community.comment/unvoted"
	const voteURI = "at://did:plc:aaaaaaaaaaaaaaaaaaaaaaaa/social.coves.feed.vote/voted"
	mockComments := &mockCommentService{
		getActorCommentsFunc: func(ctx context.Context, req *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error) {
			return &comments.GetActorCommentsResponse{Comments: []*comments.CommentView{{URI: votedURI}, {URI: unvotedURI}}}, nil
		},
	}
	mockVotes := &mockVoteServiceForComments{viewerVotes: map[string]votes.ViewerVote{
		votedURI: {Direction: "down", URI: voteURI},
	}}
	handler := NewGetCommentsHandler(mockComments, &mockUserServiceForComments{}, mockVotes)
	request := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getComments?actor=did:plc:testuser", nil)
	request = request.WithContext(middleware.SetTestOAuthSession(middleware.SetTestUserDID(request.Context(), viewer),
		&oauthlib.ClientSessionData{AccountDID: syntax.DID(viewer)}))
	recorder := httptest.NewRecorder()

	handler.HandleGetComments(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("Expected status 200, got %d: %s", recorder.Code, recorder.Body.String())
	}
	if mockVotes.viewerVotesCalls != 1 {
		t.Errorf("Expected 1 ViewerVotes call, got %d", mockVotes.viewerVotesCalls)
	}
	var response comments.GetActorCommentsResponse
	if err := json.NewDecoder(recorder.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}
	voted := response.Comments[0].Viewer
	if voted == nil || voted.Vote == nil || *voted.Vote != "down" || voted.VoteURI == nil || *voted.VoteURI != voteURI {
		t.Errorf("Expected voted comment viewer {vote: down, voteUri: %s}, got %+v", voteURI, voted)
	}
	if response.Comments[1].Viewer != nil {
		t.Errorf("Expected no viewer state on the unvoted comment, got %+v", response.Comments[1].Viewer)
	}
}

func (m *mockUserServiceForComments) DismissBlueskyProfileImport(ctx context.Context, did string) error {
	return nil
}

func (m *mockUserServiceForComments) GetBlueskyProfileImportDismissedAt(ctx context.Context, did string) (*time.Time, error) {
	return nil, nil
}

func (m *mockUserServiceForComments) ShouldShowFirstSignIn(ctx context.Context, did string) (bool, error) {
	return false, nil
}

func (m *mockUserServiceForComments) CompleteFirstSignIn(ctx context.Context, did string) error {
	return nil
}
