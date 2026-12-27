//go:build integration

package postgres_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"Coves/internal/db/migrations"
	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	communityContentLabelRecordsMigration = "118_community_content_label_records.sql"
	communityBanActionsMigration          = "090_community_ban_actions.sql"
)

// migrationUpSQL is the -- +goose Up section of an embedded migration.
func migrationUpSQL(t *testing.T, name string) string {
	t.Helper()
	source, err := migrations.FS.ReadFile(name)
	require.NoError(t, err)
	up, _, found := strings.Cut(string(source), "-- +goose Down")
	require.True(t, found, "%s has a Down section", name)
	return up
}

// actorPresentDefinition reads the moderation_action_actor_present CHECK as
// Postgres stores it.
func actorPresentDefinition(ctx context.Context, t *testing.T, queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
},
) string {
	t.Helper()
	var definition string
	require.NoError(t, queryer.QueryRowContext(ctx, `
		SELECT pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conrelid = 'moderation_actions'::regclass AND conname = 'moderation_action_actor_present'`).Scan(&definition))
	return definition
}

func communityContentLabelRecordsExists(t *testing.T, db *sql.DB) bool {
	t.Helper()
	var exists bool
	require.NoError(t, db.QueryRow(`SELECT to_regclass('community_content_label_records') IS NOT NULL`).Scan(&exists))
	return exists
}

const migration118LabelActionSubject = "at://did:plc:migration118author/social.coves.community.comment/3lsubject"

// insertMigration118LabelAction logs an inherited community label of the
// subject by actorDID ("" for an actorless one indexed from the repo).
func insertMigration118LabelAction(ctx context.Context, t *testing.T, db *sql.DB, id, actorDID string) {
	t.Helper()
	_, err := db.ExecContext(ctx, `INSERT INTO moderation_actions
		(id, actor_did, authority_did, scope_kind, scope_community_did, subject_uri, subject_collection,
		 action, label_value, origin, created_at)
		VALUES ($1, $2, 'did:plc:migration118community', 'community', 'did:plc:migration118community',
		        $3, 'social.coves.community.comment', 'label', 'nsfw', 'inherited', NOW())`,
		id, actorDID, migration118LabelActionSubject)
	require.NoError(t, err)
}

