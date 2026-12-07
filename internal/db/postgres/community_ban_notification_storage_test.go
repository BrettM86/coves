//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"Coves/internal/core/notifications"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// communityBanned and communityUnbanned notification rows inserted directly
// (migration 116 shapes and the moderation_detail column) and read through the
// real list service and unread count: community, ban reason, ban expiry and
// moderator, blocks, the moderator's erasure and the community's deletion.

// notificationShape is one notifications row's moderation outcome columns;
// nil is SQL NULL.
type notificationShape struct {
	reason        string
	subjectURI    any
	subjectCID    any
	rootPostURI   any
	actorDID      any
	recordURI     any
	eventID       any
	appealOutcome any
	detail        any
}

func insertNotificationShape(ctx context.Context, f *outcomeNotificationFixture, recipientDID string, shape notificationShape) (int64, error) {
	var id int64
	err := f.db.QueryRowContext(ctx, `INSERT INTO notifications
		(recipient_did, reason, subject_uri, subject_cid, root_post_uri, actor_did, record_uri,
		 event_id, appeal_outcome, moderation_detail, sort_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::jsonb, now()) RETURNING id`,
		recipientDID, shape.reason, shape.subjectURI, shape.subjectCID, shape.rootPostURI, shape.actorDID,
		shape.recordURI, shape.eventID, shape.appealOutcome, shape.detail).Scan(&id)
	return id, err
}

// I1: migration 116 accepts the six moderation reasons in their two shapes
// (ban: subject at://<community DID>, no CID, no root; content: CID, root for
// a comment) and rejects every other shape with a check violation.
func TestModerationNotificationShapes(t *testing.T) {
	t.Parallel()
	f := newOutcomeNotificationFixture(t)
	recipientDID := f.author(t, "shape")
	communityDID := "did:plc:shapecommunity" + testkit.UniqueID(t)
	postURI := "at://" + recipientDID + "/social.coves.community.postv2/3lshapepost222"
	commentURI := "at://" + recipientDID + "/social.coves.community.comment/3lshapecmt2222"
	threadURI := "at://did:plc:shapethread/social.coves.community.postv2/3lshapethread2"

	ban := func(reason string) notificationShape {
		return notificationShape{
			reason: reason, subjectURI: "at://" + communityDID, eventID: "ban-event-" + testkit.TID(),
			detail: `{"moderatorDid":"did:plc:shapemoderator","banReason":"Spam links"}`,
		}
	}
	contentPost := func(reason string) notificationShape {
		shape := notificationShape{reason: reason, subjectURI: postURI, subjectCID: "bafyshapepost", eventID: "content-event-" + testkit.TID()}
		if reason == "appealResolved" {
			shape.appealOutcome = "granted"
		}
		return shape
	}
	contentComment := func(reason string) notificationShape {
		shape := contentPost(reason)
		shape.subjectURI, shape.subjectCID, shape.rootPostURI = commentURI, "bafyshapecomment", threadURI
		return shape
	}
	with := func(shape notificationShape, change func(*notificationShape)) notificationShape {
		change(&shape)
		return shape
	}

	type row struct {
		name  string
		shape notificationShape
		valid bool
	}
	var rows []row
	for _, reason := range []string{"communityBanned", "communityUnbanned"} {
		rows = append(rows,
			row{reason + " valid", ban(reason), true},
			row{reason + " with subject_cid", with(ban(reason), func(s *notificationShape) { s.subjectCID = "bafyshapeban" }), false},
			row{reason + " with root_post_uri", with(ban(reason), func(s *notificationShape) { s.rootPostURI = threadURI }), false},
			row{reason + " with actor_did", with(ban(reason), func(s *notificationShape) { s.actorDID = "did:plc:shapemoderator" }), false},
			row{reason + " with record_uri", with(ban(reason), func(s *notificationShape) {
				s.recordURI = "at://did:plc:shapemoderator/social.coves.community.ban/3lshapeban2222"
			}), false},
			row{reason + " without event_id", with(ban(reason), func(s *notificationShape) { s.eventID = nil }), false},
			row{reason + " without subject_uri", with(ban(reason), func(s *notificationShape) { s.subjectURI = nil }), false},
			row{reason + " with a post subject_uri", with(ban(reason), func(s *notificationShape) { s.subjectURI = postURI }), false},
		)
	}
	for _, reason := range []string{"contentLabeled", "appealResolved", "contentRemoved", "contentRestored"} {
		rows = append(rows,
			row{reason + " post valid", contentPost(reason), true},
			row{reason + " comment valid", contentComment(reason), true},
			row{reason + " without subject_cid", with(contentPost(reason), func(s *notificationShape) { s.subjectCID = nil }), false},
			row{reason + " with actor_did", with(contentPost(reason), func(s *notificationShape) { s.actorDID = "did:plc:shapeadmin" }), false},
			row{reason + " with record_uri", with(contentPost(reason), func(s *notificationShape) {
				s.recordURI = "at://did:plc:shapeadmin/social.coves.community.comment/3lshaperec2222"
			}), false},
			row{reason + " without event_id", with(contentPost(reason), func(s *notificationShape) { s.eventID = nil }), false},
		)
		// 107 lets a contentLabeled or appealResolved comment row omit its
		// root; 116 requires the root only for the new content reasons.
		if reason == "contentRemoved" || reason == "contentRestored" {
			rows = append(rows, row{
				reason + " comment without root_post_uri",
				with(contentComment(reason), func(s *notificationShape) { s.rootPostURI = nil }), false,
			})
		}
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			_, err := insertNotificationShape(t.Context(), f, recipientDID, tc.shape)
			if tc.valid {
				require.NoError(t, err, "a valid %s row is stored", tc.shape.reason)
				return
			}
			var pqErr *pq.Error
			require.True(t, errors.As(err, &pqErr), "the invalid row is rejected by the database, got %v", err)
			assert.Equal(t, pqerror.Code("23514"), pqErr.Code, "a check violation rejects the invalid row: %v", err)
		})
	}
}

