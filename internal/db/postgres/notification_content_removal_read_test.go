//go:build integration

package postgres

import (
	"testing"
	"time"

	"Coves/internal/core/blobs"
	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"
	"Coves/internal/core/posts"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// contentRemoved and contentRestored rows inserted directly (no writer exists
// yet) and read through the real list service and the real unread count: the
// author's exemption for removed subjects, the author's delete winning, the
// served community, scope, code, reason and moderator, and the stored subject
// CID.

// contentRemovalReadFixture is the outcome notification fixture with its own
// community, a moderator users row, and a list service and unread count built
// with the instance authority the removal seed helpers use.
type contentRemovalReadFixture struct {
	*outcomeNotificationFixture
	read            notifications.ReadRepository
	communityDID    string
	communityHandle string
	moderatorDID    string
}

func newContentRemovalReadFixture(t *testing.T) *contentRemovalReadFixture {
	t.Helper()
	f := newOutcomeNotificationFixture(t)
	id := testkit.UniqueID(t)
	r := &contentRemovalReadFixture{
		outcomeNotificationFixture: f,
		communityDID:               "did:plc:removalcommunity" + id,
		communityHandle:            "removalcommunity" + id + ".coves.social",
		moderatorDID:               "did:plc:removalmoderator" + id,
	}
	createTestUser(t, f.db, "removalmoderator"+id+".test", r.moderatorDID)
	createTestCommunity(t, f.db, r.communityDID, r.communityHandle, r.moderatorDID)
	f.community = r.communityDID
	read, ok := NewNotificationRepository(f.db, WithNotificationAccountRestrictionAuthority(fixtures.InstanceDID())).(notifications.ReadRepository)
	require.True(t, ok, "the notification repository serves reads")
	r.read = read
	f.list = notifications.NewListService(read, NewUserRepository(f.db), NewPostRepository(f.db), NewCommentRepository(f.db))
	return r
}

// recipient is a native account whose notifications were last seen an hour
// ago, before every row the test stores.
func (r *contentRemovalReadFixture) recipient(t *testing.T, label string) string {
	t.Helper()
	did := r.author(t, label)
	retentionSeenAt(t, r.db, did, time.Now().Add(-time.Hour))
	return did
}

// postTitled is authorDID's post titled title in the fixture's community: an
// accepted one, or one its community removed (with the public withdrawal
// marker when it had been public).
func (r *contentRemovalReadFixture) postTitled(t *testing.T, authorDID, title string, status posts.AdmissionStatus, wasPublic bool) moderation.StrongRef {
	t.Helper()
	uri := seedVisibilityPost(t, r.db, r.communityDID, authorDID, testkit.TID(), title, time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC))
	seedVisibilityAdmission(t, r.db, r.communityDID, uri, status, "", "")
	if wasPublic {
		seedWithdrawalMarker(t, r.db, uri, "communityWithdrawal", "3lremovalrev22")
	}
	return moderation.StrongRef{URI: uri, CID: postContentCID(t, r.db, uri)}
}

// commentSaying is commenterDID's comment on root whose text is content.
func (r *contentRemovalReadFixture) commentSaying(t *testing.T, commenterDID string, root moderation.StrongRef, content string) moderation.StrongRef {
	t.Helper()
	comment := r.comment(t, commenterDID, root)
	_, err := r.db.ExecContext(t.Context(), `UPDATE comments SET content = $2 WHERE uri = $1`, comment.URI, content)
	require.NoError(t, err)
	return comment
}

// notifyRemoval stores one contentRemoved or contentRestored row for
// recipientDID about subject (rootPostURI only for a comment subject) with the
// stored moderation detail JSON.
func (r *contentRemovalReadFixture) notifyRemoval(t *testing.T, recipientDID string, reason notifications.Reason, subject moderation.StrongRef, rootPostURI any, detail string) int64 {
	t.Helper()
	id, err := insertNotificationShape(t.Context(), r.outcomeNotificationFixture, recipientDID, notificationShape{
		reason: string(reason), subjectURI: subject.URI, subjectCID: subject.CID, rootPostURI: rootPostURI,
		eventID: "removal-event-" + testkit.TID(), detail: detail,
	})
	require.NoError(t, err, "fixture: the %s row is stored", reason)
	return id
}

// notifyReply stores one reply-type row for recipientDID produced by actorDID's
// record.
func (r *contentRemovalReadFixture) notifyReply(t *testing.T, recipientDID, actorDID string, reason notifications.Reason, record moderation.StrongRef, subjectURI, rootPostURI any) {
	t.Helper()
	_, err := r.db.ExecContext(t.Context(), `INSERT INTO notifications
		(recipient_did, reason, record_uri, record_cid, actor_did, subject_uri, root_post_uri, record_created_at, sort_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, now(), now())`,
		recipientDID, string(reason), record.URI, record.CID, actorDID, subjectURI, rootPostURI)
	require.NoError(t, err, "fixture: the %s row is stored", reason)
}

