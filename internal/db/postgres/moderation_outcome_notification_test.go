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

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	outcomeNotificationInstanceDID = "did:web:outcome-notifications.test"
	outcomeNotificationImageCID    = "bafkreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku"
)

// B1 acceptance: an automatic nsfw label on a native author's post, through
// the real moderation store, reaches the author as one contentLabeled
// notification served by the real list service and counted unread. Not
// parallel: the image proxy configuration is process-wide.
func TestModerationOutcomeNotification_AutomaticLabelNotifiesTheAuthor(t *testing.T) {
	blobs.ResetImageURLConfigForTesting()
	t.Cleanup(blobs.ResetImageURLConfigForTesting)
	blobs.SetImageURLConfig(blobs.ImageURLConfig{ProxyEnabled: true, ProxyBaseURL: "https://img.example.test"})

	db := testkit.DB(t)
	id := testkit.UniqueID(t)
	authorDID := "did:plc:labelnotify" + id
	createTestUser(t, db, "labelnotify"+id+".test", authorDID)
	communityDID := visibilityCommunity(t, db, "lbl"+id)
	rkey := "3lbl" + id
	postURI := seedVisibilityPostWithEmbedJSON(t, db, communityDID, authorDID, rkey, "Tide pools",
		`{"$type":"social.coves.embed.images","images":[{"image":{"$type":"blob","ref":{"$link":"`+outcomeNotificationImageCID+`"},"mimeType":"image/jpeg","size":123},"alt":"Anemone"}]}`,
		time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC))
	_, err := db.ExecContext(t.Context(), `UPDATE posts SET content_labels = '{"values":[{"val":"spoiler"}]}'::jsonb WHERE uri = $1`, postURI)
	require.NoError(t, err)
	seedVisibilityAdmission(t, db, communityDID, postURI, posts.AdmissionStatusAccepted, "", "")
	postCID := "bafypostv2" + rkey

	key, err := atcrypto.GeneratePrivateKeyK256()
	require.NoError(t, err)
	service := NewIndexedModerationServiceForTest(db, NewModerationRepository(db, fixtures.ModerationOutcomeGates(t)), moderation.Config{
		InstanceDID: outcomeNotificationInstanceDID, IdempotencyRetention: 24 * time.Hour, MaxLiveIdempotencyKeys: 1000,
		LabelSigningKey: key, CursorSecret: "outcome-notification-cursor-secret",
	})
	result, err := service.AutoLabelContent(t.Context(), moderation.AutoLabelRequest{
		Subject:  moderation.StrongRef{URI: postURI, CID: postCID},
		ResultID: 9001, ModelID: "@cf/cloudflare/clef", PolicyVersion: "v1",
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, moderation.OutcomeApplied, result.Outcome, "fixture: the automatic label applies")

	repo, ok := NewNotificationRepository(db).(notifications.ReadRepository)
	require.True(t, ok, "the notification repository serves reads")
	list := notifications.NewListService(repo, NewUserRepository(db), NewPostRepository(db), NewCommentRepository(db))
	output, err := list.ListNotifications(t.Context(), authorDID, "", 50)
	require.NoError(t, err)
	require.Len(t, output.Notifications, 1, "the author is notified of the automatic label once")
	notification := output.Notifications[0]
	assert.Equal(t, notifications.Reason("contentLabeled"), notification.Reason)
	assert.False(t, notification.IsRead)
	assert.Nil(t, notification.Author, "an automatic label has no acting author")
	assert.Nil(t, notification.Record, "an automatic label has no producing record")
	assert.Nil(t, notification.RootPost, "a post subject has no root post")
	assert.Empty(t, notification.AppealOutcome)
	if assert.NotNil(t, notification.Subject, "the labelled post is the subject") {
		assert.Equal(t, postURI, notification.Subject.URI)
		assert.Equal(t, postCID, notification.Subject.CID)
		assert.Equal(t, &posts.SelfLabels{Values: []posts.SelfLabel{{Val: "spoiler"}}}, notification.Subject.Labels)
		assert.Equal(t, "https://img.example.test/img/content_preview/plain/"+authorDID+"/"+outcomeNotificationImageCID,
			notification.Subject.Thumbnail)
	}

	unread, err := notifications.NewService(repo).CountUnread(t.Context(), authorDID)
	require.NoError(t, err)
	assert.Equal(t, 1, unread)
}
