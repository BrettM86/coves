package actor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"Coves/internal/api/middleware"
	"Coves/internal/core/blobs"
	"Coves/internal/core/comments"
	"Coves/internal/core/moderation"
	"Coves/internal/core/moderation/moderationtest"
	"Coves/internal/core/posts"
	"Coves/internal/core/saves"
	"Coves/internal/core/votes"
)

const (
	savedReply  = "at://did:plc:writer/social.coves.community.comment/reply"
	savedRoot   = "at://did:plc:writer/social.coves.community.postv2/thread"
	savedLegacy = "at://did:plc:likedpostauthor/social.coves.community.post/abc"
)

type savedFixture struct {
	SavedHydrator
	work       saves.GrantWork
	page       saves.Page
	reply      *comments.CommentView
	root       *posts.PostView
	identities map[string][]saves.Identity
}

func newSavedFixture(t *testing.T) *savedFixture {
	t.Helper()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	f := &savedFixture{
		work: saves.GrantWork{OwnerDID: likesViewerDID, Origin: "https://instance.test", Incarnation: "91cdcefc-52ec-43fc-b101-50252d8d80f8", Generation: 4},
		page: saves.Page{SyncState: "ready", Items: []saves.PageItem{
			{Subject: savedReply, SavedAt: at, SaveVersion: "reply-version"},
			{Subject: savedLegacy, SavedAt: at.Add(-time.Hour), SaveVersion: "legacy-version"},
			{Subject: likesPostURI, SavedAt: at.Add(-2 * time.Hour), SaveVersion: "post-version"},
		}},
		reply:      &comments.CommentView{URI: savedReply, Post: &comments.CommentRef{URI: savedRoot, CID: "earlier"}, Record: map[string]string{"content": "edited reply"}, Author: &posts.AuthorView{DID: "did:plc:writer"}, Moderation: &comments.ModerationView{State: "clear", ContentLabels: []comments.ContentLabelView{{Value: "nsfw"}}}},
		root:       &posts.PostView{URI: savedRoot, CID: "current", Viewer: &posts.ViewerState{Tags: []string{"root-tag"}}},
		identities: map[string][]saves.Identity{savedRoot: {{Key: "first", CID: "cid-one"}, {Key: "second", CID: "cid-two"}}},
	}
	f.Tokens = saves.PageTokens{17}
	f.page.Verification = 7
	f.ReadState = func(context.Context, saves.GrantWork) (bool, saves.Progress, error) {
		return true, saves.Progress{Authorized: true, Backfilled: true, Applied: true, Verification: 7}, nil
	}
	f.root.Author = f.reply.Author
	f.reply.CID = "reply-cid"
	f.root.Status = "accepted"
	f.root.Community = &posts.CommunityRef{DID: "did:plc:place"}
	f.Authority = likesAdminAuthority(likesViewerDID)
	f.InstanceDID = "did:web:instance.test"
	f.Targets = func(_ context.Context, uris []string, viewer string) (map[string]comments.SavedSubjectRef, error) {
		require.Equal(t, f.work.OwnerDID.String(), viewer)
		refs := make(map[string]comments.SavedSubjectRef)
		for _, uri := range uris {
			switch uri {
			case savedReply:
				refs[uri] = comments.SavedSubjectRef{URI: uri, CID: "reply-cid", Kind: comments.LikedSubjectComment, RootURI: savedRoot, RootCID: "current", CommunityDID: "did:plc:place"}
			case likesPostURI, savedRoot:
				cid := "edited-post"
				if uri == savedRoot {
					cid = "current"
				}
				refs[uri] = comments.SavedSubjectRef{URI: uri, CID: cid, Kind: comments.LikedSubjectPost, RootURI: uri, RootCID: cid, CommunityDID: "did:plc:place"}
			}
		}
		return refs, nil
	}
	f.Comments = func(_ context.Context, uris []string, viewer string) (map[string]*comments.CommentView, map[string]bool, error) {
		require.Equal(t, f.work.OwnerDID.String(), viewer)
		views := map[string]*comments.CommentView{}
		for _, uri := range uris {
			if uri == savedReply && f.reply != nil {
				views[uri] = f.reply
			}
		}
		return views, nil, nil
	}
	f.Posts = func(_ context.Context, uris []string, viewer string) (map[string]*posts.PostView, error) {
		require.Equal(t, f.work.OwnerDID.String(), viewer)
		views := map[string]*posts.PostView{}
		for _, uri := range uris {
			switch uri {
			case savedRoot:
				if f.root != nil {
					views[uri] = f.root
				}
			case likesPostURI:
				views[uri] = &posts.PostView{URI: uri, CID: "edited-post", Status: "accepted", Author: &posts.AuthorView{DID: "did:plc:writer"}, Community: &posts.CommunityRef{DID: "did:plc:place"}, Viewer: &posts.ViewerState{Tags: []string{"keep"}}}
			}
		}
		return views, nil
	}
	f.Identities = func(_ context.Context, w saves.GrantWork, uris []string) (map[string][]saves.Identity, error) {
		require.Equal(t, f.work, w)
		result := map[string][]saves.Identity{}
		for _, uri := range uris {
			if ids, ok := f.identities[uri]; ok {
				result[uri] = ids
			}
		}
		return result, nil
	}
	return f
}

