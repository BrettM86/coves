package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net/http/httptest"
	"testing"

	oauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/api/handlers/common"
	"Coves/internal/api/middleware"
	"Coves/internal/core/comments"
	"Coves/internal/core/posts"
	"Coves/internal/core/saves"
	"Coves/internal/core/votes"
)

const (
	threadOwner  = "did:plc:threadowner"
	threadReply  = "at://did:plc:commentauthor/social.coves.community.comment/reply"
	threadParent = "at://did:plc:commentauthor/social.coves.community.comment/parent"
	threadHidden = "at://did:plc:commentauthor/social.coves.community.comment/hidden"
	threadPath   = "/xrpc/social.coves.community.comment.getComments?post=" + communityViewerPostURI
	likesPath    = "/xrpc/social.coves.actor.getLikes?actor=" + threadOwner
)

type threadPosts struct {
	posts.Service
	page *posts.GetAuthorPostsResponse
}

func (s threadPosts) GetAuthorPosts(context.Context, posts.GetAuthorPostsRequest) (*posts.GetAuthorPostsResponse, error) {
	return s.page, nil
}

type threadComments struct {
	comments.Service
	actor  *comments.GetActorCommentsResponse
	likes  *comments.ActorLikesResponse
	search *comments.SearchCommentsResponse
	thread *comments.GetCommentsResponse
}

func (s threadComments) GetActorComments(context.Context, *comments.GetActorCommentsRequest) (*comments.GetActorCommentsResponse, error) {
	return s.actor, nil
}

func (s threadComments) GetActorLikes(context.Context, *comments.GetActorLikesRequest) (*comments.ActorLikesResponse, error) {
	return s.likes, nil
}

func (s threadComments) SearchComments(context.Context, comments.SearchCommentsRequest) (*comments.SearchCommentsResponse, error) {
	return s.search, nil
}

func (s threadComments) GetComments(context.Context, *comments.GetCommentsRequest) (*comments.GetCommentsResponse, error) {
	return s.thread, nil
}

type threadVotes struct{ votes.Service }

func (threadVotes) ViewerVotes(context.Context, string, []string) (map[string]votes.ViewerVote, error) {
	return map[string]votes.ViewerVote{threadReply: {Direction: "down", URI: "private-down"}, communityViewerPostURI: {Direction: "up", URI: "private-up"}}, nil
}

type threadAccess struct {
	savedCardAccess
	delayed bool
}

func (a *threadAccess) SavesReadState(context.Context, saves.GrantWork) (bool, saves.Progress, error) {
	return true, saves.Progress{Authorized: true, Backfilled: true, Applied: !a.delayed, PreviouslyComplete: true}, nil
}

// Keep both the backing array and its entries: replacing either on the
// service response leaks request-owned nodes into the next request.
func sharedEntries[T any](items *[]*T) func(*testing.T) {
	original := *items
	entries := append([]*T(nil), original...)
	return func(t *testing.T) {
		t.Helper()
		require.Len(t, *items, len(entries))
		for i, entry := range entries {
			assert.Same(t, &original[i], &(*items)[i])
			assert.Same(t, entry, (*items)[i])
		}
	}
}