// banNotificationFixture is a community, a moderator users row and a banned
// recipient over the outcome notification fixture's list service.
type banNotificationFixture struct {
	*outcomeNotificationFixture
	communityDID    string
	communityHandle string
	moderatorDID    string
	moderatorHandle string
	recipientDID    string
}

func newBanNotificationFixture(t *testing.T) *banNotificationFixture {
	t.Helper()
	f := newOutcomeNotificationFixture(t)
	id := testkit.UniqueID(t)
	b := &banNotificationFixture{
		outcomeNotificationFixture: f,
		communityDID:               "did:plc:bancommunity" + id,
		communityHandle:            "bancommunity" + id + ".coves.social",
		moderatorDID:               "did:plc:banmoderator" + id,
		moderatorHandle:            "banmoderator" + id + ".test",
		recipientDID:               "did:plc:banrecipient" + id,
	}
	createTestUser(t, f.db, b.moderatorHandle, b.moderatorDID)
	createTestUser(t, f.db, "banrecipient"+id+".test", b.recipientDID)
	createTestCommunity(t, f.db, b.communityDID, b.communityHandle, b.moderatorDID)
	return b
}

// insert stores one ban outcome row for the recipient with detail (JSON).
func (b *banNotificationFixture) insert(t *testing.T, reason, detail string) int64 {
	t.Helper()
	id, err := insertNotificationShape(t.Context(), b.outcomeNotificationFixture, b.recipientDID, notificationShape{
		reason: reason, subjectURI: "at://" + b.communityDID, eventID: "ban-event-" + testkit.TID(), detail: detail,
	})
	require.NoError(t, err, "fixture: the %s row is stored", reason)
	return id
}

// listedJSON is the recipient's listed notifications as their JSON objects.
func (b *banNotificationFixture) listedJSON(t *testing.T) []map[string]any {
	t.Helper()
	encoded, err := json.Marshal(b.listed(t, b.recipientDID))
	require.NoError(t, err)
	var views []map[string]any
	require.NoError(t, json.Unmarshal(encoded, &views))
	return views
}

func (b *banNotificationFixture) unread(t *testing.T) int {
	t.Helper()
	readRepo, ok := NewNotificationRepository(b.db).(notifications.ReadRepository)
	require.True(t, ok, "the notification repository serves reads")
	count, err := readRepo.CountUnread(t.Context(), b.recipientDID)
	require.NoError(t, err)
	return count
}