// requireUnreadAgreement lists recipientDID's notifications and requires the
// listed unread rows, the unread count and want to agree.
func (r *contentRemovalReadFixture) requireUnreadAgreement(t *testing.T, recipientDID string, want int) []notifications.NotificationView {
	t.Helper()
	views := r.listed(t, recipientDID)
	unread := 0
	for _, view := range views {
		if !view.IsRead {
			unread++
		}
	}
	count, err := r.read.CountUnread(t.Context(), recipientDID)
	require.NoError(t, err)
	assert.Equal(t, want, unread, "listed unread rows")
	assert.Equal(t, want, count, "the unread count agrees with the list")
	return views
}

// viewAbout is the one listed view with reason whose subject is subjectURI.
func viewAbout(t *testing.T, views []notifications.NotificationView, reason notifications.Reason, subjectURI string) notifications.NotificationView {
	t.Helper()
	var found []notifications.NotificationView
	for _, view := range views {
		if view.Reason == reason && view.Subject != nil && view.Subject.URI == subjectURI {
			found = append(found, view)
		}
	}
	require.Len(t, found, 1, "one listed %s row about %s", reason, subjectURI)
	return found[0]
}

// A1: a post its community removed before it was ever public lists to its
// author on the contentRemoved row with its removal status and title, counts
// as unread, and survives the hidden-reference sweep 8 days on.
func TestContentRemovalRead_NeverPublicRemovedPostListedToAuthor(t *testing.T) {
	t.Parallel()
	r := newContentRemovalReadFixture(t)
	authorDID := r.recipient(t, "removalauthor")
	other := r.postTitled(t, authorDID, "Another removed post", posts.AdmissionStatusRemoved, true)
	r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, other, nil,
		`{"communityDid":"`+r.communityDID+`","removalScope":"community","removalCode":"rule-violation","moderatorDid":"`+r.moderatorDID+`"}`)
	post := r.postTitled(t, authorDID, "Never public post", posts.AdmissionStatusRemoved, false)
	id := r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, post, nil,
		`{"communityDid":"`+r.communityDID+`","removalScope":"community","removalCode":"rule-violation","moderatorDid":"`+r.moderatorDID+`"}`)

	views := r.requireUnreadAgreement(t, authorDID, 2)
	view := viewAbout(t, views, notifications.ReasonContentRemoved, post.URI)
	assert.Equal(t, "removedByModerator", view.Subject.Status)
	assert.Equal(t, "Never public post", view.Subject.Preview)

	_, err := r.db.ExecContext(t.Context(),
		`UPDATE notifications SET sort_at = now() - make_interval(hours => 192) WHERE id = $1`, id)
	require.NoError(t, err)
	_, err = retentionSweeper(t, r.db).SweepHiddenReferenceNotifications(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, r.count(t, `SELECT count(*) FROM notifications WHERE id = $1`, id),
		"the hidden-reference sweep keeps the author's removal row")
	kept := viewAbout(t, r.requireUnreadAgreement(t, authorDID, 1), notifications.ReasonContentRemoved, post.URI)
	assert.Equal(t, "removedByModerator", kept.Subject.Status)
	assert.Equal(t, "Never public post", kept.Subject.Preview)
}

// I2: the author's contentRemoved rows about a publicly removed post and a
// removed comment carry the removal status and the title or excerpt; another
// user's reply-type rows produced by the same removed content read removed
// with no text.
func TestContentRemovalRead_AuthorSeesPubliclyRemovedSubject(t *testing.T) {
	t.Parallel()
	r := newContentRemovalReadFixture(t)
	authorDID := r.recipient(t, "removalauthor")
	otherDID := r.recipient(t, "removalother")
	removedPost := r.postTitled(t, authorDID, "Publicly removed post", posts.AdmissionStatusRemoved, true)
	thread := r.postTitled(t, otherDID, "Other user's thread", posts.AdmissionStatusAccepted, false)
	removedComment := r.commentSaying(t, authorDID, thread, "Removed comment text")
	seedCommunityCommentRemoval(t, r.db, r.communityDID, removedComment.URI)
	detail := `{"communityDid":"` + r.communityDID + `","removalScope":"community","removalCode":"rule-violation","moderatorDid":"` + r.moderatorDID + `"}`
	r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, removedPost, nil, detail)
	r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, removedComment, thread.URI, detail)
	r.notifyReply(t, otherDID, authorDID, notifications.ReasonMention, removedPost, nil, removedPost.URI)
	r.notifyReply(t, otherDID, authorDID, notifications.ReasonPostReply, removedComment, thread.URI, thread.URI)

	otherViews := r.requireUnreadAgreement(t, otherDID, 2)
	authorViews := r.requireUnreadAgreement(t, authorDID, 2)
	for _, tc := range []struct {
		name        string
		subject     moderation.StrongRef
		wantPreview string
		otherReason notifications.Reason
	}{
		{"post", removedPost, "Publicly removed post", notifications.ReasonMention},
		{"comment", removedComment, "Removed comment text", notifications.ReasonPostReply},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := viewAbout(t, authorViews, notifications.ReasonContentRemoved, tc.subject.URI)
			assert.Equal(t, "removedByModerator", view.Subject.Status)
			assert.Equal(t, tc.wantPreview, view.Subject.Preview, "the author sees the removed content's text")

			var replies []notifications.NotificationView
			for _, other := range otherViews {
				if other.Reason == tc.otherReason {
					replies = append(replies, other)
				}
			}
			require.Len(t, replies, 1, "one listed %s row for the other user", tc.otherReason)
			require.NotNil(t, replies[0].Record)
			assert.Equal(t, tc.subject.URI, replies[0].Record.URI)
			assert.Equal(t, "removedByModerator", replies[0].Record.Status)
			assert.Empty(t, replies[0].Record.Excerpt, "another user sees no text of the removed content")
		})
	}
}

