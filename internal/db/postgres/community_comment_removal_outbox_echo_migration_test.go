//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/moderation"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const communityCommentRemovalCreatedAtMigrationVersion = 117

// Migration 117 classifies a community comment removal indexed before it as
// the outbox's echo when the instance's outbox row for the subject owns the
// row's record CID, the predicate RecordRemoval applies at index time. The
// outbox's later delete of its record then writes no community
// contentRestored, even after the outbox has cleared its ownership around the
// undo. A removal record the outbox does not own stays not an echo, and its
// fresh delete notifies the author.
func TestMigration117ClassifiesIndexedOutboxEchoes(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name            string
		ownedRemovalCID string
		wantEcho        bool
		wantRestored    int
	}{
		{name: "the outbox owns the removal record", ownedRemovalCID: "bafyreiccrreporecord", wantEcho: true, wantRestored: 0},
		{name: "the outbox owns another removal record", ownedRemovalCID: "bafyreiccrrepoother", wantEcho: false, wantRestored: 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			db := testkit.DB(t)
			repo := NewCommunityCommentRemovalRepository(db, fixtures.ModerationOutcomeGates(t))
			thread := seedCCRRepoThread(t, db)
			const recordKey = "ccrrepoecho"
			createRev, deleteRev := testkit.TID(), testkit.TID()
			require.Less(t, createRev, deleteRev)
			_, err := db.ExecContext(ctx, `UPDATE notification_activation SET activated_at = NOW() - INTERVAL '1 day'`)
			require.NoError(t, err)

			// The removal indexed before 117: applied, its createdAt unknown.
			applied, err := repo.RecordRemoval(ctx, ccrRepoRemovalFrom(thread.communityDID, recordKey, createRev))
			require.NoError(t, err)
			require.Equal(t, moderation.CommunityCommentRemovalApplied, applied, "fixture: the removal applies")
			var applyActionID string
			require.NoError(t, db.QueryRowContext(ctx, `
				SELECT apply_action_id FROM community_comment_removals WHERE repository_did = $1 AND record_key = $2`,
				thread.communityDID, recordKey).Scan(&applyActionID))

			for {
				var current int64
				require.NoError(t, db.QueryRow(`SELECT max(version_id) FROM goose_db_version`).Scan(&current))
				if current < communityCommentRemovalCreatedAtMigrationVersion {
					break
				}
				require.Equal(t, current, testkit.MigrateDownOne(t, db, current))
			}
			_, err = db.ExecContext(ctx, `
				INSERT INTO moderation_community_record_writes
				    (community_did, subject_uri, subject_collection, subject_cid, removal_action_id, code,
				     removal_created_at, desired, owned_removal_cid, state)
				VALUES ($1, $2, $3, 'bafyreiccrreposubject', $4, 'spam', NOW(), 'removed', $5, 'completed')`,
				thread.communityDID, ccrRepoSubjectURI, moderation.CommentCollection, applyActionID, row.ownedRemovalCID)
			require.NoError(t, err)

			testkit.MigrateUp(t, db)
			var outboxEcho bool
			var recordCreatedAt sql.NullTime
			require.NoError(t, db.QueryRowContext(ctx, `
				SELECT outbox_echo, record_created_at FROM community_comment_removals
				WHERE repository_did = $1 AND record_key = $2`,
				thread.communityDID, recordKey).Scan(&outboxEcho, &recordCreatedAt))
			assert.Equal(t, row.wantEcho, outboxEcho, "the migrated row's echo classification")
			assert.False(t, recordCreatedAt.Valid, "a row indexed before 117 has no createdAt")

			// The outbox clears its ownership around the undo, before the
			// delete of its record is indexed.
			_, err = db.ExecContext(ctx, `
				UPDATE moderation_community_record_writes SET owned_removal_cid = NULL, desired = 'restored'
				WHERE community_did = $1 AND subject_uri = $2`, thread.communityDID, ccrRepoSubjectURI)
			require.NoError(t, err)

			deleted, err := repo.DeleteRemoval(ctx, thread.communityDID, recordKey, deleteRev, time.Now())
			require.NoError(t, err)
			require.Equal(t, moderation.CommunityCommentRemovalRetracted, deleted, "the fresh delete retracts the removal")
			var restored int
			require.NoError(t, db.QueryRowContext(ctx, `
				SELECT count(*) FROM notifications
				WHERE recipient_did = 'did:plc:ccrrepocommenter' AND reason = 'contentRestored' AND subject_uri = $1`,
				ccrRepoSubjectURI).Scan(&restored))
			assert.Equal(t, row.wantRestored, restored, "community contentRestored rows for the author")
		})
	}
}
