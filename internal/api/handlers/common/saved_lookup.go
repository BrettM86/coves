package common

import (
	"context"
	"maps"
	"net/http"
	"slices"

	"Coves/internal/api/middleware"
	"Coves/internal/core/comments"
	"Coves/internal/core/posts"
	"Coves/internal/core/saves"
)

type SavedLookup struct {
	Access     saves.PageAccess
	Tokens     saves.PageTokens
	Targets    func(context.Context, []string, string) (map[string]comments.SavedSubjectRef, error)
	Identities func(context.Context, saves.GrantWork, []string) (map[string][]saves.Identity, error)
}

type savedState struct {
	saved   *bool
	version string
}

// Populate replaces only the saved fields on response-owned nodes. Never trust
// inherited state, even when a lookup is disabled or the caller is anonymous.
func (l SavedLookup) Populate(r *http.Request, cards []*posts.PostView, replies []*comments.CommentView) {
	subjects := make(map[string]struct{}, len(cards)+len(replies))
	for _, card := range cards {
		if card != nil {
			subjects[card.URI] = struct{}{}
		}
	}
	for _, reply := range replies {
		if reply != nil && !reply.IsDeleted {
			subjects[reply.URI] = struct{}{}
		}
	}
	states := l.lookup(r, subjects)
	for _, card := range cards {
		if card == nil {
			continue
		}
		state := states[card.URI]
		if card.Viewer == nil && state.saved != nil {
			card.Viewer = &posts.ViewerState{}
		}
		if v := card.Viewer; v != nil {
			v.Saved, v.SaveVersion, v.SavedURI = state.saved, state.version, nil
		}
	}
	for _, reply := range replies {
		if reply == nil {
			continue
		}
		var state savedState
		if !reply.IsDeleted {
			state = states[reply.URI]
		}
		if reply.Viewer == nil && state.saved != nil {
			reply.Viewer = &comments.CommentViewerState{}
		}
		if v := reply.Viewer; v != nil {
			v.Saved, v.SaveVersion = state.saved, state.version
			if v.IsEmpty() {
				reply.Viewer = nil
			}
		}
	}
}

// lookup is local only: no discovery, refresh or remote bookmark reads on a
// content request. A failed check leaves all saved state unknown.
func (l SavedLookup) lookup(r *http.Request, subjects map[string]struct{}) map[string]savedState {
	if len(subjects) == 0 || l.Access == nil || l.Tokens == (saves.PageTokens{}) {
		return nil
	}
	session := middleware.GetOAuthSession(r)
	if session == nil || session.SessionID == "" || session.AccountDID == "" || session.AccountDID.String() != middleware.GetUserDID(r) {
		return nil
	}
	ctx, owner, sessionID := r.Context(), session.AccountDID, session.SessionID
	grant, err := l.Access.SavesReadGrant(ctx, owner, sessionID)
	if err != nil || grant.OwnerDID != owner {
		return nil
	}
	member, before, err := l.Access.SavesReadState(ctx, grant)
	if err != nil || !member || !before.Status().Visible {
		return nil
	}
	visible, err := l.Targets(ctx, slices.Collect(maps.Keys(subjects)), owner.String())
	if err != nil || len(visible) == 0 {
		return nil
	}
	identities, err := l.Identities(ctx, grant, slices.Collect(maps.Keys(visible)))
	if err != nil {
		return nil
	}
	// A recovery can replace the projection without changing the grant. Both
	// observations must also be ready before a missing record means false.
	page := saves.Page{Verification: before.Verification, SyncState: before.Status().State}
	member, after, err := l.Access.SavesReadState(ctx, grant)
	if err != nil || page.RecheckProjection(member, after) != nil {
		return nil
	}
	pages := saves.PageService{Access: l.Access}
	if pages.RecheckGrant(ctx, grant, sessionID, nil) != nil {
		return nil
	}
	current := middleware.GetOAuthSession(r)
	if current == nil || current.AccountDID != owner || current.SessionID != sessionID || middleware.GetUserDID(r) != owner.String() {
		return nil
	}
	states := make(map[string]savedState, len(visible))
	for uri := range visible {
		if ids := identities[uri]; len(ids) > 0 {
			states[uri] = savedState{saved: new(true), version: l.Tokens.Version(grant, uri, ids)}
		} else if page.SyncState == "ready" {
			states[uri] = savedState{saved: new(false)}
		}
	}
	return states
}

// ResponseCards collects request-owned views for one mixed lookup. Repeated
// roots share a single copy so media transforms run once per source post.
type ResponseCards struct {
	Posts    []*posts.PostView
	Comments []*comments.CommentView
	roots    map[*posts.PostView]*posts.PostView
}

func (c *ResponseCards) Post(source *posts.PostView) *posts.PostView {
	if source == nil {
		return nil
	}
	if view := c.roots[source]; view != nil {
		return view
	}
	if c.roots == nil {
		c.roots = make(map[*posts.PostView]*posts.PostView)
	}
	view := ResponsePost(source)
	c.roots[source] = view
	c.Posts = append(c.Posts, view)
	return view
}

func (c *ResponseCards) Comment(source *comments.CommentView) *comments.CommentView {
	if source == nil {
		return nil
	}
	view := *source
	if source.Viewer != nil {
		view.Viewer = new(*source.Viewer)
	}
	c.Comments = append(c.Comments, &view)
	return &view
}

// ResponsePost isolates viewer writes and the in-place media transformations
// from shared service cards. Record facet filtering already copies the record.
func ResponsePost(post *posts.PostView) *posts.PostView {
	view := *post
	if post.Viewer != nil {
		view.Viewer = new(*post.Viewer)
	}
	view.Embed = copyEmbed(post.Embed)
	return &view
}

func copyEmbed(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := maps.Clone(v)
		for key, item := range v {
			out[key] = copyEmbed(item)
		}
		return out
	case []any:
		out := slices.Clone(v)
		for i, item := range v {
			out[i] = copyEmbed(item)
		}
		return out
	default:
		return value
	}
}
