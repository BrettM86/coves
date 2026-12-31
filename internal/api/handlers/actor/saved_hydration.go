package actor

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"time"

	"Coves/internal/api/handlers/common"
	"Coves/internal/api/middleware"
	"Coves/internal/core/comments"
	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"
	"Coves/internal/core/saves"
	"Coves/internal/core/votes"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

type SavedHydrator struct {
	ReadState   func(context.Context, saves.GrantWork) (bool, saves.Progress, error)
	Targets     func(context.Context, []string, string) (map[string]comments.SavedSubjectRef, error)
	Posts       func(context.Context, []string, string) (map[string]*posts.PostView, error)
	Comments    func(context.Context, []string, string) (map[string]*comments.CommentView, map[string]bool, error)
	Identities  func(context.Context, saves.GrantWork, []string) (map[string][]saves.Identity, error)
	Tokens      saves.PageTokens
	Votes       votes.Service
	Authority   moderation.Authority
	Communities moderation.CommunityViewer
	InstanceDID string
}

type SavedPageView struct {
	Items     []savedItemView `json:"items"`
	SyncState string          `json:"syncState"`
	Reason    string          `json:"reason,omitempty"`
	Retryable bool            `json:"retryable,omitempty"`
	Cursor    string          `json:"cursor,omitempty"`
}

type savedItemView struct {
	Subject     string          `json:"subject"`
	SavedAt     time.Time       `json:"savedAt"`
	SaveVersion string          `json:"saveVersion"`
	View        savedTargetView `json:"view"`
}

type savedTargetView struct {
	Type    string                `json:"$type"`
	Post    *posts.PostView       `json:"post,omitempty"`
	Comment *comments.CommentView `json:"comment,omitempty"`
	Root    *posts.PostView       `json:"root,omitempty"`
}

