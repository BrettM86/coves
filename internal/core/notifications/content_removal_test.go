package notifications_test

import (
	"encoding/json"
	"testing"

	"Coves/internal/core/notifications"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A row carries its subject's text only while the subject is live, except
// that the author of a removed subject sees it on contentRemoved and
// contentRestored rows. Deletion, withheld removals and instance removals
// strip the text from every row.
func TestSubjectTextVisible(t *testing.T) {
	for _, test := range []struct {
		name  string
		facts notifications.SubjectTextFacts
		want  bool
	}{
		{"contentRemoved author removed by moderator", notifications.SubjectTextFacts{Reason: notifications.ReasonContentRemoved, RecipientIsAuthor: true, State: notifications.ReferenceRemovedByModerator}, true},
		{"contentRestored author removed by moderator", notifications.SubjectTextFacts{Reason: notifications.ReasonContentRestored, RecipientIsAuthor: true, State: notifications.ReferenceRemovedByModerator}, true},
		{"contentRestored author live", notifications.SubjectTextFacts{Reason: notifications.ReasonContentRestored, RecipientIsAuthor: true, State: notifications.ReferenceLive}, true},
		{"contentRemoved author deleted", notifications.SubjectTextFacts{Reason: notifications.ReasonContentRemoved, RecipientIsAuthor: true, State: notifications.ReferenceDeleted}, false},
		{"contentRemoved author withheld", notifications.SubjectTextFacts{Reason: notifications.ReasonContentRemoved, RecipientIsAuthor: true, State: notifications.ReferenceRemovedByModerator, Withheld: true}, false},
		{"contentRemoved author instance removed", notifications.SubjectTextFacts{Reason: notifications.ReasonContentRemoved, RecipientIsAuthor: true, State: notifications.ReferenceRemovedByServerAdmin, InstanceRemoved: true}, false},
		{"contentRemoved non-author removed", notifications.SubjectTextFacts{Reason: notifications.ReasonContentRemoved, State: notifications.ReferenceRemovedByModerator}, false},
		{"postReply author removed", notifications.SubjectTextFacts{Reason: notifications.ReasonPostReply, RecipientIsAuthor: true, State: notifications.ReferenceRemovedByModerator}, false},
		{"postReply live", notifications.SubjectTextFacts{Reason: notifications.ReasonPostReply, State: notifications.ReferenceLive}, true},
		{"upvote live", notifications.SubjectTextFacts{Reason: notifications.ReasonUpvote, RecipientIsAuthor: true, State: notifications.ReferenceLive}, true},
		{"contentRemoved author live withheld", notifications.SubjectTextFacts{Reason: notifications.ReasonContentRemoved, RecipientIsAuthor: true, State: notifications.ReferenceLive, Withheld: true}, false},
		{"postReply live withheld", notifications.SubjectTextFacts{Reason: notifications.ReasonPostReply, State: notifications.ReferenceLive, Withheld: true}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, notifications.SubjectTextVisible(test.facts))
		})
	}
}

// A content removal detail stores its scope, community, code and reason; only
// a community-scope detail keeps the moderator.
func TestContentRemovalDetail(t *testing.T) {
	for _, test := range []struct {
		name     string
		scope    notifications.RemovalScope
		code     string
		wantJSON string
		parsed   notifications.ModerationDetail
	}{
		{
			name:     "community",
			scope:    notifications.RemovalScopeCommunity,
			code:     "spam",
			wantJSON: `{"communityDid":"did:plc:community","removalScope":"community","removalCode":"spam","removalReason":"Off topic","moderatorDid":"did:plc:moderator"}`,
			parsed: notifications.ModerationDetail{
				CommunityDID: "did:plc:community", RemovalScope: notifications.RemovalScopeCommunity,
				RemovalCode: "spam", RemovalReason: "Off topic", ModeratorDID: "did:plc:moderator",
			},
		},
		{
			name:     "instance",
			scope:    notifications.RemovalScopeInstance,
			code:     "social.coves.moderation.defs#reasonSpam",
			wantJSON: `{"communityDid":"did:plc:community","removalScope":"instance","removalCode":"social.coves.moderation.defs#reasonSpam","removalReason":"Off topic"}`,
			parsed: notifications.ModerationDetail{
				CommunityDID: "did:plc:community", RemovalScope: notifications.RemovalScopeInstance,
				RemovalCode: "social.coves.moderation.defs#reasonSpam", RemovalReason: "Off topic",
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			detail := notifications.NewContentRemovalDetail(test.scope, "did:plc:community", test.code, "Off topic", "did:plc:moderator")
			encoded, err := json.Marshal(detail)
			require.NoError(t, err)
			assert.JSONEq(t, test.wantJSON, string(encoded))

			parsed, err := notifications.ParseModerationDetail([]byte(test.wantJSON))
			require.NoError(t, err)
			assert.Equal(t, test.parsed, parsed)
		})
	}
}
