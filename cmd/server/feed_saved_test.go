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
	"Coves/internal/core/blobs"
	"Coves/internal/core/comments"
	"Coves/internal/core/communityFeeds"
	"Coves/internal/core/feedgen"
	"Coves/internal/core/posts"
	"Coves/internal/core/saves"
	"Coves/internal/core/votes"
)

type savedCards struct {
	posts.Service
	results []*posts.PostResult
	page    *feedgen.GetFeedResponse
	search  *communityFeeds.FeedResponse
}

func (c savedCards) SearchPosts(context.Context, communityFeeds.SearchPostsRequest) (*communityFeeds.FeedResponse, error) {
	return c.search, nil
}

func (c savedCards) GetPosts(context.Context, posts.GetPostsRequest) ([]*posts.PostResult, error) {
	return c.results, nil
}

func (c savedCards) GetFeed(context.Context, feedgen.GetFeedRequest) (*feedgen.GetFeedResponse, error) {
	return c.page, nil
}

type savedVotes struct{ votes.Service }

func (savedVotes) ViewerVotes(context.Context, string, []string) (map[string]votes.ViewerVote, error) {
	return map[string]votes.ViewerVote{communityViewerPostURI: {Direction: "up", URI: "private-vote"}}, nil
}

type savedCardAccess struct{}

func (savedCardAccess) SavesReadGrant(_ context.Context, did syntax.DID, session string) (saves.GrantWork, error) {
	if session != "browser" || did == communityViewerModeratorDID {
		return saves.GrantWork{}, errors.New("private-denied")
	}
	return saves.GrantWork{OwnerDID: did, GrantSessionID: "private-grant", Generation: 1}, nil
}

func (savedCardAccess) SavesReadState(context.Context, saves.GrantWork) (bool, saves.Progress, error) {
	return true, saves.Progress{Authorized: true, Backfilled: true, Applied: true}, nil
}

const (
	savedPostPath     = "/xrpc/social.coves.community.post.get?uris=" + communityViewerPostURI + "&uris=" + communityViewerPostURI
	savedFeedPath     = "/xrpc/social.coves.feed.getFeed?scope=community&community=" + viewerModerationCommunityDID
	savedTimelinePath = "/xrpc/social.coves.feed.getTimeline"
	savedSearchPath   = "/xrpc/social.coves.feed.searchPosts?q=community"
)

