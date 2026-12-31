package common

import (
	"context"
	"errors"
	"testing"

	oauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/api/middleware"
	"Coves/internal/core/comments"
	"Coves/internal/core/posts"
	"Coves/internal/core/saves"
)

type feedSavedAccess struct {
	session            *oauth.ClientSessionData
	work               saves.GrantWork
	progress           saves.Progress
	withdrawn, missing bool
}

func (a *feedSavedAccess) SavesReadGrant(_ context.Context, did syntax.DID, session string) (saves.GrantWork, error) {
	if a.withdrawn || did != "did:plc:viewer" || session != "browser" {
		return saves.GrantWork{}, errors.New("not authorized")
	}
	return a.work, nil
}

func (a *feedSavedAccess) SavesReadState(context.Context, saves.GrantWork) (bool, saves.Progress, error) {
	return !a.missing, a.progress, nil
}

func TestFeedSavedLookup(t *testing.T) {
	const reply = "at://did:plc:author/social.coves.community.comment/reply"
	const hidden = "at://did:plc:author/social.coves.community.comment/hidden"
	work := saves.GrantWork{OwnerDID: "did:plc:viewer", Origin: "https://site.test", Generation: 4, Incarnation: "current", GrantSessionID: "private-grant"}
	for _, tc := range []struct {
		name             string
		before, during   func(*feedSavedAccess)
		positive, absent bool
	}{
		{"ready", nil, nil, true, true},
		{"invalid records", func(a *feedSavedAccess) { a.progress.Rejected = 1 }, nil, true, true},
		{"delayed and invalid", func(a *feedSavedAccess) { a.progress.Delayed = true; a.progress.Rejected = 1 }, nil, true, false},
		{"lag ends with warning", func(a *feedSavedAccess) { a.progress.Delayed = true }, func(a *feedSavedAccess) { a.progress.Delayed = false; a.progress.Rejected = 1 }, true, false},
		{"lag begins", nil, func(a *feedSavedAccess) { a.progress.Applied = false; a.progress.PreviouslyComplete = true }, true, false},
		{"lag ends", func(a *feedSavedAccess) { a.progress.Applied = false; a.progress.PreviouslyComplete = true }, func(a *feedSavedAccess) { a.progress.Applied = true }, true, false},
		{"session switched", nil, func(a *feedSavedAccess) { a.session.SessionID = "another-browser" }, false, false},
		{"recovery", nil, func(a *feedSavedAccess) { a.progress.Verification++ }, false, false},
		{"hidden", nil, func(a *feedSavedAccess) { a.progress.Hidden = true }, false, false},
		{"catalogue removed", nil, func(a *feedSavedAccess) { a.missing = true }, false, false},
		{"withdrawn", nil, func(a *feedSavedAccess) { a.withdrawn = true }, false, false},
		{"replacement", nil, func(a *feedSavedAccess) { a.work.GrantSessionID = "other-grant" }, false, false},
		{"wrong owner", func(a *feedSavedAccess) { a.work.OwnerDID = "did:plc:peer" }, nil, false, false},
		{"not catalogued", func(a *feedSavedAccess) { a.missing = true }, nil, false, false},
		{"initial sync", func(a *feedSavedAccess) { a.progress.Applied = false }, nil, false, false},
		{"session mismatch", nil, nil, false, false},
		{"disabled", nil, nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &feedSavedAccess{work: work, progress: saves.Progress{Authorized: true, Backfilled: true, Applied: true, Verification: 9}}
			if tc.before != nil {
				tc.before(a)
			}
			session := &oauth.ClientSessionData{AccountDID: work.OwnerDID, SessionID: "browser"}
			a.session = session
			if tc.name == "session mismatch" {
				session.AccountDID = "did:plc:peer"
			}
			r := authenticatedRequest()
			r = r.WithContext(middleware.SetTestOAuthSession(r.Context(), session))
			lookup := SavedLookup{Access: a, Tokens: saves.PageTokens{8}, Targets: func(_ context.Context, uris []string, viewer string) (map[string]comments.SavedSubjectRef, error) {
				require.Equal(t, "did:plc:viewer", viewer)
				refs := map[string]comments.SavedSubjectRef{}
				for _, uri := range uris {
					if uri == hidden {
						continue
					}
					ref := comments.SavedSubjectRef{URI: uri, RootURI: uri, Kind: "post"}
					if uri == reply {
						ref.Kind = "comment"
						ref.RootURI = upvotedSubjectURI
					}
					refs[uri] = ref
				}
				return refs, nil
			}, Identities: func(_ context.Context, w saves.GrantWork, uris []string) (map[string][]saves.Identity, error) {
				require.Equal(t, work, w)
				require.NotContains(t, uris, hidden)
				require.True(t, tc.positive || tc.during != nil, "unauthorized identity read")
				if tc.during != nil {
					tc.during(a)
				}
				result := map[string][]saves.Identity{}
				for _, uri := range uris {
					switch uri {
					case upvotedSubjectURI:
						result[uri] = []saves.Identity{{Key: "a", CID: "first"}, {Key: "b", CID: "second"}}
					case reply:
						result[uri] = []saves.Identity{{Key: "c", CID: "third"}}
					}
				}
				return result, nil
			}}
			if tc.name == "disabled" {
				lookup = SavedLookup{}
			}
			root := &posts.PostView{URI: upvotedSubjectURI, Viewer: &posts.ViewerState{Saved: new(true), SavedURI: new("stale"), SaveVersion: "stale", Vote: new("up"), Tags: []string{"tag"}, Moderation: []string{"label"}}}
			miss := &posts.PostView{URI: unvotedSubjectURI}
			answer := &comments.CommentView{URI: reply, Post: &comments.CommentRef{URI: root.URI}, Viewer: &comments.CommentViewerState{Saved: new(false), SaveVersion: "stale", Vote: new("down"), CommunityModeration: []string{"remove"}}}
			invisible := &comments.CommentView{URI: hidden, Viewer: &comments.CommentViewerState{Saved: new(true), SaveVersion: "stale"}}
			lookup.Populate(r, []*posts.PostView{root, miss, root}, []*comments.CommentView{answer, invisible})
			assert.Nil(t, invisible.Viewer)
			require.NotNil(t, root.Viewer)
			require.NotNil(t, answer.Viewer)
			assert.Nil(t, root.Viewer.SavedURI)
			require.Equal(t, new("up"), root.Viewer.Vote)
			require.Equal(t, []string{"tag"}, root.Viewer.Tags)
			require.Equal(t, []string{"label"}, root.Viewer.Moderation)
			require.Equal(t, new("down"), answer.Viewer.Vote)
			require.Equal(t, []string{"remove"}, answer.Viewer.CommunityModeration)
			if tc.positive {
				assert.Equal(t, new(true), root.Viewer.Saved)
				assert.Equal(t, new(true), answer.Viewer.Saved)
				assert.NoError(t, lookup.Tokens.CheckVersion(work, root.URI, []saves.Identity{{Key: "a", CID: "first"}, {Key: "b", CID: "second"}}, root.Viewer.SaveVersion))
				assert.NoError(t, lookup.Tokens.CheckVersion(work, reply, []saves.Identity{{Key: "c", CID: "third"}}, answer.Viewer.SaveVersion))
			} else {
				require.Nil(t, root.Viewer.Saved)
				require.Empty(t, root.Viewer.SaveVersion)
				require.Nil(t, answer.Viewer.Saved)
				require.Empty(t, answer.Viewer.SaveVersion)
			}
			if tc.absent {
				require.NotNil(t, miss.Viewer)
				require.Equal(t, new(false), miss.Viewer.Saved)
			} else if miss.Viewer != nil {
				require.Nil(t, miss.Viewer.Saved)
			}
			if miss.Viewer != nil {
				require.Empty(t, miss.Viewer.SaveVersion)
				require.Nil(t, miss.Viewer.SavedURI)
			}
		})
	}
}
