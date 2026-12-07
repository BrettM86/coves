package moderation_test

import (
	"testing"

	"Coves/internal/core/moderation"

	"github.com/stretchr/testify/assert"
)

func TestCommunityPostViewerActions(t *testing.T) {
	moderator := moderation.CommunityAuthorityModerator
	for _, tc := range []struct {
		name      string
		authority moderation.CommunityViewerAuthority
		state     moderation.CommunityPostViewerState
		want      []string
	}{
		{name: "moderator on an accepted post by an author without a role", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "accepted"}, want: []string{"remove", "label", "ban-author"}},
		{name: "moderator on a community-removed post", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "removed"}, want: []string{"restore", "ban-author"}},
		{name: "moderator on a pending post", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "pending"}, want: []string{"remove", "label", "ban-author"}},
		{name: "moderator on a post pending reacceptance", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "pending_reacceptance"}, want: []string{"remove", "label", "ban-author"}},
		{name: "moderator on a rejected post", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "rejected"}, want: []string{"ban-author"}},
		{name: "moderator on a post with no admission row", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: ""}, want: []string{"ban-author"}},
		{name: "moderator on a rejected post whose author holds a role", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "rejected", AuthorHoldsRole: true}, want: nil},
		{name: "moderator on a post with no admission row whose author holds a role", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "", AuthorHoldsRole: true}, want: nil},
		{name: "viewer without community authority on a post with no admission row", authority: moderation.CommunityAuthorityNone, state: moderation.CommunityPostViewerState{AdmissionStatus: ""}, want: nil},
		{name: "moderator on an accepted post whose author holds a role", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "accepted", AuthorHoldsRole: true}, want: []string{"remove", "label"}},
		{name: "moderator on a removed post whose author holds a role", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "removed", AuthorHoldsRole: true}, want: []string{"restore"}},
		{name: "viewer without community authority on an accepted post", authority: moderation.CommunityAuthorityNone, state: moderation.CommunityPostViewerState{AdmissionStatus: "accepted"}, want: nil},
		{name: "viewer without community authority on a removed post", authority: moderation.CommunityAuthorityNone, state: moderation.CommunityPostViewerState{AdmissionStatus: "removed"}, want: nil},
		{name: "viewer without community authority on a marked accepted post", authority: moderation.CommunityAuthorityNone, state: moderation.CommunityPostViewerState{AdmissionStatus: "accepted", MarkActive: true}, want: nil},
		{name: "owner on an accepted post", authority: moderation.CommunityAuthorityOwner, state: moderation.CommunityPostViewerState{AdmissionStatus: "accepted"}, want: []string{"remove", "label", "ban-author"}},
		{name: "moderator on a marked accepted post", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "accepted", MarkActive: true}, want: []string{"remove", "retract-label", "ban-author"}},
		{name: "moderator on a marked community-removed post", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "removed", MarkActive: true}, want: []string{"restore", "retract-label", "ban-author"}},
		{name: "moderator on a marked rejected post", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "rejected", MarkActive: true}, want: []string{"retract-label", "ban-author"}},
		{name: "moderator on an unmarked instance-removed accepted post", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "accepted", RemovedByInstance: true}, want: []string{"remove", "ban-author"}},
		{name: "moderator on a marked instance-removed accepted post", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "accepted", RemovedByInstance: true, MarkActive: true}, want: []string{"remove", "retract-label", "ban-author"}},
		{name: "moderator on a marked accepted post whose author holds a role", authority: moderator, state: moderation.CommunityPostViewerState{AdmissionStatus: "accepted", MarkActive: true, AuthorHoldsRole: true}, want: []string{"remove", "retract-label"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := moderation.CommunityPostViewerActions(tc.authority, tc.state)
			if tc.want == nil {
				assert.Empty(t, got, "the viewer may take no community action, so viewer.communityModeration must be omitted")
				return
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCommunityCommentViewerActions(t *testing.T) {
	moderator := moderation.CommunityAuthorityModerator
	for _, tc := range []struct {
		name      string
		authority moderation.CommunityViewerAuthority
		state     moderation.CommunityCommentViewerState
		want      []string
	}{
		{name: "moderator on a live comment by an author without a role", authority: moderator, want: []string{"remove", "label", "ban-author"}},
		{name: "moderator on a community-removed comment", authority: moderator, state: moderation.CommunityCommentViewerState{RemovedByCommunity: true, Placeholder: true}, want: []string{"restore", "ban-author"}},
		{name: "moderator on a comment deleted by its author", authority: moderator, state: moderation.CommunityCommentViewerState{AuthorDeleted: true, Placeholder: true}, want: nil},
		{name: "moderator on a live comment whose author holds a role", authority: moderator, state: moderation.CommunityCommentViewerState{AuthorHoldsRole: true}, want: []string{"remove", "label"}},
		{name: "moderator on a community-removed comment whose author holds a role", authority: moderator, state: moderation.CommunityCommentViewerState{RemovedByCommunity: true, Placeholder: true, AuthorHoldsRole: true}, want: []string{"restore"}},
		{name: "owner on a live comment", authority: moderation.CommunityAuthorityOwner, want: []string{"remove", "label", "ban-author"}},
		{name: "viewer without community authority on a live comment", authority: moderation.CommunityAuthorityNone, want: nil},
		{name: "viewer without community authority on a community-removed comment", authority: moderation.CommunityAuthorityNone, state: moderation.CommunityCommentViewerState{RemovedByCommunity: true, Placeholder: true}, want: nil},
		{name: "viewer without community authority on a marked live comment", authority: moderation.CommunityAuthorityNone, state: moderation.CommunityCommentViewerState{MarkActive: true}, want: nil},
		{name: "moderator on a marked live comment", authority: moderator, state: moderation.CommunityCommentViewerState{MarkActive: true}, want: []string{"remove", "retract-label", "ban-author"}},
		{name: "moderator on a marked community-removed comment", authority: moderator, state: moderation.CommunityCommentViewerState{RemovedByCommunity: true, Placeholder: true, MarkActive: true}, want: []string{"restore", "retract-label", "ban-author"}},
		{name: "moderator on an unmarked instance-removed comment", authority: moderator, state: moderation.CommunityCommentViewerState{RemovedByInstance: true, Placeholder: true}, want: []string{"remove", "ban-author"}},
		{name: "moderator on a marked instance-removed comment", authority: moderator, state: moderation.CommunityCommentViewerState{RemovedByInstance: true, Placeholder: true, MarkActive: true}, want: []string{"remove", "retract-label", "ban-author"}},
		{name: "moderator on a marked comment deleted by its author", authority: moderator, state: moderation.CommunityCommentViewerState{AuthorDeleted: true, Placeholder: true, MarkActive: true}, want: []string{"retract-label"}},
		{name: "moderator on an unmarked community-ban hide placeholder", authority: moderator, state: moderation.CommunityCommentViewerState{Placeholder: true}, want: []string{"remove", "ban-author"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := moderation.CommunityCommentViewerActions(tc.authority, tc.state)
			if tc.want == nil {
				assert.Empty(t, got, "the viewer may take no community action, so viewer.communityModeration must be omitted")
				return
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCommunityViewerActions(t *testing.T) {
	for _, tc := range []struct {
		name      string
		authority moderation.CommunityViewerAuthority
		want      []string
	}{
		{name: "owner", authority: moderation.CommunityAuthorityOwner, want: []string{"ban-account", "unban-account", "grant-role", "remove-role", "transfer-ownership"}},
		{name: "moderator", authority: moderation.CommunityAuthorityModerator, want: []string{"ban-account", "unban-account"}},
		{name: "no community authority", authority: moderation.CommunityAuthorityNone, want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := moderation.CommunityViewerActions(tc.authority)
			if tc.want == nil {
				assert.Empty(t, got, "the viewer may take no community action, so viewer.communityModeration must be omitted")
				return
			}
			assert.Equal(t, tc.want, got)
		})
	}
}