func savedRequest(viewer string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	return r.WithContext(middleware.SetTestUserDID(r.Context(), viewer))
}

type savedWirePage struct {
	SyncState, Reason, Cursor string
	Retryable                 bool
	Items                     []struct {
		Subject, SavedAt, SaveVersion string
		View                          struct {
			Type                string `json:"$type"`
			Comment, Post, Root struct {
				URI, CID   string
				Author     struct{ DID, Handle string }
				Viewer     map[string]any
				Record     map[string]string
				Moderation *comments.ModerationView
			}
		}
	}
}

func (f *savedFixture) read(t *testing.T) savedWirePage {
	t.Helper()
	result, err := f.Hydrate(savedRequest(f.work.OwnerDID.String()), f.work, f.page)
	require.NoError(t, err)
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	var page savedWirePage
	require.NoError(t, json.Unmarshal(raw, &page))
	require.Len(t, page.Items, len(f.page.Items))
	require.NotContains(t, string(raw), `"savedUri"`)
	return page
}

func savedModerator(marks *moderationtest.CommunityMarkReader) moderationtest.CommunityViewer {
	return moderationtest.CommunityViewer{Authority: map[string]map[string]moderation.CommunityViewerAuthority{
		"did:plc:place": {likesViewerDID: moderation.CommunityAuthorityModerator},
	}, Marks: marks}
}

func TestSavedHydrationMarkFailure(t *testing.T) {
	f := newSavedFixture(t)
	marks := &moderationtest.CommunityMarkReader{Err: errors.New("private lookup " + savedReply)}
	f.Communities = savedModerator(marks)
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prior)
	page := f.read(t)
	require.NotEmpty(t, marks.Calls)
	require.NotContains(t, page.Items[0].View.Comment.Viewer["communityModeration"], "label")
	require.NotContains(t, logs.String(), "private lookup")
}

func TestSavedHydrationEligibilityChange(t *testing.T) {
	for _, change := range []string{"private", "moved", "transient reply", "transient root", "error"} {
		t.Run(change, func(t *testing.T) {
			f := newSavedFixture(t)
			loaded := false
			read := f.Comments
			f.Comments = func(ctx context.Context, uris []string, viewer string) (map[string]*comments.CommentView, map[string]bool, error) {
				loaded = true
				f.reply.Record = map[string]string{"content": "private edit"}
				if change == "transient reply" {
					f.reply.CID = "private-cid"
				}
				if change == "transient root" {
					f.root.CID = "private-cid"
				}
				return read(ctx, uris, viewer)
			}
			lookup := f.Targets
			f.Targets = func(ctx context.Context, uris []string, viewer string) (map[string]comments.SavedSubjectRef, error) {
				refs, err := lookup(ctx, uris, viewer)
				if loaded {
					switch change {
					case "private":
						delete(refs, savedReply)
						delete(refs, likesPostURI)
					case "moved":
						ref := refs[savedReply]
						ref.CommunityDID = "did:plc:other"
						refs[savedReply] = ref
					case "error":
						return nil, errors.New("recheck failed")
					}
				}
				return refs, err
			}
			out, err := f.Hydrate(savedRequest(likesViewerDID), f.work, f.page)
			if change == "error" {
				require.ErrorIs(t, err, saves.ErrScopeRetry)
				return
			}
			require.NoError(t, err)
			unavailable := savedTargetView{Type: "social.coves.actor.getSaved#unavailableItem"}
			require.Equal(t, unavailable, out.Items[0].View)
			if change == "private" {
				require.Equal(t, unavailable, out.Items[2].View)
			}
		})
	}
}

