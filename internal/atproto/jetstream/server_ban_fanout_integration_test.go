//go:build integration

package jetstream

import (
	"testing"
	"time"

	"Coves/internal/core/posts"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerBanPostMentions(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"author event", "acceptance before author event"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			db := testkit.DB(t)
			f := newRealRepoFixture(t, db)
			consumer := newRealPostMentionConsumer(db, f, postgres.NewNotificationRepository(db), nil)
			WithPostServerBanAuthority(fixtures.InstanceDID())(consumer)
			repo := postgres.NewPostRepository(db, postgres.WithAccountRestrictionAuthority(fixtures.InstanceDID()))
			handles, recipients := postMentionRecipients(t, db, 1)
			createdAt := activatedCommentNotificationTime(t, db, ctx)
			publish := func() string {
				t.Helper()
				body := postMentionRecord(t, createdAt, handles, recipients)
				body["community"] = accCommunity
				record := f.author.CreateRecord(t, PostV2Collection, body)
				if path == "author event" {
					require.NoError(t, consumer.HandleEvent(ctx, pv2Event(f.author.DID, "create",
						record.RKey, testkit.TID(), record.CID, time.Now().UnixMicro(), body)))
				}
				require.NoError(t, consumer.HandleEvent(ctx, acceptanceEvent(accCommunity,
					record.URI, record.CID, testkit.TID(), time.Now().UnixMicro())))
				return record.URI
			}

			lift := fixtures.ServerBanAuthor(t, db, f.author.DID)
			blocked := publish()
			assert.Empty(t, postMentionRows(t, db, blocked))
			query := posts.GetAuthorPostsRequest{ActorDID: f.author.DID, Limit: 10}
			visible, _, err := repo.GetByAuthor(ctx, query)
			require.NoError(t, err)
			assert.Empty(t, visible)

			lift()
			fresh := publish()
			require.Len(t, postMentionRows(t, db, fresh), 1)
			visible, _, err = repo.GetByAuthor(ctx, query)
			require.NoError(t, err)
			var uris []string
			for _, post := range visible {
				uris = append(uris, post.URI)
			}
			assert.Contains(t, uris, fresh)
		})
	}
}

func TestServerBanCommentCounts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newAccountBanHideFixture(t)
	now := time.Now().UnixMicro()
	require.NoError(t, f.posts.consumer.HandleEvent(ctx, pv2Event(accAuthor, "create", "abhroot0",
		testkit.TID(), abhRootCID(0), now, pv2Record(accCommunity, "thread root", "root body"))))
	require.NoError(t, f.posts.consumer.HandleEvent(ctx, acceptanceEvent(accCommunity,
		abhRootURI(0), abhRootCID(0), testkit.TID(), now)))
	require.NoError(t, f.comments.HandleEvent(ctx, bhCommentEvent(bhOther, "abhsubject0",
		abhSubjectCID(0), testkit.TID(), now, "", abhRootURI(0), abhRootCID(0), abhRootURI(0), abhRootCID(0))))
	const postCount = "SELECT comment_count FROM posts WHERE uri = $1"
	const replyCount = "SELECT reply_count FROM comments WHERE uri = $1"
	require.Equal(t, 1, countRows(t, f.db, postCount, abhRootURI(0)))
	fixtures.ServerBanAuthor(t, f.db, bhAuthor)
	require.NoError(t, f.comments.HandleEvent(ctx, abhCommentEvent(0, testkit.TID(), now, time.Now().UTC().Format(time.RFC3339Nano))))
	require.NoError(t, f.comments.HandleEvent(ctx, bhCommentEvent(bhAuthor, "blockedreply",
		"bafyreireply", testkit.TID(), now, "", abhRootURI(0), abhRootCID(0), abhSubjectURI(0), abhSubjectCID(0))))
	assert.Equal(t, abhHidden, readStoredHideReason(t, f.db, "comments", abhCommentURI(0)))
	assert.Equal(t, abhHidden, readStoredHideReason(t, f.db, "comments", bhCommentURI(bhAuthor, "blockedreply")))
	assert.Equal(t, 1, countRows(t, f.db, postCount, abhRootURI(0)))
	assert.Zero(t, countRows(t, f.db, replyCount, abhSubjectURI(0)))
}