// I3: content its community had publicly removed and its author then deleted
// reads deleted, with no text, on the author's contentRemoved row.
func TestContentRemovalRead_AuthorDeleteWins(t *testing.T) {
	t.Parallel()
	r := newContentRemovalReadFixture(t)
	authorDID := r.recipient(t, "removalauthor")
	detail := `{"communityDid":"` + r.communityDID + `","removalScope":"community","removalCode":"rule-violation","moderatorDid":"` + r.moderatorDID + `"}`

	post := r.postTitled(t, authorDID, "Removed then deleted post", posts.AdmissionStatusRemoved, true)
	r.deletePost(t, post.URI)
	r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, post, nil, detail)

	thread := r.postTitled(t, authorDID, "Live thread", posts.AdmissionStatusAccepted, false)
	comment := r.commentSaying(t, authorDID, thread, "Removed then deleted comment")
	seedCommunityCommentRemoval(t, r.db, r.communityDID, comment.URI)
	_, err := r.db.ExecContext(t.Context(), `UPDATE comments SET deleted_at = now() WHERE uri = $1`, comment.URI)
	require.NoError(t, err)
	r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, comment, thread.URI, detail)

	views := r.requireUnreadAgreement(t, authorDID, 2)
	for _, tc := range []struct {
		name    string
		subject moderation.StrongRef
	}{
		{"post", post},
		{"comment", comment},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := viewAbout(t, views, notifications.ReasonContentRemoved, tc.subject.URI)
			assert.Equal(t, "deleted", view.Subject.Status, "the author's delete wins over the removal")
			assert.Empty(t, view.Subject.Preview)
		})
	}
}

// I7: removal rows serve the community, scope, code and reason as stored;
// only community-scope rows serve the moderator, and only one with a users
// row; every row serves its stored subject CID, not the indexed one.
func TestContentRemovalRead_ServedFields(t *testing.T) {
	t.Parallel()
	r := newContentRemovalReadFixture(t)
	authorDID := r.recipient(t, "removalauthor")

	instanceRemoved := r.postTitled(t, authorDID, "Instance removed post", posts.AdmissionStatusAccepted, false)
	seedPostInstanceRemoval(t, r.db, fixtures.InstanceDID(), instanceRemoved.URI, "social.coves.moderation.defs#reasonSpam")
	communityRemoved := r.postTitled(t, authorDID, "Community removed post", posts.AdmissionStatusRemoved, true)
	unindexedModerator := r.postTitled(t, authorDID, "Removed by an unindexed moderator", posts.AdmissionStatusRemoved, true)
	restored := r.postTitled(t, authorDID, "Restored post", posts.AdmissionStatusAccepted, false)
	// Fold 3: the stored subject CID differs from the indexed one.
	communityRemoved.CID = "bafystoredremovedcida"
	restored.CID = "bafystoredrestoredcida"
	require.NotEqual(t, communityRemoved.CID, postContentCID(t, r.db, communityRemoved.URI))
	require.NotEqual(t, restored.CID, postContentCID(t, r.db, restored.URI))

	r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, instanceRemoved, nil,
		`{"communityDid":"`+r.communityDID+`","removalScope":"instance","removalCode":"spam","removalReason":"Selling followers","moderatorDid":"`+r.moderatorDID+`"}`)
	r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, communityRemoved, nil,
		`{"communityDid":"`+r.communityDID+`","removalScope":"community","removalCode":"off-topic","removalReason":"Not about gardening","moderatorDid":"`+r.moderatorDID+`"}`)
	r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, unindexedModerator, nil,
		`{"communityDid":"`+r.communityDID+`","removalScope":"community","removalCode":"off-topic","removalReason":"Wrong community","moderatorDid":"did:plc:removalunindexedmoderator"}`)
	r.notifyRemoval(t, authorDID, notifications.ReasonContentRestored, restored, nil,
		`{"communityDid":"`+r.communityDID+`","removalScope":"community","removalCode":"off-topic","removalReason":"Removed by mistake","moderatorDid":"`+r.moderatorDID+`"}`)

	views := r.requireUnreadAgreement(t, authorDID, 4)
	for _, tc := range []struct {
		name                          string
		reason                        notifications.Reason
		subject                       moderation.StrongRef
		wantScope, wantCode, wantText string
		wantModerator                 string
	}{
		{"instance scope", notifications.ReasonContentRemoved, instanceRemoved, "instance", "spam", "Selling followers", ""},
		{"community scope", notifications.ReasonContentRemoved, communityRemoved, "community", "off-topic", "Not about gardening", r.moderatorDID},
		{"community scope, unindexed moderator", notifications.ReasonContentRemoved, unindexedModerator, "community", "off-topic", "Wrong community", ""},
		{"restored", notifications.ReasonContentRestored, restored, "community", "off-topic", "Removed by mistake", r.moderatorDID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := viewAbout(t, views, tc.reason, tc.subject.URI)
			if assert.NotNil(t, view.Community, "the community is served") {
				assert.Equal(t, r.communityDID, view.Community.DID)
				assert.Equal(t, r.communityHandle, view.Community.Handle)
			}
			assert.Equal(t, tc.wantScope, view.RemovalScope)
			assert.Equal(t, tc.wantCode, view.RemovalCode)
			assert.Equal(t, tc.wantText, view.RemovalReason)
			assert.Equal(t, tc.subject.CID, view.Subject.CID, "the stored subject CID is served")
			if tc.wantModerator == "" {
				assert.Nil(t, view.Moderator, "no moderator is served")
				return
			}
			if assert.NotNil(t, view.Moderator, "the moderator is served") {
				assert.Equal(t, tc.wantModerator, view.Moderator.DID)
			}
		})
	}
}

