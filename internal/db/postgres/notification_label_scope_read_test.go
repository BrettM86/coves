//go:build integration

package postgres

import (
	"encoding/json"
	"testing"

	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"
	"Coves/internal/core/posts"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// labelScope on contentLabeled and appealResolved rows read through the real
// list service and unread count (PRD_COMMUNITY_MODERATOR_NSFW § 4.9): a row
// stored with no moderation detail, as every instance row is, serves
// labelScope "instance" and no community or moderator; a community row serves
// labelScope "community", the community and the moderator its detail names.

// servedLabelScope is the view's labelScope as listNotifications serializes
// it; "" when the view serves none.
func servedLabelScope(t *testing.T, view notifications.NotificationView) string {
	t.Helper()
	encoded, err := json.Marshal(view)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(encoded, &fields))
	scope, _ := fields["labelScope"].(string)
	return scope
}

// B8: an instance contentLabeled row, an instance appealResolved row (NULL
// moderation_detail, as the instance paths store them), and a community
// contentLabeled and appealResolved row (stored with the community detail
// naming the moderator).
func TestLabelScopeRead_ServedFields(t *testing.T) {
	t.Parallel()
	r := newContentRemovalReadFixture(t)
	authorDID := r.recipient(t, "labelscopeauthor")
	moderatorHandle := ""
	require.NoError(t, r.db.QueryRowContext(t.Context(), `SELECT handle FROM users WHERE did = $1`, r.moderatorDID).
		Scan(&moderatorHandle))

	instanceLabeled := r.postTitled(t, authorDID, "Instance labeled post", posts.AdmissionStatusAccepted, false)
	instanceAppealed := r.postTitled(t, authorDID, "Instance appeal post", posts.AdmissionStatusAccepted, false)
	communityLabeled := r.postTitled(t, authorDID, "Community labeled post", posts.AdmissionStatusAccepted, false)
	communityAppealed := r.postTitled(t, authorDID, "Community appeal post", posts.AdmissionStatusAccepted, false)
	communityDetail := `{"labelScope":"community","communityDid":"` + r.communityDID + `","moderatorDid":"` + r.moderatorDID + `"}`
	store := func(reason notifications.Reason, subject moderation.StrongRef, appealOutcome, detail any) {
		t.Helper()
		_, err := insertNotificationShape(t.Context(), r.outcomeNotificationFixture, authorDID, notificationShape{
			reason: string(reason), subjectURI: subject.URI, subjectCID: subject.CID,
			eventID: "label-scope-event-" + testkit.TID(), appealOutcome: appealOutcome, detail: detail,
		})
		require.NoError(t, err, "fixture: the %s row is stored", reason)
	}
	store(notifications.ReasonContentLabeled, instanceLabeled, nil, nil)
	store(notifications.ReasonAppealResolved, instanceAppealed, "granted", nil)
	store(notifications.ReasonContentLabeled, communityLabeled, nil, communityDetail)
	store(notifications.ReasonAppealResolved, communityAppealed, "denied", communityDetail)

	views := r.requireUnreadAgreement(t, authorDID, 4)
	for _, tc := range []struct {
		name      string
		reason    notifications.Reason
		subject   moderation.StrongRef
		wantScope string
		community bool // community and moderator served
	}{
		{"instance contentLabeled", notifications.ReasonContentLabeled, instanceLabeled, "instance", false},
		{"instance appealResolved", notifications.ReasonAppealResolved, instanceAppealed, "instance", false},
		{"community contentLabeled", notifications.ReasonContentLabeled, communityLabeled, "community", true},
		{"community appealResolved", notifications.ReasonAppealResolved, communityAppealed, "community", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := viewAbout(t, views, tc.reason, tc.subject.URI)
			assert.Equal(t, tc.wantScope, servedLabelScope(t, view), "labelScope")
			if !tc.community {
				assert.Nil(t, view.Community, "no community is served")
				assert.Nil(t, view.Moderator, "no moderator is served")
				return
			}
			if assert.NotNil(t, view.Community, "the community is served") {
				assert.Equal(t, r.communityDID, view.Community.DID)
				assert.Equal(t, r.communityHandle, view.Community.Handle)
				assert.Equal(t, "Test Community", view.Community.Name)
			}
			if assert.NotNil(t, view.Moderator, "the moderator is served") {
				assert.Equal(t, r.moderatorDID, view.Moderator.DID)
				assert.Equal(t, moderatorHandle, view.Moderator.Handle)
			}
		})
	}
}
