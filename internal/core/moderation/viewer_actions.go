package moderation

import (
	"Coves/internal/core/comments"
	"Coves/internal/core/posts"
)

// PostViewerActions lists the moderation actions the viewer may take on a post,
// using the modlog action tokens. A post removed by this instance offers only
// restore; a post removed solely by another authority offers nothing. A live
// post offers remove plus either label or, when this instance already applied
// the nsfw label, retract-label. Callers must already have established that
// the viewer is an instance admin.
func PostViewerActions(instanceDID string, m *posts.ModerationView) []string {
	if m != nil && m.State == ModerationStateRemoved {
		if hasInstancePostSource(instanceDID, m.Sources) {
			return []string{ActionRestore}
		}
		return nil
	}
	if m != nil {
		for _, label := range m.ContentLabels {
			if label.Value == LabelNSFW && hasInstancePostSource(instanceDID, label.Sources) {
				return []string{ActionRemove, ActionRetractLabel}
			}
		}
	}
	return []string{ActionRemove, ActionLabel}
}

// CommentViewerActions lists the moderation actions the viewer may take on a
// comment. A comment removed by this instance offers restore, even when its
// author also deleted it; any other deleted or removed placeholder offers
// nothing. A live comment offers remove plus either label or, when this
// instance already applied the nsfw label, retract-label. Callers must already
// have established that the viewer is an instance admin.
func CommentViewerActions(instanceDID string, view *comments.CommentView) []string {
	if view == nil {
		return nil
	}
	if m := view.Moderation; m != nil && m.State == ModerationStateRemoved {
		if hasInstanceCommentSource(instanceDID, m.Sources) {
			return []string{ActionRestore}
		}
		return nil
	}
	if view.IsDeleted {
		return nil
	}
	if m := view.Moderation; m != nil {
		for _, label := range m.ContentLabels {
			if label.Value == LabelNSFW && hasInstanceCommentSource(instanceDID, label.Sources) {
				return []string{ActionRemove, ActionRetractLabel}
			}
		}
	}
	return []string{ActionRemove, ActionLabel}
}

func hasInstanceCommentSource(instanceDID string, sources []comments.ModerationSourceView) bool {
	for _, source := range sources {
		if isThisInstanceSource(instanceDID, source.AuthorityDID, source.Scope.Kind) {
			return true
		}
	}
	return false
}

func hasInstancePostSource(instanceDID string, sources []posts.ModerationSourceView) bool {
	for _, source := range sources {
		if isThisInstanceSource(instanceDID, source.AuthorityDID, source.Scope.Kind) {
			return true
		}
	}
	return false
}

// isThisInstanceSource reports whether a moderation source is this instance
// acting at instance scope.
func isThisInstanceSource(instanceDID, authorityDID, scopeKind string) bool {
	return authorityDID == instanceDID && scopeKind == ScopeInstance
}

// CommunityViewerAuthority is the community authority a viewer holds in one
// community.
type CommunityViewerAuthority string

const (
	CommunityAuthorityNone      CommunityViewerAuthority = ""
	CommunityAuthorityModerator CommunityViewerAuthority = "moderator"
	// CommunityAuthorityOwner is the owner, or an instance admin acting for
	// the community.
	CommunityAuthorityOwner CommunityViewerAuthority = "owner"
)

// Community viewer action tokens with no modlog name.
const (
	ActionBanAuthor    = "ban-author"
	ActionBanAccount   = "ban-account"
	ActionUnbanAccount = "unban-account"
)

// CommunityPostViewerState is what CommunityPostViewerActions reads about a
// post in the community the view is evaluated in.
type CommunityPostViewerState struct {
	AdmissionStatus   string // community admission status: accepted, pending, pending_reacceptance, removed, rejected, "" (no row)
	RemovedByInstance bool   // an active instance-scope removal (served as an instance tombstone)
	MarkActive        bool   // an active community-scope nsfw label decision in this view's community
	AuthorHoldsRole   bool
}

// CommunityCommentViewerState is what CommunityCommentViewerActions reads
// about a comment in the community the view is evaluated in.
type CommunityCommentViewerState struct {
	RemovedByCommunity bool // removed by this view's community
	RemovedByInstance  bool
	AuthorDeleted      bool
	Placeholder        bool // served as a placeholder for any reason (removed, community-ban hide, deleted), not as a live comment
	MarkActive         bool
	AuthorHoldsRole    bool
}

// CommunityPostViewerActions lists the community moderation actions the viewer
// may take on a post in a community, in the order remove or restore, label or
// retract-label, ban-author.
//
// A viewer without community authority gets nothing. A post whose admission
// is accepted, pending or pending reacceptance offers remove; a community-
// removed post offers restore; any other status (rejected, or no admission
// row) offers neither. retract-label is offered whenever the community's mark
// is active, whatever the post's state; label only on an unmarked post in a
// markable admission status that the instance has not removed. ban-author
// follows whatever the admission status, because a community ban does not
// depend on the post, unless the author holds a role in the community, which
// a community ban refuses.
func CommunityPostViewerActions(authority CommunityViewerAuthority, state CommunityPostViewerState) []string {
	if authority == CommunityAuthorityNone {
		return nil
	}
	var actions []string
	markable := false
	switch state.AdmissionStatus {
	case "accepted", "pending", "pending_reacceptance":
		actions = []string{ActionRemove}
		markable = true
	case "removed":
		actions = []string{ActionRestore}
	}
	switch {
	case state.MarkActive:
		actions = append(actions, ActionRetractLabel)
	case markable && !state.RemovedByInstance:
		actions = append(actions, ActionLabel)
	}
	if !state.AuthorHoldsRole {
		actions = append(actions, ActionBanAuthor)
	}
	return actions
}

// CommunityCommentViewerActions lists the community moderation actions the
// viewer may take on a comment in a community, in the order remove or
// restore, label or retract-label, ban-author.
//
// An author-deleted comment offers only retract-label, when the community's
// mark is active (a community-removed comment is served as a deleted
// placeholder but is not author-deleted). Otherwise a comment the community
// removed offers restore and any other offers remove; retract-label follows an
// active mark, and label is offered only on an unmarked live comment that no
// community or instance removed and that is not served as a placeholder.
// ban-author follows unless the author holds a role in the community.
func CommunityCommentViewerActions(authority CommunityViewerAuthority, state CommunityCommentViewerState) []string {
	if authority == CommunityAuthorityNone {
		return nil
	}
	if state.AuthorDeleted {
		if state.MarkActive {
			return []string{ActionRetractLabel}
		}
		return nil
	}
	actions := []string{ActionRemove}
	if state.RemovedByCommunity {
		actions = []string{ActionRestore}
	}
	switch {
	case state.MarkActive:
		actions = append(actions, ActionRetractLabel)
	case !state.Placeholder && !state.RemovedByCommunity && !state.RemovedByInstance:
		actions = append(actions, ActionLabel)
	}
	if !state.AuthorHoldsRole {
		actions = append(actions, ActionBanAuthor)
	}
	return actions
}

// CommunityViewerActions lists the community moderation actions the viewer may
// take on the community itself.
// A moderator may ban and unban accounts; the owner (or an instance admin
// acting for the community) may also grant and remove roles and transfer
// ownership.
func CommunityViewerActions(authority CommunityViewerAuthority) []string {
	switch authority {
	case CommunityAuthorityModerator:
		return []string{ActionBanAccount, ActionUnbanAccount}
	case CommunityAuthorityOwner:
		return []string{ActionBanAccount, ActionUnbanAccount, ActionGrantRole, ActionRemoveRole, ActionTransferOwnership}
	default:
		return nil
	}
}