func sharedThreadCards(t *testing.T, app *application, headerOnly bool) func() {
	post := communityPostView()
	postViewer := &posts.ViewerState{Saved: new(false), SaveVersion: "private-old", SavedURI: new("private-uri"), Tags: []string{"tag"}}
	post.Viewer = postViewer
	comment := func(uri string) *comments.CommentView {
		view := oneLiveComment()
		view.URI, view.Post.URI = uri, communityViewerPostURI
		view.Viewer = &comments.CommentViewerState{Saved: new(true), SaveVersion: "private-old"}
		return view
	}
	parent, reply, hidden := comment(threadParent), comment(threadReply), comment(threadHidden)
	parentViewer, replyViewer, hiddenViewer := parent.Viewer, reply.Viewer, hidden.Viewer
	top := &comments.ThreadViewComment{Comment: parent, Replies: []*comments.ThreadViewComment{{Comment: reply}, {Comment: hidden}}}
	page := &posts.GetAuthorPostsResponse{Feed: []*posts.FeedViewPost{{Post: post}}}
	service := threadComments{
		actor:  &comments.GetActorCommentsResponse{Comments: []*comments.CommentView{reply}},
		likes:  &comments.ActorLikesResponse{Feed: []*comments.LikedItem{{Post: post}, {Post: post, Comment: reply}}},
		search: &comments.SearchCommentsResponse{Comments: []*comments.CommentSearchResult{{Post: post, Comment: reply}}},
		thread: &comments.GetCommentsResponse{Post: post, Comments: []*comments.ThreadViewComment{top}},
	}
	if headerOnly {
		service.thread.Comments = []*comments.ThreadViewComment{}
	}
	app.postService, app.commentService, app.voteService = threadPosts{page: page}, service, threadVotes{}
	checks := []func(*testing.T){sharedEntries(&page.Feed), sharedEntries(&service.actor.Comments), sharedEntries(&service.likes.Feed), sharedEntries(&service.search.Comments), sharedEntries(&service.thread.Comments), sharedEntries(&top.Replies)}
	return func() {
		t.Helper()
		for _, check := range checks {
			check(t)
		}
		for _, original := range []any{page.Feed[0].Post, service.likes.Feed[0].Post, service.likes.Feed[1].Post, service.search.Comments[0].Post, service.thread.Post} {
			assert.Same(t, post, original)
		}
		assert.Same(t, postViewer, post.Viewer)
		assert.Equal(t, &posts.ViewerState{Saved: new(false), SaveVersion: "private-old", SavedURI: new("private-uri"), Tags: []string{"tag"}}, postViewer)
		assert.Same(t, reply, service.likes.Feed[1].Comment)
		assert.Same(t, reply, service.search.Comments[0].Comment)
		assert.Same(t, parent, top.Comment)
		assert.Same(t, reply, top.Replies[0].Comment)
		assert.Same(t, hidden, top.Replies[1].Comment)
		for view, viewer := range map[*comments.CommentView]*comments.CommentViewerState{parent: parentViewer, reply: replyViewer, hidden: hiddenViewer} {
			assert.Same(t, viewer, view.Viewer)
			assert.Equal(t, &comments.CommentViewerState{Saved: new(true), SaveVersion: "private-old"}, viewer)
		}
	}
}