// requireOneBanView requires exactly one listed view with reason and community
// and returns it.
func (b *banNotificationFixture) requireOneBanView(t *testing.T, reason string) map[string]any {
	t.Helper()
	views := b.listedJSON(t)
	require.Len(t, views, 1, "the %s row lists", reason)
	view := views[0]
	assert.Equal(t, reason, view["reason"])
	assert.Equal(t, map[string]any{"did": b.communityDID, "handle": b.communityHandle, "name": "Test Community"}, view["community"],
		"the banning community")
	assert.NotContains(t, view, "author", "a ban outcome has no author")
	return view
}

// I2: a communityBanned row lists with its community, ban reason, ban expiry
// and moderator profile and counts as unread; a moderator with no users row
// is omitted; a communityUnbanned row lists with its community.
func TestCommunityBanNotificationRead(t *testing.T) {
	t.Parallel()
	t.Run("ban with moderator", func(t *testing.T) {
		t.Parallel()
		b := newBanNotificationFixture(t)
		b.insert(t, "communityBanned",
			`{"moderatorDid":"`+b.moderatorDID+`","banReason":"Spam links","banExpiresAt":"2027-01-15T00:00:00Z"}`)

		view := b.requireOneBanView(t, "communityBanned")
		assert.Equal(t, "Spam links", view["banReason"])
		assert.Equal(t, "2027-01-15T00:00:00Z", view["banExpiresAt"])
		if moderator, ok := view["moderator"].(map[string]any); assert.True(t, ok, "the moderator profile is served, got %v", view["moderator"]) {
			assert.Equal(t, b.moderatorDID, moderator["did"])
			assert.Equal(t, b.moderatorHandle, moderator["handle"])
		}
		assert.Equal(t, 1, b.unread(t), "the unread count includes the row and agrees with the list")
	})
	t.Run("ban whose moderator has no users row", func(t *testing.T) {
		t.Parallel()
		b := newBanNotificationFixture(t)
		b.insert(t, "communityBanned",
			`{"moderatorDid":"did:plc:banunindexedmoderator","banReason":"Spam links","banExpiresAt":"2027-01-15T00:00:00Z"}`)

		view := b.requireOneBanView(t, "communityBanned")
		assert.Equal(t, "Spam links", view["banReason"])
		assert.Equal(t, "2027-01-15T00:00:00Z", view["banExpiresAt"])
		assert.NotContains(t, view, "moderator", "an unindexed moderator is omitted")
		assert.Equal(t, 1, b.unread(t))
	})
	t.Run("unban", func(t *testing.T) {
		t.Parallel()
		b := newBanNotificationFixture(t)
		b.insert(t, "communityUnbanned", `{"moderatorDid":"`+b.moderatorDID+`"}`)

		view := b.requireOneBanView(t, "communityUnbanned")
		assert.NotContains(t, view, "banReason")
		assert.NotContains(t, view, "banExpiresAt")
		if moderator, ok := view["moderator"].(map[string]any); assert.True(t, ok, "the moderator profile is served, got %v", view["moderator"]) {
			assert.Equal(t, b.moderatorDID, moderator["did"])
		}
		assert.Equal(t, 1, b.unread(t))
	})
}

// I3: a block between the moderator and the recipient, either way, does not
// hide the ban notification: the moderator is not the row's actor.
func TestCommunityBanNotificationIgnoresBlocks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		moderatorBlocks bool
	}{
		{"moderator blocks recipient", true},
		{"recipient blocks moderator", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newBanNotificationFixture(t)
			b.insert(t, "communityBanned",
				`{"moderatorDid":"`+b.moderatorDID+`","banReason":"Spam links","banExpiresAt":"2027-01-15T00:00:00Z"}`)
			blocker, blocked := b.recipientDID, b.moderatorDID
			if tc.moderatorBlocks {
				blocker, blocked = b.moderatorDID, b.recipientDID
			}
			_, err := b.db.ExecContext(t.Context(), `INSERT INTO user_blocks (blocker_did, blocked_did, record_uri, record_cid)
				VALUES ($1, $2, $3, 'bafybanblock')`, blocker, blocked, "at://"+blocker+"/social.coves.actor.block/"+testkit.TID())
			require.NoError(t, err)

			b.requireOneBanView(t, "communityBanned")
			assert.Equal(t, 1, b.unread(t))
		})
	}
}