func TestSavedHydrationFailedMediaProjection(t *testing.T) {
	for _, visibility := range []string{"visible", "withdrawn"} {
		t.Run(visibility, func(t *testing.T) {
			f := newSavedFixture(t)
			f.work.OwnerDID = "did:plc:writer"
			f.page.Items[2].Subject = savedRoot
			f.root.Author.PDSURL = "https://writer-pds.test"
			f.root.Embed = map[string]any{"$type": "social.coves.embed.images", "images": []any{}}
			if visibility == "withdrawn" {
				lookup := f.Targets
				first := true
				f.Targets = func(ctx context.Context, uris []string, viewer string) (map[string]comments.SavedSubjectRef, error) {
					if !first {
						return nil, nil
					}
					first = false
					return lookup(ctx, uris, viewer)
				}
			}
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(prior)
			page := f.read(t)
			if visibility == "withdrawn" {
				require.Empty(t, page.Items[2].View.Post.URI)
				require.NotContains(t, logs.String(), "[EMBED-VIEW]")
				return
			}
			require.Equal(t, savedRoot, page.Items[0].View.Root.URI)
			require.Equal(t, savedRoot, page.Items[2].View.Post.URI)
			require.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("[EMBED-VIEW]")))
			require.NotContains(t, logs.String(), f.root.Author.DID)
			require.NotContains(t, logs.String(), f.root.Author.PDSURL)
		})
	}
}

func TestSavedHydrationMedia(t *testing.T) {
	blobs.ResetImageURLConfigForTesting()
	blobs.SetImageURLConfig(blobs.ImageURLConfig{ProxyEnabled: true, ProxyBaseURL: "https://img.example.test"})
	t.Cleanup(blobs.ResetImageURLConfigForTesting)
	f := newSavedFixture(t)
	f.page.Items[2].Subject = savedRoot
	const embed = `{"$type":"social.coves.embed.images","images":[{"image":{"$type":"blob","ref":{"$link":"bafkreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku"},"mimeType":"image/jpeg","size":48213},"alt":"harbour"}]}`
	require.NoError(t, json.Unmarshal([]byte(embed), &f.root.Embed))
	require.NoError(t, json.Unmarshal([]byte(`{"content":"a","facets":[{"index":{"byteStart":0,"byteEnd":1},"features":[{"$type":"social.coves.richtext.facet#image","index":2}]}],"embed":`+embed+`}`), &f.root.Record))
	out, err := f.Hydrate(savedRequest(likesViewerDID), f.work, f.page)
	require.NoError(t, err)
	for _, post := range []*posts.PostView{out.Items[0].View.Root, out.Items[2].View.Post} {
		require.NotNil(t, post)
		gallery := post.Embed.(map[string]any)
		require.Equal(t, "social.coves.embed.images#view", gallery["$type"])
		require.Contains(t, gallery["images"].([]any)[0].(map[string]any)["fullsize"], "https://img.example.test/")
		record := post.Record.(map[string]any)
		require.Empty(t, record["facets"])
		raw, err := json.Marshal(record["embed"])
		require.NoError(t, err)
		require.JSONEq(t, embed, string(raw))
	}
}

func TestSavedHydrationDirectRootAfterRemoval(t *testing.T) {
	f := newSavedFixture(t)
	f.page.Items[2].Subject = savedRoot
	// The save was removed after the page read, before the root identity lookup.
	delete(f.identities, savedRoot)

	page := f.read(t)
	post, root := page.Items[2].View.Post, page.Items[0].View.Root
	require.Equal(t, savedRoot, post.URI)
	require.Equal(t, savedRoot, root.URI)
	for _, viewer := range []map[string]any{post.Viewer, root.Viewer} {
		require.Equal(t, true, viewer["saved"])
		require.Equal(t, f.page.Items[2].SaveVersion, viewer["saveVersion"])
	}
}

func TestSavedHydrationPostDIDFallbackHandle(t *testing.T) {
	f := newSavedFixture(t)
	f.page.Items[2].Subject = savedRoot
	did := f.root.Author.DID
	f.root.Author.Handle = did

	page := f.read(t)
	require.Equal(t, did, f.root.Author.DID)
	require.Equal(t, did, f.root.Author.Handle)
	require.Equal(t, did, f.reply.Author.Handle)
	post, root := page.Items[2].View.Post, page.Items[0].View.Root
	require.Equal(t, did, post.Author.DID)
	require.Equal(t, did, root.Author.DID)
	require.Equal(t, "handle.invalid", post.Author.Handle)
	require.Equal(t, "handle.invalid", root.Author.Handle)
}

