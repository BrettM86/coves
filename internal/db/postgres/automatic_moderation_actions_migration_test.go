//go:build integration

package postgres

import (
	"testing"

	"Coves/tests/testkit"

	"github.com/lib/pq/pqerror"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAutomaticModerationActionsMigration105: the three attribution columns
// are all set only on an instance's own label action, or all unset, and a
// partial index covers classification_result_id; 105's Down drops them and
// keeps existing actions (I8).
func TestAutomaticModerationActionsMigration105(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	const instanceDID = "did:web:automatic-migration.test"
	const subjectURI = "at://did:plc:automigrationauthor/social.coves.community.post/3lautomigration"
	insert := func(id, action, actorDID string, resultID, modelID, policyVersion any) error {
		_, err := db.ExecContext(t.Context(), `
			INSERT INTO moderation_actions
			    (id, actor_did, authority_did, scope_kind, subject_uri, subject_collection, observed_cid,
			     action, label_value, origin, created_at,
			     classification_result_id, classification_model_id, classification_policy_version)
			VALUES ($1, $2, $3, 'instance', $4, 'social.coves.community.post', 'bafyautomigration',
			        $5, CASE WHEN $5 = 'label' THEN 'nsfw' END, 'local', NOW(), $6, $7, $8)
		`, id, actorDID, instanceDID, subjectURI, action, resultID, modelID, policyVersion)
		return err
	}

	require.NoError(t, insert("automatic-label", "label", instanceDID, 4242, "@cf/cloudflare/clef", "v1"),
		"an instance's own label action with all three set")
	require.NoError(t, insert("plain-admin-label", "label", "did:plc:automigrationadmin", nil, nil, nil),
		"an admin label action with none set")

	for _, row := range []struct {
		name, id, action, actorDID string
		resultID, modelID, policy  any
	}{
		{name: "result only", id: "partial-result", action: "label", actorDID: instanceDID, resultID: 4243},
		{
			name: "model and policy without result", id: "partial-model", action: "label", actorDID: instanceDID,
			modelID: "@cf/cloudflare/clef", policy: "v1",
		},
		{
			name: "all three on a remove action", id: "automatic-remove", action: "remove", actorDID: instanceDID,
			resultID: 4244, modelID: "@cf/cloudflare/clef", policy: "v1",
		},
		{
			name: "all three with an actor other than the authority", id: "automatic-admin", action: "label",
			actorDID: "did:plc:automigrationadmin", resultID: 4245, modelID: "@cf/cloudflare/clef", policy: "v1",
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			err := insert(row.id, row.action, row.actorDID, row.resultID, row.modelID, row.policy)
			require.Error(t, err)
			pqErr := extractPQError(err)
			require.NotNil(t, pqErr, "a constraint violation from Postgres")
			assert.Equal(t, pqerror.Code("23514"), pqErr.Code, "check violation")
			assert.Equal(t, "moderation_action_automatic", pqErr.Constraint)
		})
	}

	indexCount := func() int {
		var count int
		require.NoError(t, db.QueryRowContext(t.Context(), `
			SELECT count(*) FROM pg_indexes
			WHERE tablename = 'moderation_actions' AND indexname = 'moderation_actions_classification_result_idx'
			  AND indexdef LIKE '%(classification_result_id) WHERE (classification_result_id IS NOT NULL)%'
		`).Scan(&count))
		return count
	}
	require.Equal(t, 1, indexCount(), "a partial index backs the per-result automatic action lookup")

	require.EqualValues(t, 125, testkit.MigrateDownOne(t, db, 125), "125 (community bridged stats) must be rolled back first")

	require.EqualValues(t, 124, testkit.MigrateDownOne(t, db, 124), "124 (users search indexes) must be rolled back first")

	require.EqualValues(t, 123, testkit.MigrateDownOne(t, db, 123), "123 (comments search_vector index) must be rolled back first")

	require.EqualValues(t, 122, testkit.MigrateDownOne(t, db, 122), "122 (comments search_vector) must be rolled back first")

	require.EqualValues(t, 121, testkit.MigrateDownOne(t, db, 121), "121 (communities unhosted_at) must be rolled back first")
	require.EqualValues(t, 120, testkit.MigrateDownOne(t, db, 120), "120 (community hosting records) must be rolled back first")
	require.EqualValues(t, 119, testkit.MigrateDownOne(t, db, 119), "119 (community label appeals) must be rolled back first")
	require.EqualValues(t, 118, testkit.MigrateDownOne(t, db, 118), "118 (community content label records) must be rolled back first")
	require.EqualValues(t, 117, testkit.MigrateDownOne(t, db, 117), "117 (comment removal notification facts) must be rolled back first")
	require.EqualValues(t, 116, testkit.MigrateDownOne(t, db, 116), "116 (moderation outcome notifications) must be rolled back first")
	require.EqualValues(t, 115, testkit.MigrateDownOne(t, db, 115), "115 (mobile OAuth codes) must be rolled back first")

	require.EqualValues(t, 114, testkit.MigrateDownOne(t, db, 114), "114 (user verifications) must be rolled back first")
	require.EqualValues(t, 113, testkit.MigrateDownOne(t, db, 113), "113 (signup email tickets) must be rolled back first")
	require.EqualValues(t, 112, testkit.MigrateDownOne(t, db, 112),
		"112 (users first sign-in state) must be rolled back first")
	require.EqualValues(t, 111, testkit.MigrateDownOne(t, db, 111),
		"111 (users coves profile record seen) must be rolled back first")
	require.EqualValues(t, 110, testkit.MigrateDownOne(t, db, 110),
		"110 (signup terms and email budget) must be rolled back first")
	require.EqualValues(t, 109, testkit.MigrateDownOne(t, db, 109), "109 (suggestion blank checks) must be rolled back first")
	require.EqualValues(t, 108, testkit.MigrateDownOne(t, db, 108), "108 (community display-name index) must be rolled back first")
	require.EqualValues(t, 107, testkit.MigrateDownOne(t, db, 107),
		"107 (moderation outcome notifications) must be rolled back first")
	require.EqualValues(t, 106, testkit.MigrateDownOne(t, db, 106), "106 (appeal outcomes) must be rolled back first")
	require.EqualValues(t, 105, testkit.MigrateDownOne(t, db, 105),
		"105 (automatic moderation actions) must be the migration rolled back")
	var remaining int
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'moderation_actions'
		  AND column_name IN ('classification_result_id', 'classification_model_id', 'classification_policy_version')
	`).Scan(&remaining))
	assert.Zero(t, remaining, "105's Down drops the three columns")
	assert.Zero(t, indexCount(), "105's Down drops the index")
	var plainActor string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT actor_did FROM moderation_actions WHERE id = 'plain-admin-label'`).Scan(&plainActor),
		"105's Down keeps existing actions")
	assert.Equal(t, "did:plc:automigrationadmin", plainActor)
}