// removalDetail is a contentRemoved or contentRestored row's stored
// moderation detail in the fixture's community; an instance-scope detail
// names no moderator.
func (r *contentRemovalReadFixture) removalDetail(scope, code, reason string) string {
	detail := `{"communityDid":"` + r.communityDID + `","removalScope":"` + scope + `","removalCode":"` + code + `"`
	if reason != "" {
		detail += `,"removalReason":"` + reason + `"`
	}
	if scope == "community" {
		detail += `,"moderatorDid":"` + r.moderatorDID + `"`
	}
	return detail + `}`
}

// imagePostTitled is authorDID's accepted image post titled title in the
// fixture's community, whose one image (a valid blob) has alt text alt.
func (r *contentRemovalReadFixture) imagePostTitled(t *testing.T, authorDID, title, alt string) moderation.StrongRef {
	t.Helper()
	uri := seedVisibilityPostWithEmbedJSON(t, r.db, r.communityDID, authorDID, testkit.TID(), title,
		`{"$type":"social.coves.embed.images","images":[{"image":{"$type":"blob","ref":{"$link":"`+outcomeNotificationImageCID+`"},"mimeType":"image/jpeg","size":123},"alt":"`+alt+`"}]}`,
		time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC))
	seedVisibilityAdmission(t, r.db, r.communityDID, uri, posts.AdmissionStatusAccepted, "", "")
	return moderation.StrongRef{URI: uri, CID: postContentCID(t, r.db, uri)}
}

// notifyLabeled stores one contentLabeled row for recipientDID about subject
// (rootPostURI only for a comment subject).
func (r *contentRemovalReadFixture) notifyLabeled(t *testing.T, recipientDID string, subject moderation.StrongRef, rootPostURI any) {
	t.Helper()
	_, err := insertNotificationShape(t.Context(), r.outcomeNotificationFixture, recipientDID, notificationShape{
		reason: string(notifications.ReasonContentLabeled), subjectURI: subject.URI, subjectCID: subject.CID,
		rootPostURI: rootPostURI, eventID: "label-event-" + testkit.TID(),
	})
	require.NoError(t, err, "fixture: the contentLabeled row is stored")
}

