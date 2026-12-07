//go:build integration

package postgres

import (
	"testing"

	"Coves/internal/core/notifications"
	"Coves/internal/core/posts"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The author's exemption on contentRemoved and contentRestored rows when the
// post is neither removed nor admitted, and the community half of the withheld
// admission match.

// A removal row is visible to its recipient, the author, whatever the post's
// public state (PRD §4.3): an admin removes a post that was never accepted and
// then lifts the removal, so the post is pending (or pending_reacceptance,
// after an edit) and not deleted. Both rows list and count for the author,
// read live, and survive the hidden-reference sweep.
func TestContentRemovalVisibility_UnadmittedPostAfterLiftedRemovalListedToAuthor(t *testing.T) {
	t.Parallel()
	r := newContentRemovalReadFixture(t)
	for _, status := range []posts.AdmissionStatus{posts.AdmissionStatusPending, posts.AdmissionStatusPendingReacceptance} {
		t.Run(string(status), func(t *testing.T) {
			authorDID := r.recipient(t, "liftedauthor")
			post := r.postTitled(t, authorDID, "Lifted before acceptance", status, false)
			actionID := seedPostInstanceRemoval(t, r.db, fixtures.InstanceDID(), post.URI, "social.coves.moderation.defs#reasonSpam")
			removedID := r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, post, nil,
				r.removalDetail("instance", "spam", "Selling followers"))
			r.liftInstanceRemoval(t, actionID)
			restoredID := r.notifyRemoval(t, authorDID, notifications.ReasonContentRestored, post, nil,
				r.removalDetail("instance", "spam", "Lifted on review"))

			views := r.requireUnreadAgreement(t, authorDID, 2)
			for _, reason := range []notifications.Reason{notifications.ReasonContentRemoved, notifications.ReasonContentRestored} {
				view := viewAbout(t, views, reason, post.URI)
				assert.Empty(t, view.Subject.Status, "%s: the post reads live to its author", reason)
			}

			_, err := r.db.ExecContext(t.Context(),
				`UPDATE notifications SET sort_at = now() - make_interval(hours => 192) WHERE id IN ($1, $2)`, removedID, restoredID)
			require.NoError(t, err)
			_, err = retentionSweeper(t, r.db).SweepHiddenReferenceNotifications(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 2, r.count(t, `SELECT count(*) FROM notifications WHERE id IN ($1, $2)`, removedID, restoredID),
				"the hidden-reference sweep keeps the author's removal rows")
		})
	}
}

// Only the post's own community's admission can withhold its text: another
// community's removed admission coded doxing naming the post does not strip
// the author's title or the real community's removal reason.
func TestContentRemovalVisibility_ForeignCommunityDoxingAdmissionDoesNotWithhold(t *testing.T) {
	t.Parallel()
	r := newContentRemovalReadFixture(t)
	authorDID := r.recipient(t, "foreignauthor")
	post := r.postTitled(t, authorDID, "Removed in its own community", posts.AdmissionStatusRemoved, true)
	r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, post, nil,
		r.removalDetail("community", "spam", "Posting spam links"))

	id := testkit.UniqueID(t)
	foreignCommunityDID := "did:plc:foreigncommunity" + id
	createTestCommunity(t, r.db, foreignCommunityDID, "foreigncommunity"+id+".coves.social", r.moderatorDID)
	seedVisibilityAdmission(t, r.db, foreignCommunityDID, post.URI, posts.AdmissionStatusRemoved, "", "doxing")

	view := viewAbout(t, r.requireUnreadAgreement(t, authorDID, 1), notifications.ReasonContentRemoved, post.URI)
	assert.Equal(t, "removedByModerator", view.Subject.Status)
	assert.Equal(t, "Removed in its own community", view.Subject.Preview, "the author's title is served")
	assert.Equal(t, "Posting spam links", view.RemovalReason, "the real community's removal reason is served")
}