func TestFeedSavedCards(t *testing.T) {
	const owner = "did:plc:cardowner"
	var logs bytes.Buffer
	previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous); log.SetOutput(writer); log.SetFlags(flags) })
	for _, path := range []string{savedPostPath, savedFeedPath, savedTimelinePath, savedSearchPath, "/xrpc/social.coves.feed.getDiscover", "/xrpc/social.coves.communityFeed.getCommunity?community=" + viewerModerationCommunityDID} {
		t.Run(path, func(t *testing.T) {
			app, _ := communityViewerApplication(t)
			unsealer := wiringSessionUnsealer{"owner": {DID: owner, SessionID: "browser"}, "peer": {DID: "did:plc:peer", SessionID: "browser"}, "unscoped": {DID: owner, SessionID: "phone"}, "moderator": {DID: communityViewerModeratorDID, SessionID: "browser"}}
			store := &wiringOAuthStore{sessions: map[string]*oauth.ClientSessionData{}}
			for _, s := range unsealer {
				store.sessions[s.DID+":"+s.SessionID] = &oauth.ClientSessionData{AccountDID: syntax.DID(s.DID), SessionID: s.SessionID}
			}
			app.authMiddleware = middleware.NewOAuthAuthMiddleware(unsealer, store)
			post := communityPostView()
			const imageCID = "bafyreib6tbnql2ux3whnfysbzabthaj2vvck53nimhbi5g5a7jgvgr5eqm"
			imageRecord := func() map[string]any {
				return map[string]any{
					"$type": "social.coves.embed.images",
					"images": []any{map[string]any{"alt": "a cat", "image": map[string]any{
						"$type": "blob", "ref": map[string]any{"$link": imageCID}, "mimeType": "image/jpeg", "size": 52813,
					}}},
				}
			}
			if path == savedSearchPath {
				blobs.ResetImageURLConfigForTesting()
				t.Cleanup(blobs.ResetImageURLConfigForTesting)
				blobs.SetImageURLConfig(blobs.ImageURLConfig{ProxyEnabled: true, ProxyBaseURL: "https://img.example.test"})
				post.Embed = imageRecord()
			}
			viewer := &posts.ViewerState{Saved: new(true), SaveVersion: "private-old", SavedURI: new("private-uri"), Tags: []string{"tag"}}
			post.Viewer = viewer
			result := &posts.PostResult{Post: post}
			card := &feedgen.FeedViewPost{Post: post}
			cards := savedCards{results: []*posts.PostResult{result, result}, page: &feedgen.GetFeedResponse{Feed: []*feedgen.FeedViewPost{card, card}}}
			searchCard := &communityFeeds.FeedViewPost{Post: post}
			cards.search = &communityFeeds.FeedResponse{Feed: []*communityFeeds.FeedViewPost{searchCard, searchCard}}
			unchanged := sharedEntries(&cards.search.Feed)
			app.feedService = cards
			original := &cards.page.Feed[0]
			app.postService, app.feedGeneratorService, app.voteService = cards, cards, savedVotes{}
			var failure error
			app.savedLookup = common.SavedLookup{Access: savedCardAccess{}, Tokens: saves.PageTokens{5}, Targets: func(context.Context, []string, string) (map[string]comments.SavedSubjectRef, error) {
				return map[string]comments.SavedSubjectRef{communityViewerPostURI: {URI: communityViewerPostURI, RootURI: communityViewerPostURI, Kind: "post", CID: post.CID}}, nil
			}, Identities: func(_ context.Context, w saves.GrantWork, _ []string) (map[string][]saves.Identity, error) {
				if w.OwnerDID != owner {
					return nil, nil
				}
				return map[string][]saves.Identity{communityViewerPostURI: {{Key: "private-key", CID: "private-cid"}}}, failure
			}}
			router, access := newAccessLogCapturedRouter(t)
			registerXRPCRoutes(router, app)
			tokens := []string{"owner"}
			if path == savedPostPath || path == savedFeedPath {
				tokens = append(tokens, "peer", "unscoped", "moderator", "", "owner")
			}
			if path == savedSearchPath {
				tokens = append(tokens, "peer", "unscoped", "moderator", "", "invalid", "owner")
			}
			for index, token := range tokens {
				if index > 0 && token == "owner" {
					failure = errors.New("private-diagnostic")
				}
				req := httptest.NewRequest("GET", path, nil)
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				require.Equal(t, 200, rec.Code)
				assert.Equal(t, []string{"private, no-store"}, rec.Header().Values("Cache-Control"))
				assert.NotContains(t, rec.Body.String(), "private-diagnostic")
				var body any
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				if path == savedSearchPath {
					assert.Equal(t, imageRecord(), searchCard.Post.Embed)
				}
				for j := range 2 {
					if path == savedSearchPath {
						embed := jsonAt(body, []any{"feed", j, "post", "embed"})
						assert.Equal(t, "social.coves.embed.images#view", jsonAt(embed, []any{"$type"}))
						image := jsonAt(embed, []any{"images", 0})
						const suffix = "/plain/" + viewerModerationCommunityDID + "/" + imageCID
						assert.Equal(t, "https://img.example.test/img/content_preview"+suffix, jsonAt(image, []any{"thumb"}))
						assert.Equal(t, "https://img.example.test/img/content_full"+suffix, jsonAt(image, []any{"fullsize"}))
					}
					loc := []any{"feed", j, "post", "viewer"}
					if path == savedPostPath {
						loc = []any{"posts", j, "viewer"}
					}
					v, ok := jsonAt(body, loc).(map[string]any)
					require.True(t, ok)
					assert.Equal(t, []any{"tag"}, v["tags"])
					assert.NotContains(t, v, "savedUri")
					if token != "" && token != "invalid" {
						assert.Equal(t, "up", v["vote"])
						assert.Equal(t, "private-vote", v["voteUri"])
					} else {
						assert.NotContains(t, v, "vote")
					}
					if token == "moderator" {
						assert.Contains(t, v["communityModeration"], "remove")
					}
					if index == 0 {
						assert.Equal(t, true, v["saved"])
						version, _ := v["saveVersion"].(string)
						assert.NoError(t, app.savedLookup.Tokens.CheckVersion(saves.GrantWork{OwnerDID: owner, GrantSessionID: "private-grant", Generation: 1}, communityViewerPostURI, []saves.Identity{{Key: "private-key", CID: "private-cid"}}, version))
						if version != "" {
							assertLogOmits(t, &logs, version)
							assertLogOmits(t, access, version)
						}
					} else {
						assert.NotContains(t, v, "saveVersion")
						if token == "peer" {
							assert.Equal(t, false, v["saved"])
						} else {
							assert.NotContains(t, v, "saved")
						}
					}
					assert.Same(t, result, cards.results[j])
					assert.Same(t, card, cards.page.Feed[j])
				}
				assert.Same(t, original, &cards.page.Feed[0])
				unchanged(t)
				assert.Same(t, post, searchCard.Post)
				assert.Same(t, post, result.Post)
				assert.Same(t, post, card.Post)
				assert.Same(t, viewer, post.Viewer)
				assert.Equal(t, &posts.ViewerState{Saved: new(true), SaveVersion: "private-old", SavedURI: new("private-uri"), Tags: []string{"tag"}}, viewer)
				for _, buf := range []*bytes.Buffer{access, &logs} {
					assertLogOmits(t, buf, "private-", owner)
					if path == savedSearchPath {
						assertLogOmits(t, buf, communityViewerPostURI)
					}
				}
			}
		})
	}
}