func TestSavedHydrationMixedPage(t *testing.T) {
	f := newSavedFixture(t)
	f.Communities = savedModerator(nil)
	f.page.SyncState, f.page.Reason, f.page.Cursor, f.page.Retryable = "delayed", "provider-unavailable", "next-page", true
	// getLikes batches the visible roots and direct posts together.
	lookup := f.Posts
	f.Posts = func(ctx context.Context, uris []string, viewer string) (map[string]*posts.PostView, error) {
		require.ElementsMatch(t, []string{savedRoot, likesPostURI}, uris)
		return lookup(ctx, uris, viewer)
	}
	f.Votes = &mockVoteServiceForComments{viewerVotes: map[string]votes.ViewerVote{
		savedRoot:  {Direction: "up", URI: "root-vote"},
		savedReply: {Direction: "up", URI: "reply-vote"}, likesPostURI: {Direction: "down", URI: "post-vote"},
	}}
	page := f.read(t)
	require.Equal(t, "delayed", page.SyncState)
	require.Equal(t, "provider-unavailable", page.Reason)
	require.Equal(t, "next-page", page.Cursor)
	require.True(t, page.Retryable)
	for i, want := range []struct{ subject, date, version, kind string }{
		{savedReply, "2026-01-02T03:04:05Z", "reply-version", "savedComment"},
		{savedLegacy, "2026-01-02T02:04:05Z", "legacy-version", "unavailableItem"},
		{likesPostURI, "2026-01-02T01:04:05Z", "post-version", "savedPost"},
	} {
		item := page.Items[i]
		require.Equal(t, want.subject, item.Subject)
		require.Equal(t, want.date, item.SavedAt)
		require.Equal(t, want.version, item.SaveVersion)
		require.Equal(t, "social.coves.actor.getSaved#"+want.kind, item.View.Type)
	}
	reply, root, post := page.Items[0].View.Comment, page.Items[0].View.Root, page.Items[2].View.Post
	require.Equal(t, savedReply, reply.URI)
	require.Equal(t, "edited reply", reply.Record["content"])
	require.NotNil(t, reply.Moderation)
	require.Equal(t, []comments.ContentLabelView{{Value: "nsfw"}}, reply.Moderation.ContentLabels)
	require.Equal(t, savedRoot, root.URI)
	require.Equal(t, "current", root.CID)
	require.Equal(t, likesPostURI, post.URI)
	require.Equal(t, "edited-post", post.CID)
	require.Equal(t, []any{"keep"}, post.Viewer["tags"])
	for _, tc := range []struct {
		viewer                 map[string]any
		version, vote, voteURI string
	}{
		{reply.Viewer, "reply-version", "up", "reply-vote"},
		{post.Viewer, "post-version", "down", "post-vote"},
		{root.Viewer, f.Tokens.Version(f.work, savedRoot, f.identities[savedRoot]), "up", "root-vote"},
	} {
		require.Equal(t, true, tc.viewer["saved"])
		require.Equal(t, tc.version, tc.viewer["saveVersion"])
		require.Equal(t, tc.vote, tc.viewer["vote"])
		require.Equal(t, tc.voteURI, tc.viewer["voteUri"])
		require.Contains(t, tc.viewer["moderation"], "remove")
		require.Contains(t, tc.viewer["communityModeration"], "remove")
	}
}

func TestSavedHydrationProjectionChange(t *testing.T) {
	for _, change := range []string{"reset", "replacement", "lost membership", "lookup error", "lag"} {
		t.Run(change, func(t *testing.T) {
			f := newSavedFixture(t)
			state := f.ReadState
			member, progress, err := state(t.Context(), f.work)
			f.ReadState = func(_ context.Context, w saves.GrantWork) (bool, saves.Progress, error) {
				require.Equal(t, f.work, w)
				return member, progress, err
			}
			f.Identities = func(context.Context, saves.GrantWork, []string) (map[string][]saves.Identity, error) {
				switch change {
				case "reset":
					progress.Hidden = true
				case "replacement":
					progress.Verification++
				case "lost membership":
					member = false
				case "lookup error":
					err = errors.New("private state")
				case "lag":
					progress.Applied = false
					progress.PreviouslyComplete = true
				}
				return nil, nil
			}
			if change == "lag" {
				out := f.read(t)
				require.Equal(t, "delayed", out.SyncState)
				require.NotContains(t, out.Items[0].View.Root.Viewer, "saved")
				return
			}
			_, hydrateErr := f.Hydrate(savedRequest(likesViewerDID), f.work, f.page)
			require.ErrorIs(t, hydrateErr, saves.ErrScopeRetry)
		})
	}
}