// Hydrate needs the same authorized grant used to read page. The caller
// rechecks that grant before sending the result. Never expose lookup details
// (which may contain private subjects) through the retry path.
func (h SavedHydrator) Hydrate(r *http.Request, w saves.GrantWork, page saves.Page) (SavedPageView, error) {
	viewer := middleware.GetUserDID(r)
	if viewer == "" || viewer != w.OwnerDID.String() {
		return SavedPageView{}, saves.ErrScopeRetry
	}
	out := SavedPageView{
		Items: make([]savedItemView, len(page.Items)), SyncState: page.SyncState,
		Reason: page.Reason, Retryable: page.Retryable, Cursor: page.Cursor,
	}
	if len(page.Items) == 0 {
		return out, nil
	}
	ctx := r.Context()
	subjects := make([]string, len(page.Items))
	for i, item := range page.Items {
		subjects[i] = item.Subject
	}
	refs, err := h.Targets(ctx, subjects, viewer)
	if err != nil {
		return SavedPageView{}, saves.ErrScopeRetry
	}
	var commentURIs []string
	postURIs := make(map[string]bool)
	for _, ref := range refs {
		switch ref.Kind {
		case comments.LikedSubjectPost:
			postURIs[ref.URI] = true
		case comments.LikedSubjectComment:
			commentURIs = append(commentURIs, ref.URI)
			postURIs[ref.RootURI] = true
		}
	}
	replies, blocked, err := h.Comments(comments.WithPrivateHydration(ctx), commentURIs, viewer)
	if err != nil {
		return SavedPageView{}, saves.ErrScopeRetry
	}
	views, err := h.Posts(ctx, slices.Collect(maps.Keys(postURIs)), viewer)
	if err != nil {
		return SavedPageView{}, saves.ErrScopeRetry
	}
	// Admission, privacy or a parent can change while loading the views.
	// Check both eligibility and the actual CIDs we are about to serve.
	current, err := h.Targets(ctx, subjects, viewer)
	if err != nil {
		return SavedPageView{}, saves.ErrScopeRetry
	}

	// Own each viewer object before applying request-specific actions.
	roots := make(map[string]*posts.PostView)
	var feed []*posts.FeedViewPost
	var visibleReplies []*comments.CommentView
	for i, item := range page.Items {
		out.Items[i] = savedItemView{
			Subject: item.Subject, SavedAt: item.SavedAt.UTC(), SaveVersion: item.SaveVersion,
			View: savedTargetView{Type: "social.coves.actor.getSaved#unavailableItem"},
		}
		ref := refs[item.Subject]
		if ref != current[item.Subject] {
			continue
		}
		switch ref.Kind {
		case comments.LikedSubjectPost:
			post := views[item.Subject]
			if post == nil || post.URI != item.Subject || post.CID != ref.CID {
				continue
			}
			view := savedPostCopy(post, postURIs)
			view.Viewer.Saved, view.Viewer.SaveVersion = new(true), item.SaveVersion
			out.Items[i].View = savedTargetView{Type: "social.coves.actor.getSaved#savedPost", Post: view}
			feed = append(feed, &posts.FeedViewPost{Post: view})
		case comments.LikedSubjectComment:
			reply, post := replies[item.Subject], views[ref.RootURI]
			if blocked[item.Subject] || reply == nil || reply.IsDeleted || reply.URI != item.Subject || reply.CID != ref.CID ||
				reply.Post == nil || reply.Post.URI != ref.RootURI || post == nil || post.URI != ref.RootURI || post.CID != ref.RootCID {
				continue
			}
			view := *reply
			view.CommunityDID = ref.CommunityDID
			view.Viewer = &comments.CommentViewerState{}
			if reply.Viewer != nil {
				*view.Viewer = *reply.Viewer
			}
			view.Viewer.Saved, view.Viewer.SaveVersion = new(true), item.SaveVersion
			visibleReplies = append(visibleReplies, &view)
			if roots[post.URI] == nil {
				roots[post.URI] = savedPostCopy(post, postURIs)
				feed = append(feed, &posts.FeedViewPost{Post: roots[post.URI]})
			}
			out.Items[i].View = savedTargetView{Type: "social.coves.actor.getSaved#savedComment", Comment: &view, Root: roots[post.URI]}
		}
	}
	// A post appearing twice must use one snapshot even if the owner
	// unsaves it between grouping this page and loading the comment roots.
	for _, item := range page.Items {
		if root := roots[item.Subject]; root != nil {
			root.Viewer.Saved, root.Viewer.SaveVersion = new(true), item.SaveVersion
			delete(roots, item.Subject)
		}
	}
	var identities map[string][]saves.Identity
	if len(roots) > 0 {
		identities, err = h.Identities(ctx, w, slices.Collect(maps.Keys(roots)))
		if err != nil {
			return SavedPageView{}, saves.ErrScopeRetry
		}
	}
	member, progress, err := h.ReadState(ctx, w)
	if err != nil || page.RecheckProjection(member, progress) != nil {
		return SavedPageView{}, saves.ErrScopeRetry
	}
	out.SyncState, out.Reason, out.Retryable = page.SyncState, page.Reason, page.Retryable
	for uri, root := range roots {
		if ids := identities[uri]; len(ids) > 0 {
			version := h.Tokens.Version(w, uri, ids)
			if version == "" {
				return SavedPageView{}, saves.ErrScopeRetry
			}
			root.Viewer.Saved, root.Viewer.SaveVersion = new(true), version
		} else if page.SyncState == "ready" {
			root.Viewer.Saved = new(false)
		}
	}
	common.PopulateViewerVoteState(ctx, r, h.Votes, feed)
	common.PopulateViewerModeration(r, h.Authority, h.InstanceDID, feed)
	common.PopulateCommunityViewerModeration(r, h.Communities, feed)
	common.PopulateCommentViewerVoteState(r, h.Votes, visibleReplies)
	common.PopulateCommentViewerModeration(r, h.Authority, h.InstanceDID, visibleReplies)
	common.PopulateCommentCommunityViewerModeration(r, h.Communities, visibleReplies)
	return out, nil
}

func savedPostCopy(post *posts.PostView, pendingMedia map[string]bool) *posts.PostView {
	// Project only accepted posts, once even when a root also appears directly.
	if pendingMedia[post.URI] {
		posts.TransformBlobRefsToURLs(post)
		delete(pendingMedia, post.URI)
	}
	view := *post
	if author := post.Author; author != nil && (author.Handle == "" || author.Handle == author.DID) {
		copy := *author
		copy.Handle = syntax.HandleInvalid.String()
		view.Author = &copy
	}
	view.Viewer = &posts.ViewerState{}
	if post.Viewer != nil {
		*view.Viewer = *post.Viewer
		view.Viewer.Saved, view.Viewer.SaveVersion, view.Viewer.SavedURI = nil, "", nil
	}
	return &view
}
