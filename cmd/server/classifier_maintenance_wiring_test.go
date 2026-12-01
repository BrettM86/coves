//go:build integration

package main

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"Coves/internal/config"
	"Coves/internal/core/classification"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClassificationMaintenanceJobsRunWithTheConfiguredRetention (W1): the
// maintenance jobs startClassificationMaintenanceJobs starts for the
// classifier config.Load and buildClassifier produce run their first cycle at
// startup: the stale-evaluation sweep relabels a job stranded under an old
// policy in place (same id, still queued), and the closed-job prune deletes
// closed jobs older than CLASSIFIER_CLOSED_JOB_RETENTION_DAYS (30 by default); 0 deletes nothing.
func TestClassificationMaintenanceJobsRunWithTheConfiguredRetention(t *testing.T) {
	cases := []struct {
		name           string
		retention      string
		wantOldDeleted bool
		wantTenDeleted bool
	}{
		{"non-default retention", "5", true, true},
		{"default retention", "", true, false},
		{"retention disabled", "0", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config.ClearEnvForTest(t)
			t.Setenv("IS_DEV_ENV", "true")
			t.Setenv("DATABASE_URL", "postgres://unused.invalid/unused")
			t.Setenv("CLASSIFIER_ENABLED", "true")
			t.Setenv("CLOUDFLARE_ACCOUNT_ID", "acct-maintenance-wiring")
			t.Setenv("CLOUDFLARE_WORKERS_AI_API_TOKEN", "cf-workers-ai-token-maintenance-wiring")
			t.Setenv("CLASSIFIER_CLOSED_JOB_RETENTION_DAYS", tc.retention)
			for _, key := range []string{"TELEGRAM_ALERTS_ENABLED", "TELEGRAM_BOT_TOKEN", "TELEGRAM_CHAT_ID", "TELEGRAM_TIMEOUT_SECONDS", "TELEGRAM_ALERT_REASONS"} {
				t.Setenv(key, "")
			}
			cfg, err := config.Load()
			require.NoError(t, err)

			db := testkit.DB(t)
			a := &application{cfg: cfg, db: db}
			require.NoError(t, a.buildClassifier())
			require.NotNil(t, a.classificationRepo)
			current := a.classificationEvaluation
			stale := current
			stale.PolicyVersion = "wiring-stale-policy"

			const strandedDID = "did:plc:maintenancewiringstranded"
			seedMaintenanceCommunity(t, db, strandedDID, "maintenancewiringstranded.coves.social", "bafy-stranded-1")
			stranded := seedMaintenanceJob(t, db, strandedDID, "bafy-stranded-1", stale, classification.StatusQueued, "", 0)

			const prunedDID = "did:plc:maintenancewiringpruned"
			old := seedMaintenanceJob(t, db, prunedDID, "bafy-pruned-1", current, classification.StatusClosed, classification.CloseReasonSuperseded, 40)
			tenDays := seedMaintenanceJob(t, db, prunedDID, "bafy-pruned-2", current, classification.StatusClosed, classification.CloseReasonSuperseded, 10)
			newest := seedMaintenanceJob(t, db, prunedDID, "bafy-pruned-3", current, classification.StatusQueued, "", 0)

			ctx, cancel := context.WithCancel(context.Background())
			var waitGroup sync.WaitGroup
			a.startClassificationMaintenanceJobs(ctx, &waitGroup)
			t.Cleanup(func() {
				cancel()
				stopped := make(chan struct{})
				go func() { waitGroup.Wait(); close(stopped) }()
				select {
				case <-stopped:
				case <-time.After(30 * time.Second):
					t.Error("classification maintenance jobs did not stop after cancellation")
				}
			})

			testkit.WaitFor(t, 10*time.Second, func() (bool, error) {
				var currentIDs []int64
				rows, err := db.Query(`
					SELECT id FROM classification_jobs
					WHERE subject_uri = $1 AND record_cid = 'bafy-stranded-1' AND status = 'queued'
					  AND policy_version = $2 AND text_model_id = $3 AND image_model_id = $4
				`, strandedDID, current.PolicyVersion, current.TextModelID, current.ImageModelID)
				if err != nil {
					return false, err
				}
				defer func() { _ = rows.Close() }()
				for rows.Next() {
					var id int64
					if err := rows.Scan(&id); err != nil {
						return false, err
					}
					currentIDs = append(currentIDs, id)
				}
				if err := rows.Err(); err != nil {
					return false, err
				}
				var currentJobs int
				if err := db.QueryRow(`
					SELECT count(*) FROM classification_jobs
					WHERE subject_uri = $1 AND policy_version = $2 AND text_model_id = $3 AND image_model_id = $4
				`, strandedDID, current.PolicyVersion, current.TextModelID, current.ImageModelID).Scan(&currentJobs); err != nil {
					return false, err
				}
				return len(currentIDs) == 1 && currentIDs[0] == stranded && currentJobs == 1, nil
			}, testkit.WithPollInterval(10*time.Millisecond),
				testkit.WithDescription("the startup sweep to relabel the stranded job in place as the subject's only current job"))

			exists := func(id int64) bool {
				var found bool
				require.NoError(t, db.QueryRow(`SELECT EXISTS (SELECT 1 FROM classification_jobs WHERE id = $1)`, id).Scan(&found))
				return found
			}
			if tc.wantOldDeleted {
				testkit.WaitFor(t, 10*time.Second, func() (bool, error) { return !exists(old), nil },
					testkit.WithPollInterval(10*time.Millisecond),
					testkit.WithDescription("the startup prune to delete the 40-day-old closed job"))
			} else {
				testkit.Holds(t, 300*time.Millisecond, func() (bool, error) { return exists(old), nil },
					testkit.WithPollInterval(10*time.Millisecond),
					testkit.WithDescription("a disabled prune deletes nothing"))
			}
			assert.Equal(t, !tc.wantTenDeleted, exists(tenDays), "the 10-day-old closed job against the retention")
			assert.True(t, exists(newest), "the subject's newest job is kept")
		})
	}
}