func TestSavedHydrationOwners(t *testing.T) {
	f := newSavedFixture(t)
	first := f.read(t)
	root := first.Items[0].View.Root.Viewer
	require.Equal(t, true, root["saved"])
	version, _ := root["saveVersion"].(string)
	require.NoError(t, f.Tokens.CheckVersion(f.work, savedRoot, []saves.Identity{{Key: "first", CID: "cid-one"}, {Key: "second", CID: "cid-two"}}, version))
	require.Equal(t, true, first.Items[0].View.Comment.Viewer["saved"])
	require.Equal(t, "post-version", first.Items[2].View.Post.Viewer["saveVersion"])
	_, err := f.Hydrate(savedRequest("did:plc:other"), f.work, f.page)
	require.Error(t, err)
	f.work.OwnerDID = "did:plc:other"
	f.identities = nil
	f.page.Items[0].SaveVersion = "other-version"
	second := f.read(t)
	require.Equal(t, "other-version", second.Items[0].View.Comment.Viewer["saveVersion"])
	require.NotContains(t, second.Items[0].View.Comment.Viewer, "moderation")
	root = second.Items[0].View.Root.Viewer
	require.Equal(t, false, root["saved"])
	require.NotContains(t, root, "saveVersion")
	f.page.SyncState = "delayed"
	f.page.Reason = "provider-unavailable"
	root = f.read(t).Items[0].View.Root.Viewer
	require.Equal(t, []any{"root-tag"}, root["tags"])
	require.NotContains(t, root, "saved")
	require.NotContains(t, root, "saveVersion")
}

func TestSavedHydrationUnavailable(t *testing.T) {
	for _, reason := range []string{"missing", "tombstone", "hidden root"} {
		t.Run(reason, func(t *testing.T) {
			f := newSavedFixture(t)
			f.page.Items = f.page.Items[:1]
			reply, root := f.reply, f.root
			switch reason {
			case "missing":
				f.reply = nil
			case "tombstone":
				f.reply.IsDeleted = true
				f.reply.DeletionReason = strPtr("moderator")
			case "hidden root":
				f.root = nil
			}
			result, err := f.Hydrate(savedRequest(likesViewerDID), f.work, f.page)
			require.NoError(t, err)
			raw, err := json.Marshal(result)
			require.NoError(t, err)
			var page struct{ Items []json.RawMessage }
			require.NoError(t, json.Unmarshal(raw, &page))
			require.Len(t, page.Items, 1)
			require.JSONEq(t, `{"subject":"at://did:plc:writer/social.coves.community.comment/reply","savedAt":"2026-01-02T03:04:05Z","saveVersion":"reply-version","view":{"$type":"social.coves.actor.getSaved#unavailableItem"}}`, string(page.Items[0]))
			f.reply, f.root = reply, root
			reply.IsDeleted, reply.DeletionReason = false, nil
			require.Equal(t, savedReply, f.read(t).Items[0].View.Comment.URI)
		})
	}
}

func TestSavedHydrationRetry(t *testing.T) {
	failure := errors.New("store unavailable")
	for _, stage := range []string{"eligibility", "comments", "posts", "root identities"} {
		t.Run(stage, func(t *testing.T) {
			f := newSavedFixture(t)
			switch stage {
			case "eligibility":
				f.Targets = func(context.Context, []string, string) (map[string]comments.SavedSubjectRef, error) {
					return nil, failure
				}
			case "comments":
				f.Comments = func(context.Context, []string, string) (map[string]*comments.CommentView, map[string]bool, error) {
					return nil, nil, failure
				}
			case "posts":
				f.Posts = func(context.Context, []string, string) (map[string]*posts.PostView, error) { return nil, failure }
			case "root identities":
				f.Identities = func(context.Context, saves.GrantWork, []string) (map[string][]saves.Identity, error) {
					return nil, failure
				}
			}
			_, err := f.Hydrate(savedRequest(likesViewerDID), f.work, f.page)
			require.Error(t, err, "retry instead of returning unavailable rows")
		})
	}
}