// Rolling back 118 drops the only (repository DID, rkey) to subject mapping a
// contentLabel delete commit is resolved through, and restores the 090 actor
// check, which cannot hold an actorless community label. So its Down refuses
// while any record or such action exists and leaves both in place. With
// neither it restores 090's constraint exactly and drops the table.
func TestMigration118DownRefusesWhileContentLabelsExist(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name        string
		recordState string // "" stores only an actorless label action
		refusal     string
	}{
		{
			name: "a held record", recordState: "held",
			refusal: "community_content_label_records holds content label records",
		},
		{
			name: "an applied record", recordState: "applied",
			refusal: "community_content_label_records holds content label records",
		},
		{
			name:    "an actorless community label with no record",
			refusal: "moderation_actions holds actorless community label actions",
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			db := testkit.DB(t)
			testkit.MigrateDownTo(t, db, 118)

			var applyActionID any
			if row.recordState == "" || row.recordState == "applied" {
				insertMigration118LabelAction(ctx, t, db, "migration118-label", "")
			}
			if row.recordState == "applied" {
				applyActionID = "migration118-label"
			}
			if row.recordState != "" {
				_, err := db.ExecContext(ctx, `INSERT INTO community_content_label_records
					(repository_did, record_key, record_cid, subject_uri, subject_cid, subject_collection,
					 value, record_created_at, state, apply_action_id)
					VALUES ('did:plc:migration118community', '3lmark', 'bafyreimigration118record', $1,
					        'bafyreimigration118subject', 'social.coves.community.comment', 'nsfw', NOW(), $2, $3)`,
					migration118LabelActionSubject, row.recordState, applyActionID)
				require.NoError(t, err)
			}
			before := actorPresentDefinition(ctx, t, db)

			transaction, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			_, downErr := transaction.ExecContext(ctx, migrationDownSQL(t, communityContentLabelRecordsMigration))
			require.NoError(t, transaction.Rollback())

			var pqErr *pq.Error
			require.ErrorAs(t, downErr, &pqErr, "118's Down must refuse while %s exists", row.name)
			assert.Contains(t, pqErr.Message, row.refusal, "the refusal names what blocks the rollback")
			assert.True(t, communityContentLabelRecordsExists(t, db), "the table survives the refused Down")
			assert.Equal(t, before, actorPresentDefinition(ctx, t, db), "the actor check survives the refused Down")
		})
	}

	t.Run("a community label with an actor and no record", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		db := testkit.DB(t)
		testkit.MigrateDownTo(t, db, 118)
		insertMigration118LabelAction(ctx, t, db, "migration118-acted-label", "did:plc:migration118moderator")

		require.EqualValues(t, 118, testkit.MigrateDownOne(t, db, 118), "118's Down runs with no record or actorless label")
		assert.False(t, communityContentLabelRecordsExists(t, db), "118's Down drops the empty table")
		restored := actorPresentDefinition(ctx, t, db)
		assert.NotContains(t, restored, "label", "the restored actor check accepts no actorless label")

		// 090's Up applied to the rolled-back schema is the reference: the
		// restored constraint must be exactly the one 090 adds.
		reference, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = reference.Rollback() }()
		_, err = reference.ExecContext(ctx, migrationUpSQL(t, communityBanActionsMigration))
		require.NoError(t, err)
		assert.Equal(t, actorPresentDefinition(ctx, t, reference), restored, "118's Down restores 090's actor check")
		require.NoError(t, reference.Rollback())

		testkit.MigrateUp(t, db)
		assert.True(t, communityContentLabelRecordsExists(t, db), "re-applying restores the table")
	})
}

// 118's Down checks moderation_actions and then alters it. Taking a weaker
// lock for the check and upgrading at the ALTER deadlocks against a consumer
// that read moderation_actions and then writes it: the Down, holding SHARE,
// waits for the reader's ACCESS SHARE, while the reader's ROW EXCLUSIVE waits
// for the Down's SHARE. Locking ACCESS EXCLUSIVE up front makes the Down wait
// behind the reader, which finishes, and then the Down runs.
func TestMigration118DownDoesNotDeadlockAReaderThatThenWrites(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := testkit.DB(t)
	testkit.MigrateDownTo(t, db, 118)

	reader, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Rollback() })
	var readerPID int
	require.NoError(t, reader.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&readerPID))
	_, err = reader.ExecContext(ctx, `SELECT 1 FROM moderation_actions LIMIT 1`)
	require.NoError(t, err)

	down, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = down.Rollback() })
	downDone := make(chan error, 1)
	go func() {
		_, err := down.ExecContext(ctx, migrationDownSQL(t, communityContentLabelRecordsMigration))
		downDone <- err
	}()

	testkit.WaitFor(t, 10*time.Second, func() (bool, error) {
		if len(downDone) > 0 {
			t.Fatalf("118's Down finished while a reader held moderation_actions: err %v", <-downDone)
		}
		var blocked bool
		err := db.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND $1 = ANY (pg_blocking_pids(pid)))`,
			readerPID).Scan(&blocked)
		return blocked, err
	}, testkit.WithDescription("118's Down waiting behind the reader"))

	// The lock an INSERT into moderation_actions takes.
	_, writeErr := reader.ExecContext(ctx, `LOCK TABLE moderation_actions IN ROW EXCLUSIVE MODE`)
	require.NoError(t, writeErr, "the reader's write must not deadlock against 118's Down")
	require.NoError(t, reader.Commit())

	select {
	case err := <-downDone:
		require.NoError(t, err, "118's Down must run once the reader commits")
	case <-ctx.Done():
		t.Fatal("118's Down did not finish after the reader committed")
	}
}