// seedMaintenanceCommunity inserts a community at record CID cid, owned by a
// user of its own.
func seedMaintenanceCommunity(t *testing.T, db *sql.DB, did, handle, cid string) {
	t.Helper()
	ownerDID := did + "owner"
	_, err := db.Exec(`INSERT INTO users (did, handle, pds_url, created_at) VALUES ($1, $2, 'http://pds.invalid', NOW())`,
		ownerDID, "owner."+handle)
	require.NoError(t, err)
	_, err = db.Exec(`
		INSERT INTO communities (did, handle, name, owner_did, created_by_did, hosted_by_did, record_cid, created_at)
		VALUES ($1, $2, 'Maintenance wiring', $3, $3, $3, $4, NOW())
	`, did, handle, ownerDID, cid)
	require.NoError(t, err)
}

// seedMaintenanceJob inserts a community job under evaluation, last updated
// daysAgo days before the database's now, and returns its id.
func seedMaintenanceJob(t *testing.T, db *sql.DB, communityDID, cid string, evaluation classification.Evaluation, status, closeReason string, daysAgo int) int64 {
	t.Helper()
	var id int64
	require.NoError(t, db.QueryRow(`
		INSERT INTO classification_jobs
		    (subject_uri, subject_kind, record_cid, policy_version, text_model_id, image_model_id,
		     status, close_reason, next_attempt_at, author_did, community_did, updated_at)
		VALUES ($1, 'community', $2, $3, $4, $5, $6, NULLIF($7, ''), NOW(), $1, $1, NOW() - make_interval(days => $8))
		RETURNING id
	`, communityDID, cid, evaluation.PolicyVersion, evaluation.TextModelID, evaluation.ImageModelID,
		status, closeReason, daysAgo).Scan(&id))
	return id
}