// I4: erasing the moderator keeps the recipient's ban notification, strips
// moderatorDid from its stored detail and keeps the reason and expiry; another
// recipient's ban row naming a different moderator is untouched.
func TestCommunityBanNotificationModeratorErasure(t *testing.T) {
	t.Parallel()
	b := newBanNotificationFixture(t)
	id := b.insert(t, "communityBanned",
		`{"moderatorDid":"`+b.moderatorDID+`","banReason":"Spam links","banExpiresAt":"2027-01-15T00:00:00Z"}`)
	unique := testkit.UniqueID(t)
	otherRecipientDID := "did:plc:banotherrecipient" + unique
	createTestUser(t, b.db, "banotherrecipient"+unique+".test", otherRecipientDID)
	otherDetail := `{"moderatorDid":"did:plc:banothermoderator` + unique + `","banReason":"Harassment"}`
	otherID, err := insertNotificationShape(t.Context(), b.outcomeNotificationFixture, otherRecipientDID, notificationShape{
		reason: "communityBanned", subjectURI: "at://" + b.communityDID, eventID: "ban-event-" + testkit.TID(), detail: otherDetail,
	})
	require.NoError(t, err, "fixture: the other moderator's ban row is stored")

	require.NoError(t, NewUserRepository(b.db).Delete(t.Context(), b.moderatorDID))

	var storedOtherDetail string
	require.NoError(t, b.db.QueryRowContext(t.Context(),
		`SELECT moderation_detail::text FROM notifications WHERE id = $1`, otherID).Scan(&storedOtherDetail))
	assert.JSONEq(t, otherDetail, storedOtherDetail, "a row naming another moderator keeps its detail")

	var detail string
	require.NoError(t, b.db.QueryRowContext(t.Context(),
		`SELECT moderation_detail::text FROM notifications WHERE id = $1`, id).Scan(&detail),
		"the recipient's row remains after the moderator's erasure")
	assert.JSONEq(t, `{"banReason":"Spam links","banExpiresAt":"2027-01-15T00:00:00Z"}`, detail,
		"the erased moderator's DID is stripped; reason and expiry stay")

	view := b.requireOneBanView(t, "communityBanned")
	assert.Equal(t, "Spam links", view["banReason"])
	assert.Equal(t, "2027-01-15T00:00:00Z", view["banExpiresAt"])
	assert.NotContains(t, view, "moderator", "the erased moderator is not served")
}

// I5: a ban notification whose community is deleted reads hidden from the
// list and the unread count, and the hidden-reference sweep removes it once
// it is older than the window.
func TestCommunityBanNotificationCommunityDeleted(t *testing.T) {
	t.Parallel()
	b := newBanNotificationFixture(t)
	id := b.insert(t, "communityBanned",
		`{"moderatorDid":"`+b.moderatorDID+`","banReason":"Spam links","banExpiresAt":"2027-01-15T00:00:00Z"}`)
	b.requireOneBanView(t, "communityBanned")

	require.NoError(t, NewCommunityRepository(b.db, credentialciphertest.Fixed()).Delete(t.Context(), b.communityDID))

	assert.Empty(t, b.listed(t, b.recipientDID), "the row of a deleted community does not list")
	assert.Zero(t, b.unread(t), "the row of a deleted community is not counted")

	_, err := b.db.ExecContext(t.Context(),
		`UPDATE notifications SET sort_at = now() - make_interval(days => 8) WHERE id = $1`, id)
	require.NoError(t, err)
	_, err = retentionSweeper(t, b.db).SweepHiddenReferenceNotifications(t.Context())
	require.NoError(t, err)
	assert.Zero(t, b.count(t, `SELECT count(*) FROM notifications WHERE id = $1`, id),
		"the hidden-reference sweep deletes the row 8 days on")
}