func TestSearchSavedBatchDuringLag(t *testing.T) {
	const miss = "at://did:plc:author/social.coves.community.postv2/miss"
	const hidden = "at://did:plc:author/social.coves.community.postv2/hidden"
	app, _ := communityViewerApplication(t)
	grant := saves.GrantWork{OwnerDID: threadOwner, GrantSessionID: "private-grant", Generation: 1}
	session := &oauth.ClientSessionData{AccountDID: threadOwner, SessionID: "browser"}
	app.authMiddleware = middleware.NewOAuthAuthMiddleware(wiringSessionUnsealer{"owner": {DID: threadOwner, SessionID: "browser"}},
		&wiringOAuthStore{sessions: map[string]*oauth.ClientSessionData{threadOwner + ":browser": session}})
	card := &communityFeeds.FeedViewPost{Post: communityPostView()}
	missing, invisible := communityPostView(), communityPostView()
	missing.URI, invisible.URI = miss, hidden
	app.feedService = savedCards{search: &communityFeeds.FeedResponse{Feed: []*communityFeeds.FeedViewPost{card, {Post: missing}, card, {Post: invisible}}}}
	access := &threadAccess{}
	var batches [][]string
	app.savedLookup = common.SavedLookup{Access: access, Tokens: saves.PageTokens{5}, Targets: func(_ context.Context, uris []string, viewer string) (map[string]comments.SavedSubjectRef, error) {
		assert.Equal(t, threadOwner, viewer)
		assert.ElementsMatch(t, []string{communityViewerPostURI, miss, hidden}, uris)
		return map[string]comments.SavedSubjectRef{
			communityViewerPostURI: {URI: communityViewerPostURI, RootURI: communityViewerPostURI, Kind: "post"},
			miss:                   {URI: miss, RootURI: miss, Kind: "post"},
		}, nil
	}, Identities: func(_ context.Context, work saves.GrantWork, uris []string) (map[string][]saves.Identity, error) {
		assert.Equal(t, grant, work)
		batches = append(batches, uris)
		access.delayed = true
		return map[string][]saves.Identity{communityViewerPostURI: {{Key: "a", CID: "first"}}}, nil
	}}
	router, _ := newAccessLogCapturedRouter(t)
	registerXRPCRoutes(router, app)
	req := httptest.NewRequest("GET", savedSearchPath, nil)
	req.Header.Set("Authorization", "Bearer owner")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code)
	var page communityFeeds.FeedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	require.Len(t, page.Feed, 4)
	require.Len(t, batches, 1)
	assert.ElementsMatch(t, []string{communityViewerPostURI, miss}, batches[0])
	for i, uri := range []string{communityViewerPostURI, miss, communityViewerPostURI, hidden} {
		post := page.Feed[i].Post
		require.NotNil(t, post)
		require.Equal(t, uri, post.URI)
		if uri == communityViewerPostURI {
			require.NotNil(t, post.Viewer)
			assert.Equal(t, new(true), post.Viewer.Saved)
			assert.NoError(t, app.savedLookup.Tokens.CheckVersion(grant, uri, []saves.Identity{{Key: "a", CID: "first"}}, post.Viewer.SaveVersion))
		} else if post.Viewer != nil {
			assert.Nil(t, post.Viewer.Saved)
			assert.Empty(t, post.Viewer.SaveVersion)
		}
	}
}

func TestFeedSavedRejections(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", savedTimelinePath, 401},
		{"POST", savedFeedPath, 405},
		{"GET", savedPostPath, 429},
		{"GET", "/xrpc/social.coves.community.post.get", 400},
		{"GET", "/xrpc/social.coves.feed.searchPosts", 400},
		{"POST", savedSearchPath, 405},
		{"GET", savedSearchPath, 429},
		{"GET", savedSearchPath, 503},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			app, _ := communityViewerApplication(t)
			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.status == 503 {
				app.authMiddleware = middleware.NewOAuthAuthMiddleware(wiringSessionUnsealer{"owner": {DID: threadOwner, SessionID: "browser"}}, unavailableSessionStore{})
				req.Header.Set("Authorization", "Bearer owner")
			}
			router, _ := newAccessLogCapturedRouter(t)
			registerXRPCRoutes(router, app)
			if tc.status == 429 {
				for range globalRateLimit {
					serveAccessLogRequest(router, "/unrelated")
				}
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, []string{"private, no-store"}, rec.Header().Values("Cache-Control"))
		})
	}
}