// seedCommentRemovalRecord applies one community removal record of comment by
// the fixture's community, coded code with reason: an apply-removal action,
// the community-scope removal decision made active by it, and the applied
// community_comment_removals row. It returns the record key and the action.
func (r *contentRemovalReadFixture) seedCommentRemovalRecord(t *testing.T, comment moderation.StrongRef, rootURI, code, reason string) (recordKey, actionID string) {
	t.Helper()
	ctx := t.Context()
	recordKey, actionID = testkit.TID(), "content-removal-read-comment-"+testkit.UniqueID(t)+"-"+code
	_, err := r.db.ExecContext(ctx, `INSERT INTO moderation_actions
		(id, actor_did, authority_did, scope_kind, scope_community_did, subject_uri, subject_collection,
		 subject_community_did, subject_root_uri, observed_cid, action, reason, origin, created_at)
		VALUES ($1, $2, $3, 'community', $3, $4, $5, $3, $6, $7, $8, $9, 'local', NOW())`,
		actionID, r.moderatorDID, r.communityDID, comment.URI, classificationCommentCollection, rootURI, comment.CID,
		moderation.ActionApplyRemoval, reason)
	require.NoError(t, err)
	_, err = r.db.ExecContext(ctx, `INSERT INTO moderation_decisions
		(authority_did, scope_kind, scope_community_did, subject_uri, kind, value, active_action_id, active)
		VALUES ($1, 'community', $1, $2, 'removal', NULL, $3, TRUE)
		ON CONFLICT ON CONSTRAINT moderation_decisions_key DO UPDATE SET
			active_action_id = EXCLUDED.active_action_id, active = TRUE`,
		r.communityDID, comment.URI, actionID)
	require.NoError(t, err)
	_, err = r.db.ExecContext(ctx, `INSERT INTO community_comment_removals
		(repository_did, record_key, record_cid, subject_uri, subject_cid, state, apply_action_id, code, reason)
		VALUES ($1, $2, $3, $4, $5, 'applied', $6, $7, $8)`,
		r.communityDID, recordKey, "bafyremovalrecord"+recordKey, comment.URI, comment.CID, actionID, code, reason)
	require.NoError(t, err)
	return recordKey, actionID
}

// withdrawCommentRemovalRecord withdraws the community's removal record
// recordKey of commentURI; the community-scope removal decision stays active,
// now made by the removal record whose apply-removal is standingActionID.
func (r *contentRemovalReadFixture) withdrawCommentRemovalRecord(t *testing.T, commentURI, recordKey, standingActionID string) {
	t.Helper()
	_, err := r.db.ExecContext(t.Context(),
		`DELETE FROM community_comment_removals WHERE repository_did = $1 AND record_key = $2`, r.communityDID, recordKey)
	require.NoError(t, err)
	_, err = r.db.ExecContext(t.Context(), `UPDATE moderation_decisions SET active_action_id = $3
		WHERE authority_did = $1 AND scope_kind = 'community' AND subject_uri = $2 AND kind = 'removal'`,
		r.communityDID, commentURI, standingActionID)
	require.NoError(t, err)
}

// liftInstanceRemoval ends the instance removal decision actionID made active.
func (r *contentRemovalReadFixture) liftInstanceRemoval(t *testing.T, actionID string) {
	t.Helper()
	_, err := r.db.ExecContext(t.Context(),
		`UPDATE moderation_decisions SET active = FALSE WHERE active_action_id = $1 AND active`, actionID)
	require.NoError(t, err)
}

// removalRowCoded is the one listed contentRemoved row about subjectURI whose
// removal code is code.
func removalRowCoded(t *testing.T, views []notifications.NotificationView, subjectURI, code string) notifications.NotificationView {
	t.Helper()
	var found []notifications.NotificationView
	for _, view := range views {
		if view.Reason == notifications.ReasonContentRemoved && view.Subject != nil && view.Subject.URI == subjectURI && view.RemovalCode == code {
			found = append(found, view)
		}
	}
	require.Len(t, found, 1, "one listed contentRemoved row about %s coded %s", subjectURI, code)
	return found[0]
}

// assertNoWithheldText requires that no position of view naming withheldURI
// carries text, a thumbnail or thumbnail alt text, and that view serves no
// removal reason.
func assertNoWithheldText(t *testing.T, view notifications.NotificationView, withheldURI string) {
	t.Helper()
	if view.Subject != nil && view.Subject.URI == withheldURI {
		assert.Empty(t, view.Subject.Preview, "%s subject preview", view.Reason)
		assert.Empty(t, view.Subject.Thumbnail, "%s subject thumbnail", view.Reason)
		assert.Empty(t, view.Subject.ThumbnailAlt, "%s subject thumbnail alt", view.Reason)
	}
	if view.Record != nil && view.Record.URI == withheldURI {
		assert.Empty(t, view.Record.Excerpt, "%s record excerpt", view.Reason)
		assert.Empty(t, view.Record.Thumbnail, "%s record thumbnail", view.Reason)
		assert.Empty(t, view.Record.ThumbnailAlt, "%s record thumbnail alt", view.Reason)
	}
	if view.RootPost != nil && view.RootPost.URI == withheldURI {
		assert.Empty(t, view.RootPost.Title, "%s root post title", view.Reason)
		assert.Empty(t, view.RootPost.Thumbnail, "%s root post thumbnail", view.Reason)
		assert.Empty(t, view.RootPost.ThumbnailAlt, "%s root post thumbnail alt", view.Reason)
	}
	assert.Empty(t, view.RemovalReason, "%s removal reason", view.Reason)
}

