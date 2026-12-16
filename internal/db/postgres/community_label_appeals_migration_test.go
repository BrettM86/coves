//go:build integration

package postgres_test

import (
	"context"
	"database/sql"
	"testing"

	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Migration 119 lets an appeal name the community whose mark it contests
// (admin_reports.community_did; NULL is an instance appeal) and keys both
// appeal uniqueness rules of 104 by that authority: one undecided appeal per
// (subject, authority), and one appeal per (subject, CID, authority) ever.

const (
	communityLabelAppealsMigration = "119_community_label_appeals.sql"

	migration119Subject   = "at://did:plc:migration119author/social.coves.community.comment/3lappealed"
	migration119Community = "did:plc:migration119community"
	migration119CID       = "bafyreimigration119subjectfirst"
	migration119EditedCID = "bafyreimigration119subjectedited"
	migration119Action    = "migration119-label"
)

// migration119Appeal is one appeal row: its authority ("" is the instance),
// the appealed CID and its status.
type migration119Appeal struct {
	communityDID string
	cid          string
	status       string
}

// insertMigration119LabelAction logs the label action the appeals contest.
func insertMigration119LabelAction(ctx context.Context, t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.ExecContext(ctx, `INSERT INTO moderation_actions
		(id, actor_did, authority_did, scope_kind, scope_community_did, subject_uri, subject_collection,
		 action, label_value, origin, created_at)
		VALUES ($1, 'did:plc:migration119moderator', $2, 'community', $2,
		        $3, 'social.coves.community.comment', 'label', 'nsfw', 'local', NOW())`,
		migration119Action, migration119Community, migration119Subject)
	require.NoError(t, err)
}

// insertMigration119Appeal stores one appeal row of migration119Subject and
// returns Postgres's answer.
func insertMigration119Appeal(ctx context.Context, db *sql.DB, appeal migration119Appeal) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO admin_reports
			(reporter_did, target_uri, target_type, reason, status, subject_cid, appealed_action_id, community_did,
			 appeal_outcome)
		VALUES ('did:plc:migration119author', $1, 'comment', 'appeal', $2, $3, $4, NULLIF($5, ''),
		        CASE WHEN $2 = 'resolved' THEN 'denied' END)`,
		migration119Subject, appeal.status, appeal.cid, migration119Action, appeal.communityDID)
	return err
}

func adminReportsHasCommunityDID(t *testing.T, db *sql.DB) bool {
	t.Helper()
	var exists bool
	require.NoError(t, db.QueryRow(`
		SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_name = 'admin_reports' AND column_name = 'community_did')`).Scan(&exists))
	return exists
}

// appealIndexDefinitions is the stored definition of 104's two appeal
// indexes, by name.
func appealIndexDefinitions(ctx context.Context, t *testing.T, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
},
) map[string]string {
	t.Helper()
	rows, err := queryer.QueryContext(ctx, `
		SELECT indexname, indexdef FROM pg_indexes
		WHERE tablename = 'admin_reports'
		  AND indexname IN ('admin_reports_open_appeal_per_subject', 'admin_reports_appeal_per_version')`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	definitions := map[string]string{}
	for rows.Next() {
		var name, definition string
		require.NoError(t, rows.Scan(&name, &definition))
		definitions[name] = definition
	}
	require.NoError(t, rows.Err())
	return definitions
}

// B3: instance and community appeals of one subject are independent; within
// one authority one appeal is undecided at a time and a version is appealed
// once.
func TestMigration119AppealUniquenessIsPerAuthority(t *testing.T) {
	t.Parallel()
	instance := func(cid, status string) migration119Appeal { return migration119Appeal{cid: cid, status: status} }
	community := func(cid, status string) migration119Appeal {
		return migration119Appeal{communityDID: migration119Community, cid: cid, status: status}
	}
	for _, row := range []struct {
		name           string
		first, second  migration119Appeal
		wantConstraint string // "" accepts the second appeal
	}{
		{
			name:  "instance appeal then community appeal",
			first: instance(migration119CID, "open"), second: community(migration119CID, "open"),
		},
		{
			name:  "community appeal then instance appeal",
			first: community(migration119CID, "open"), second: instance(migration119CID, "open"),
		},
		{
			name:  "second open instance appeal",
			first: instance(migration119CID, "open"), second: instance(migration119EditedCID, "open"),
			wantConstraint: "admin_reports_open_appeal_per_subject",
		},
		{
			name:  "second open community appeal",
			first: community(migration119CID, "reviewing"), second: community(migration119EditedCID, "open"),
			wantConstraint: "admin_reports_open_appeal_per_subject",
		},
		{
			name:  "instance appeal of a resolved instance appeal's version",
			first: instance(migration119CID, "resolved"), second: instance(migration119CID, "open"),
			wantConstraint: "admin_reports_appeal_per_version",
		},
		{
			name:  "community appeal of a resolved community appeal's version",
			first: community(migration119CID, "resolved"), second: community(migration119CID, "open"),
			wantConstraint: "admin_reports_appeal_per_version",
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			db := testkit.DB(t)
			insertMigration119LabelAction(ctx, t, db)
			require.NoError(t, insertMigration119Appeal(ctx, db, row.first), "the first appeal is stored")

			err := insertMigration119Appeal(ctx, db, row.second)

			if row.wantConstraint == "" {
				require.NoError(t, err, "an appeal of the other authority is accepted")
				assert.Equal(t, 2, appealRows(t, db, migration119Subject))
				return
			}
			var pqErr *pq.Error
			require.ErrorAs(t, err, &pqErr, "the second appeal is refused by Postgres")
			assert.Equal(t, "23505", string(pqErr.Code), "a unique violation, got %s: %s", pqErr.Code, pqErr.Message)
			assert.Equal(t, row.wantConstraint, pqErr.Constraint)
			assert.Equal(t, 1, appealRows(t, db, migration119Subject))
		})
	}

	t.Run("a report that is not an appeal names no community", func(t *testing.T) {
		t.Parallel()
		db := testkit.DB(t)
		_, err := db.ExecContext(context.Background(), `
			INSERT INTO admin_reports (reporter_did, target_uri, target_type, reason, status, community_did)
			VALUES ('did:plc:migration119reporter', $1, 'comment', 'spam', 'open', $2)`,
			migration119Subject, migration119Community)
		var pqErr *pq.Error
		require.ErrorAs(t, err, &pqErr, "the insert is refused by Postgres")
		assert.Equal(t, "23514", string(pqErr.Code), "a check violation, got %s: %s", pqErr.Code, pqErr.Message)
	})
}

// B3: rolling 119 back would merge community appeals into the instance's
// uniqueness rules and lose their authority, so its Down refuses while one
// exists. With none it restores 104's indexes exactly and drops the column,
// keeping instance appeals.
func TestMigration119DownRefusesWhileCommunityAppealsExist(t *testing.T) {
	t.Parallel()

	t.Run("a community appeal blocks the rollback", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		db := testkit.DB(t)
		insertMigration119LabelAction(ctx, t, db)
		require.NoError(t, insertMigration119Appeal(ctx, db, migration119Appeal{
			communityDID: migration119Community, cid: migration119CID, status: "resolved",
		}))
		before := appealIndexDefinitions(ctx, t, db)

		transaction, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		_, downErr := transaction.ExecContext(ctx, migrationDownSQL(t, communityLabelAppealsMigration))
		require.NoError(t, transaction.Rollback())

		var pqErr *pq.Error
		require.ErrorAs(t, downErr, &pqErr, "119's Down must refuse while a community appeal exists")
		assert.Equal(t, "P0001", string(pqErr.Code), "the Down raises, got %s: %s", pqErr.Code, pqErr.Message)
		assert.True(t, adminReportsHasCommunityDID(t, db), "the column survives the refused Down")
		assert.Equal(t, before, appealIndexDefinitions(ctx, t, db), "the indexes survive the refused Down")
		assert.Equal(t, 1, appealRows(t, db, migration119Subject), "the community appeal survives the refused Down")
	})

	t.Run("with only instance appeals the rollback restores 104", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		db := testkit.DB(t)
		insertMigration119LabelAction(ctx, t, db)
		require.NoError(t, insertMigration119Appeal(ctx, db, migration119Appeal{cid: migration119CID, status: "open"}))

		require.EqualValues(t, 125, testkit.MigrateDownOne(t, db, 125), "125 (community bridged stats) must be rolled back first")

		require.EqualValues(t, 124, testkit.MigrateDownOne(t, db, 124), "124 (users search indexes) must be rolled back first")

		require.EqualValues(t, 123, testkit.MigrateDownOne(t, db, 123), "123 (comments search_vector index) must be rolled back first")

		require.EqualValues(t, 122, testkit.MigrateDownOne(t, db, 122), "122 (comments search_vector) must be rolled back first")

		require.EqualValues(t, 121, testkit.MigrateDownOne(t, db, 121), "121 (communities unhosted_at) must be rolled back first")
		require.EqualValues(t, 120, testkit.MigrateDownOne(t, db, 120), "120 (community hosting records) must be rolled back first")
		require.EqualValues(t, 119, testkit.MigrateDownOne(t, db, 119), "119's Down runs with no community appeal")

		assert.False(t, adminReportsHasCommunityDID(t, db), "119's Down drops the column")
		assert.Equal(t, 1, appealRows(t, db, migration119Subject), "the instance appeal is kept")
		restored := appealIndexDefinitions(ctx, t, db)

		// 104's index statements applied to the rolled-back schema are the
		// reference: the restored indexes must be exactly the ones 104 adds.
		reference, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = reference.Rollback() }()
		for _, statement := range []string{
			`DROP INDEX admin_reports_open_appeal_per_subject`,
			`DROP INDEX admin_reports_appeal_per_version`,
			`CREATE UNIQUE INDEX admin_reports_open_appeal_per_subject ON admin_reports (target_uri)
				WHERE reason = 'appeal' AND status IN ('open', 'reviewing')`,
			`CREATE UNIQUE INDEX admin_reports_appeal_per_version ON admin_reports (target_uri, subject_cid)
				WHERE reason = 'appeal'`,
		} {
			_, err := reference.ExecContext(ctx, statement)
			require.NoError(t, err)
		}
		assert.Equal(t, appealIndexDefinitions(ctx, t, reference), restored, "119's Down restores 104's appeal indexes")
		require.NoError(t, reference.Rollback())

		testkit.MigrateUp(t, db)
		assert.True(t, adminReportsHasCommunityDID(t, db), "re-applying restores the column")
	})
}