func TestThreadSavedCards(t *testing.T) {
	var logs bytes.Buffer
	previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous); log.SetOutput(writer); log.SetFlags(flags) })
	type subject struct {
		uri  string
		path []any
	}
	post := subject{communityViewerPostURI, []any{"feed", 0, "post"}}
	header := subject{communityViewerPostURI, []any{"post"}}
	for _, tc := range []struct {
		name, path string
		subjects   []subject
	}{
		{"posts", "/xrpc/social.coves.actor.getPosts?actor=" + communityViewerPostAuthor, []subject{post}},
		{"comments", "/xrpc/social.coves.actor.getComments?actor=did:plc:commentauthor", []subject{{threadReply, []any{"comments", 0}}}},
		{"likes", likesPath, []subject{post, {communityViewerPostURI, []any{"feed", 1, "post"}}, {threadReply, []any{"feed", 1, "comment"}}}},
		{"search", "/xrpc/social.coves.feed.searchComments?q=live", []subject{{communityViewerPostURI, []any{"comments", 0, "post"}}, {threadReply, []any{"comments", 0, "comment"}}}},
		{"header", threadPath, []subject{header}},
		{"thread", threadPath, []subject{header, {threadParent, []any{"comments", 0, "comment"}}, {threadReply, []any{"comments", 0, "replies", 0, "comment"}}, {threadHidden, []any{"comments", 0, "replies", 1, "comment"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, _ := communityViewerApplication(t)
			unchanged := sharedThreadCards(t, app, tc.name == "header")
			sessions := wiringSessionUnsealer{"owner": {DID: threadOwner, SessionID: "browser"}, "peer": {DID: "did:plc:peer", SessionID: "browser"}, "unscoped": {DID: threadOwner, SessionID: "phone"}, "moderator": {DID: communityViewerModeratorDID, SessionID: "browser"}}
			store := &wiringOAuthStore{sessions: map[string]*oauth.ClientSessionData{}}
			for _, s := range sessions {
				store.sessions[s.DID+":"+s.SessionID] = &oauth.ClientSessionData{AccountDID: syntax.DID(s.DID), SessionID: s.SessionID}
			}
			app.authMiddleware = middleware.NewOAuthAuthMiddleware(sessions, store)
			access := &threadAccess{}
			var scenario string
			var batches [][]string
			app.savedLookup = common.SavedLookup{Access: access, Tokens: saves.PageTokens{7}, Targets: func(_ context.Context, uris []string, viewer string) (map[string]comments.SavedSubjectRef, error) {
				refs := map[string]comments.SavedSubjectRef{}
				for _, uri := range uris {
					if uri == threadHidden {
						continue
					}
					ref := comments.SavedSubjectRef{URI: uri, Kind: "comment", RootURI: communityViewerPostURI}
					if uri == communityViewerPostURI {
						ref.Kind = "post"
					}
					refs[uri] = ref
				}
				return refs, nil
			}, Identities: func(_ context.Context, w saves.GrantWork, uris []string) (map[string][]saves.Identity, error) {
				assert.NotContains(t, uris, threadHidden)
				batches = append(batches, uris)
				if scenario == "failure" {
					return nil, errors.New("private-outage")
				}
				if scenario == "lag" {
					access.delayed = true
				}
				if w.OwnerDID != threadOwner {
					return nil, nil
				}
				return map[string][]saves.Identity{communityViewerPostURI: {{Key: "private-post", CID: "private-first"}}, threadReply: {{Key: "private-reply", CID: "private-second"}}}, nil
			}}
			router, accessLog := newAccessLogCapturedRouter(t)
			registerXRPCRoutes(router, app)
			scenarios := []string{"owner", "unscoped"}
			if tc.name == "thread" {
				scenarios = append(scenarios, "peer", "moderator", "", "failure", "lag")
			}
			for _, scenario = range scenarios {
				batches = nil
				token := scenario
				if scenario == "failure" || scenario == "lag" {
					token = "owner"
				}
				req := httptest.NewRequest("GET", tc.path, nil)
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				require.Equal(t, 200, rec.Code, scenario)
				assert.Equal(t, []string{"private, no-store"}, rec.Header().Values("Cache-Control"))
				assert.NotContains(t, rec.Body.String(), "private-outage")
				var body any
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				for _, item := range tc.subjects {
					card, ok := jsonAt(body, item.path).(map[string]any)
					require.True(t, ok, "%v", item.path)
					require.Equal(t, item.uri, card["uri"])
					viewer, _ := card["viewer"].(map[string]any)
					assert.NotContains(t, viewer, "savedUri")
					if item.uri == communityViewerPostURI {
						assert.Equal(t, []any{"tag"}, viewer["tags"])
						if tc.path != threadPath {
							assert.Equal(t, "up", viewer["vote"])
						}
					}
					if item.uri == threadReply && token != "" {
						assert.Equal(t, "down", viewer["vote"])
						assert.Equal(t, "private-down", viewer["voteUri"])
					}
					if token == "moderator" {
						assert.Contains(t, viewer["communityModeration"], "remove")
					}
					assertSaved := (scenario == "owner" || scenario == "lag") && (item.uri == threadReply || item.uri == communityViewerPostURI)
					if assertSaved {
						assert.Equal(t, true, viewer["saved"], scenario)
						id := saves.Identity{Key: "private-post", CID: "private-first"}
						if item.uri == threadReply {
							id = saves.Identity{Key: "private-reply", CID: "private-second"}
						}
						version, _ := viewer["saveVersion"].(string)
						assert.NoError(t, app.savedLookup.Tokens.CheckVersion(saves.GrantWork{OwnerDID: threadOwner, GrantSessionID: "private-grant", Generation: 1}, item.uri, []saves.Identity{id}, version))
						if version != "" {
							assertLogOmits(t, &logs, version)
							assertLogOmits(t, accessLog, version)
						}
					} else {
						assert.NotContains(t, viewer, "saveVersion", scenario)
						if (scenario == "owner" || scenario == "peer") && item.uri != threadHidden {
							assert.Equal(t, false, viewer["saved"], scenario)
						} else {
							assert.NotContains(t, viewer, "saved", scenario)
							if token != "moderator" && (item.uri == threadParent || item.uri == threadHidden || (item.uri == threadReply && token == "")) {
								assert.NotContains(t, card, "viewer", scenario)
							}
						}
					}
				}
				if scenario == "lag" {
					require.Len(t, batches, 1)
					assert.ElementsMatch(t, []string{communityViewerPostURI, threadParent, threadReply}, batches[0])
				}
				unchanged()
				assertLogOmits(t, &logs, "private-", threadOwner, threadReply)
				assertLogOmits(t, accessLog, "private-", threadReply)
			}
		})
	}
}

func TestThreadSavedRejections(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", likesPath, 401}, {"POST", threadPath, 405}, {"GET", "/xrpc/social.coves.feed.searchComments?q=live", 429}, {"GET", "/xrpc/social.coves.actor.getComments", 400},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			app, _ := communityViewerApplication(t)
			router, _ := newAccessLogCapturedRouter(t)
			registerXRPCRoutes(router, app)
			if tc.status == 429 {
				for range globalRateLimit {
					serveAccessLogRequest(router, "/unrelated")
				}
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, []string{"private, no-store"}, rec.Header().Values("Cache-Control"))
		})
	}
}