// I4: while a subject has an active removal coded doxing or illegal content,
// every row about it (its removal rows, an earlier ordinary removal row, an
// earlier contentLabeled and reply rows, in subject, record and root post
// positions) carries no text, thumbnail, thumbnail alt or removal reason;
// lifting that removal while an ordinary community removal stays active serves
// the earlier row's removal reason and the author's text again. Not parallel:
// the image proxy configuration is process-wide.
func TestContentRemovalRead_WithheldSubjectStripsEveryRow(t *testing.T) {
	blobs.ResetImageURLConfigForTesting()
	t.Cleanup(blobs.ResetImageURLConfigForTesting)
	blobs.SetImageURLConfig(blobs.ImageURLConfig{ProxyEnabled: true, ProxyBaseURL: "https://img.example.test"})

	r := newContentRemovalReadFixture(t)
	const (
		alt            = "A front door with a house number"
		ordinaryReason = "Posting spam links"
	)
	for _, tc := range []struct {
		name string
		// comment is a comment subject under another user's thread; else an
		// image post subject.
		comment bool
		// withhold applies the withheld removal over the ordinary community
		// spam removal and returns the withheld contentRemoved row's code and
		// detail and the function that lifts only the withheld removal.
		withhold func(t *testing.T, subject moderation.StrongRef, rootURI string) (code, detail string, lift func(t *testing.T))
	}{
		{
			name: "post, community doxing",
			withhold: func(t *testing.T, subject moderation.StrongRef, _ string) (string, string, func(t *testing.T)) {
				seedVisibilityAdmission(t, r.db, r.communityDID, subject.URI, posts.AdmissionStatusRemoved, "", "doxing")
				// A post has one admission in its community: the doxing removal
				// ends when the community recodes its removal as spam.
				return "doxing", r.removalDetail("community", "doxing", "Shared a home address"), func(t *testing.T) {
					seedVisibilityAdmission(t, r.db, r.communityDID, subject.URI, posts.AdmissionStatusRemoved, "", "spam")
				}
			},
		},
		{
			name:    "comment, community illegal-content",
			comment: true,
			withhold: func(t *testing.T, subject moderation.StrongRef, rootURI string) (string, string, func(t *testing.T)) {
				var standing string
				require.NoError(t, r.db.QueryRowContext(t.Context(), `SELECT active_action_id FROM moderation_decisions
					WHERE authority_did = $1 AND scope_kind = 'community' AND subject_uri = $2 AND kind = 'removal' AND active`,
					r.communityDID, subject.URI).Scan(&standing))
				recordKey, _ := r.seedCommentRemovalRecord(t, subject, rootURI, "illegal-content", "Illegal material")
				return "illegal-content", r.removalDetail("community", "illegal-content", "Illegal material"), func(t *testing.T) {
					r.withdrawCommentRemovalRecord(t, subject.URI, recordKey, standing)
				}
			},
		},
		{
			name: "post, instance illegal content",
			withhold: func(t *testing.T, subject moderation.StrongRef, _ string) (string, string, func(t *testing.T)) {
				actionID := seedPostInstanceRemoval(t, r.db, fixtures.InstanceDID(), subject.URI, "social.coves.moderation.defs#reasonIllegalContent")
				return "illegal-content", r.removalDetail("instance", "illegal-content", "Illegal material"), func(t *testing.T) {
					r.liftInstanceRemoval(t, actionID)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authorDID := r.recipient(t, "withheldauthor")
			otherDID := r.recipient(t, "withheldother")
			wantThumbnail := "https://img.example.test/img/content_preview/plain/" + authorDID + "/" + outcomeNotificationImageCID

			// The subject, an earlier contentLabeled row and a reply row about
			// it for the author, and a row naming it as the record for
			// another user.
			var subject moderation.StrongRef
			var rootURI any
			var threadURI, text string
			if tc.comment {
				text = "Withheld comment text"
				thread := r.postTitled(t, otherDID, "Thread under the withheld comment", posts.AdmissionStatusAccepted, false)
				subject = r.commentSaying(t, authorDID, thread, text)
				threadURI, rootURI = thread.URI, thread.URI
				reply := r.commentSaying(t, otherDID, thread, "A reply to the withheld comment")
				r.notifyReply(t, authorDID, otherDID, notifications.ReasonCommentReply, reply, subject.URI, thread.URI)
				r.notifyReply(t, otherDID, authorDID, notifications.ReasonPostReply, subject, thread.URI, thread.URI)
			} else {
				text = "Withheld post title"
				subject = r.imagePostTitled(t, authorDID, text, alt)
				reply := r.commentSaying(t, otherDID, subject, "A reply to the withheld post")
				r.notifyReply(t, authorDID, otherDID, notifications.ReasonPostReply, reply, subject.URI, subject.URI)
				r.notifyReply(t, otherDID, authorDID, notifications.ReasonMention, subject, nil, subject.URI)
			}
			r.notifyLabeled(t, authorDID, subject, rootURI)

			// Before any removal the subject's text, and a post's thumbnail and
			// alt text, are served in every position.
			live := r.requireUnreadAgreement(t, authorDID, 2)
			labeled := viewAbout(t, live, notifications.ReasonContentLabeled, subject.URI)
			assert.Equal(t, text, labeled.Subject.Preview)
			otherLive := r.requireUnreadAgreement(t, otherDID, 1)
			require.Len(t, otherLive, 1)
			require.NotNil(t, otherLive[0].Record)
			if tc.comment {
				assert.Equal(t, text, viewAbout(t, live, notifications.ReasonCommentReply, subject.URI).Subject.Preview)
				assert.Equal(t, text, otherLive[0].Record.Excerpt)
			} else {
				assert.Equal(t, wantThumbnail, labeled.Subject.Thumbnail, "fixture: the post's thumbnail is served")
				assert.Equal(t, alt, labeled.Subject.ThumbnailAlt, "fixture: the post's thumbnail alt is served")
				reply := viewAbout(t, live, notifications.ReasonPostReply, subject.URI)
				assert.Equal(t, wantThumbnail, reply.Subject.Thumbnail)
				if assert.NotNil(t, reply.RootPost) {
					assert.Equal(t, text, reply.RootPost.Title)
					assert.Equal(t, wantThumbnail, reply.RootPost.Thumbnail)
					assert.Equal(t, alt, reply.RootPost.ThumbnailAlt)
				}
				assert.Equal(t, wantThumbnail, otherLive[0].Record.Thumbnail)
				assert.Equal(t, alt, otherLive[0].Record.ThumbnailAlt)
			}

			// The ordinary community removal, and its contentRemoved row with a
			// removal reason.
			if tc.comment {
				r.seedCommentRemovalRecord(t, subject, threadURI, "spam", ordinaryReason)
			} else {
				seedVisibilityAdmission(t, r.db, r.communityDID, subject.URI, posts.AdmissionStatusRemoved, "", "spam")
				seedWithdrawalMarker(t, r.db, subject.URI, "communityWithdrawal", "3lremovalrev22")
			}
			r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, subject, rootURI,
				r.removalDetail("community", "spam", ordinaryReason))

			// The withheld removal, and its own contentRemoved row.
			code, detail, lift := tc.withhold(t, subject, threadURI)
			r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, subject, rootURI, detail)

			withheld := r.requireUnreadAgreement(t, authorDID, 4)
			require.Len(t, withheld, 4)
			removalRowCoded(t, withheld, subject.URI, code)
			removalRowCoded(t, withheld, subject.URI, "spam")
			for _, view := range withheld {
				assertNoWithheldText(t, view, subject.URI)
			}
			for _, view := range r.requireUnreadAgreement(t, otherDID, 1) {
				assertNoWithheldText(t, view, subject.URI)
			}

			// Lifting only the withheld removal: the ordinary removal stays,
			// and its row serves its reason and the author's text again.
			lift(t)
			lifted := r.requireUnreadAgreement(t, authorDID, 4)
			ordinary := removalRowCoded(t, lifted, subject.URI, "spam")
			assert.Equal(t, ordinaryReason, ordinary.RemovalReason, "the earlier row's removal reason is served again")
			assert.Equal(t, "removedByModerator", ordinary.Subject.Status)
			assert.Equal(t, text, ordinary.Subject.Preview, "the author's text is served again")
		})
	}
}

// I5: community and instance removals are independent, so a contentRestored
// row reads the subject's current status: still admin-removed with no text
// after the community lifts its removal, community-removed with the title
// after the admins lift theirs, and live with the title once both are lifted.
// A contentRemoved row with both removals active reads admin-removed with no
// text.
func TestContentRemovalRead_RestoreReadsCurrentStatus(t *testing.T) {
	t.Parallel()
	r := newContentRemovalReadFixture(t)
	for _, tc := range []struct {
		name                        string
		liftCommunity, liftInstance bool
		reason                      notifications.Reason
		scope                       string
		wantStatus, wantPreview     string
	}{
		{"A: community lifted, instance active", true, false, notifications.ReasonContentRestored, "community", "removedByServerAdmin", ""},
		{"B: instance lifted, community active", false, true, notifications.ReasonContentRestored, "instance", "removedByModerator", "Restored post"},
		{"C: both lifted", true, true, notifications.ReasonContentRestored, "community", "", "Restored post"},
		{"D: both active", false, false, notifications.ReasonContentRemoved, "community", "removedByServerAdmin", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authorDID := r.recipient(t, "restoreauthor")
			post := r.postTitled(t, authorDID, "Restored post", posts.AdmissionStatusRemoved, true)
			instanceAction := seedPostInstanceRemoval(t, r.db, fixtures.InstanceDID(), post.URI, "social.coves.moderation.defs#reasonSpam")
			if tc.liftCommunity {
				seedVisibilityAdmission(t, r.db, r.communityDID, post.URI, posts.AdmissionStatusAccepted, "", "")
			}
			if tc.liftInstance {
				r.liftInstanceRemoval(t, instanceAction)
			}
			r.notifyRemoval(t, authorDID, tc.reason, post, nil,
				r.removalDetail(tc.scope, "spam", "Restored on review"))

			view := viewAbout(t, r.requireUnreadAgreement(t, authorDID, 1), tc.reason, post.URI)
			assert.Equal(t, tc.wantStatus, view.Subject.Status)
			assert.Equal(t, tc.wantPreview, view.Subject.Preview)
		})
	}
}

// I6: the author's own removed comment under a root post with an active
// instance removal: the root reads removedByServerAdmin and the comment
// carries no excerpt, despite the author's exemption.
func TestContentRemovalRead_CommentUnderInstanceRemovedRoot(t *testing.T) {
	t.Parallel()
	r := newContentRemovalReadFixture(t)
	authorDID := r.recipient(t, "removalauthor")
	otherDID := r.recipient(t, "removalother")
	thread := r.postTitled(t, otherDID, "Instance removed thread", posts.AdmissionStatusAccepted, false)
	seedPostInstanceRemoval(t, r.db, fixtures.InstanceDID(), thread.URI, "social.coves.moderation.defs#reasonSpam")
	comment := r.commentSaying(t, authorDID, thread, "Comment under an instance removed root")
	seedCommunityCommentRemoval(t, r.db, r.communityDID, comment.URI)
	r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, comment, thread.URI,
		r.removalDetail("community", "rule-violation", "Off topic"))

	view := viewAbout(t, r.requireUnreadAgreement(t, authorDID, 1), notifications.ReasonContentRemoved, comment.URI)
	if assert.NotNil(t, view.RootPost, "the comment's root post is served") {
		assert.Equal(t, thread.URI, view.RootPost.URI)
		assert.Equal(t, "removedByServerAdmin", view.RootPost.Status)
		assert.Empty(t, view.RootPost.Title)
	}
	assert.Empty(t, view.Subject.Preview, "the comment carries no excerpt under an instance-removed root")
}

// Content under an active doxing or illegal-content removal that its author
// then deleted reads deleted, and its removal row still serves no removal
// reason: the removal stays active under the author's delete, so the subject
// stays withheld.
func TestContentRemovalRead_AuthorDeleteKeepsWithheldReason(t *testing.T) {
	t.Parallel()
	r := newContentRemovalReadFixture(t)
	for _, tc := range []struct {
		name     string
		withhold func(t *testing.T, subject moderation.StrongRef) (detail string)
	}{
		{
			name: "community doxing",
			withhold: func(t *testing.T, subject moderation.StrongRef) string {
				seedVisibilityAdmission(t, r.db, r.communityDID, subject.URI, posts.AdmissionStatusRemoved, "", "doxing")
				return r.removalDetail("community", "doxing", "Shared a home address at 12 Example Street")
			},
		},
		{
			name: "instance illegal content",
			withhold: func(t *testing.T, subject moderation.StrongRef) string {
				seedPostInstanceRemoval(t, r.db, fixtures.InstanceDID(), subject.URI, "social.coves.moderation.defs#reasonIllegalContent")
				return r.removalDetail("instance", "illegal-content", "Illegal material")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authorDID := r.recipient(t, "withhelddeleteauthor")
			post := r.postTitled(t, authorDID, "Withheld then deleted post", posts.AdmissionStatusAccepted, false)
			detail := tc.withhold(t, post)
			r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, post, nil, detail)
			r.deletePost(t, post.URI)

			view := viewAbout(t, r.requireUnreadAgreement(t, authorDID, 1), notifications.ReasonContentRemoved, post.URI)
			assert.Equal(t, "deleted", view.Subject.Status, "the author's delete wins over the removal")
			assert.Empty(t, view.Subject.Preview)
			assert.Empty(t, view.RemovalReason, "a withheld removal's reason is not served after the author's delete")
		})
	}
}

// A removal row whose stored community has no communities row lists without
// error, serves no community, and still serves its scope, code and reason.
func TestContentRemovalRead_UnindexedCommunityServesNone(t *testing.T) {
	t.Parallel()
	r := newContentRemovalReadFixture(t)
	authorDID := r.recipient(t, "removalauthor")
	post := r.postTitled(t, authorDID, "Removed in an unindexed community", posts.AdmissionStatusRemoved, true)
	r.notifyRemoval(t, authorDID, notifications.ReasonContentRemoved, post, nil,
		`{"communityDid":"did:plc:removalunindexedcommunity`+testkit.UniqueID(t)+`","removalScope":"community","removalCode":"off-topic","removalReason":"Wrong community","moderatorDid":"`+r.moderatorDID+`"}`)

	view := viewAbout(t, r.requireUnreadAgreement(t, authorDID, 1), notifications.ReasonContentRemoved, post.URI)
	assert.Nil(t, view.Community, "no community is served")
	assert.Equal(t, "community", view.RemovalScope)
	assert.Equal(t, "off-topic", view.RemovalCode)
	assert.Equal(t, "Wrong community", view.RemovalReason)
}
