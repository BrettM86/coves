//go:build integration

package postgres

import (
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/classification"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The classifier metrics read: job counts, usage, worker lag and undelivered
// operator messages, derived from the tables.

// classificationMetricsNow is the injected read time.
var classificationMetricsNow = time.Date(2026, 11, 12, 18, 0, 0, 0, time.UTC)

// classificationMetricsEvaluation is the active evaluation the metrics read
// under; classificationMetricsOlderEvaluation is an earlier one the worker no
// longer claims.
var (
	classificationMetricsEvaluation      = classification.Evaluation{PolicyVersion: "v1", TextModelID: "@cf/test/model-a", ImageModelID: "@cf/test/image"}
	classificationMetricsOlderEvaluation = classification.Evaluation{PolicyVersion: "v0", TextModelID: "@cf/test/model-old", ImageModelID: "@cf/test/image"}
)

// insertMetricsJob inserts one job of label under the active evaluation in
// status with closeReason (empty for none) due at nextAttemptAt.
func insertMetricsJob(t *testing.T, db *sql.DB, label, status, closeReason string, nextAttemptAt time.Time) {
	t.Helper()
	insertMetricsJobUnder(t, db, classificationMetricsEvaluation, label, status, closeReason, nextAttemptAt)
}

// insertMetricsJobUnder inserts one job of label under evaluation in status
// with closeReason (empty for none) due at nextAttemptAt.
func insertMetricsJobUnder(t *testing.T, db *sql.DB, evaluation classification.Evaluation, label, status, closeReason string, nextAttemptAt time.Time) {
	t.Helper()
	var reason sql.NullString
	if closeReason != "" {
		reason = sql.NullString{String: closeReason, Valid: true}
	}
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO classification_jobs
		    (subject_uri, subject_kind, record_cid, policy_version, text_model_id, image_model_id, status,
		     close_reason, author_did, community_did, next_attempt_at)
		VALUES ($1, 'post', $2, $3, $4, $5, $6, $7,
		        'did:plc:clsmetricsauthor', 'did:plc:clsmetricscommunity', $8)
	`, "at://did:plc:clsmetricsauthor/social.coves.community.postv2/"+label, "bafy"+label,
		evaluation.PolicyVersion, evaluation.TextModelID, evaluation.ImageModelID, status, reason, nextAttemptAt)
	require.NoErrorf(t, err, "inserting metrics job %s", label)
}

// TestClassificationMetricsReadsCountsUsageLagAndUndelivered (B8).
func TestClassificationMetricsReadsCountsUsageLagAndUndelivered(t *testing.T) {
	db := testkit.DB(t)
	ctx := t.Context()

	// Non-terminal jobs: three due (the retrying one 180s overdue, the oldest,
	// then queued jobs 90s and 30s overdue) and one not yet due.
	insertMetricsJob(t, db, "queuedlate", "queued", "", time.Date(2026, 11, 12, 17, 58, 30, 0, time.UTC))
	insertMetricsJob(t, db, "queuedrecent", "queued", "", time.Date(2026, 11, 12, 17, 59, 30, 0, time.UTC))
	insertMetricsJob(t, db, "deferred", "deferred", "", time.Date(2026, 11, 12, 18, 10, 0, 0, time.UTC))
	insertMetricsJob(t, db, "retrying", "retrying", "", time.Date(2026, 11, 12, 17, 57, 0, 0, time.UTC))
	// Non-terminal jobs left under an earlier evaluation, far overdue: the
	// worker never claims them, so they count toward neither the pending
	// counts nor the lag; they count as waiting stale-evaluation work.
	insertMetricsJobUnder(t, db, classificationMetricsOlderEvaluation, "olderqueued", "queued", "", time.Date(2026, 11, 12, 17, 0, 0, 0, time.UTC))
	insertMetricsJobUnder(t, db, classificationMetricsOlderEvaluation, "olderdeferred", "deferred", "", time.Date(2026, 11, 12, 16, 0, 0, 0, time.UTC))
	insertMetricsJobUnder(t, db, classificationMetricsOlderEvaluation, "olderretrying", "retrying", "", time.Date(2026, 11, 12, 16, 30, 0, 0, time.UTC))
	// Terminal jobs, far overdue, which never count toward the lag.
	insertMetricsJob(t, db, "failed", "failed", "", time.Date(2026, 11, 12, 15, 0, 0, 0, time.UTC))
	insertMetricsJob(t, db, "superseded", "closed", "superseded", time.Date(2026, 11, 12, 15, 0, 0, 0, time.UTC))
	insertMetricsJob(t, db, "notvisible1", "closed", "not_visible", time.Date(2026, 11, 12, 15, 0, 0, 0, time.UTC))
	insertMetricsJob(t, db, "notvisible2", "closed", "not_visible", time.Date(2026, 11, 12, 15, 0, 0, 0, time.UTC))
	var resultIDs []int64
	for _, label := range []string{"metricsclassified1", "metricsclassified2"} {
		resultIDs = append(resultIDs, seedClassificationResult(t, db, classificationResultSeed{
			label:         label,
			kind:          classification.SubjectKindPost,
			subjectURI:    "at://did:plc:clsmetricsauthor/social.coves.community.postv2/" + label,
			scoredCID:     "bafy" + label,
			communityDID:  "did:plc:clsmetricscommunity",
			authorDID:     "did:plc:clsmetricsauthor",
			probabilities: map[string]float64{"sexual_minors": 0.9},
			createdAt:     time.Date(2026, 11, 12, 15, 0, 0, 0, time.UTC),
		}))
	}

	_, err := db.ExecContext(ctx, `
		INSERT INTO classification_usage (model_id, usage_date, requests, input_tokens) VALUES
		    ('@cf/test/model-a', '2026-11-12', 10, 1000),
		    ('@cf/test/model-a', '2026-11-11', 4, 400),
		    ('@cf/test/model-b', '2026-11-12', 3, 300),
		    ('@cf/test/model-b', '2026-11-11', 1, 100),
		    ('@cf/test/model-a', '2026-10-03', 2, 200)
	`)
	require.NoError(t, err)

	seedClassificationCommunity(t, db, "did:plc:clsmetricsflagged", "clsmetricsflagged.coves.social", "did:plc:clsmetricsowner",
		"Metrics flagged", "Metrics Flagged", "A community with flag events", "bafyclsmetricsflagged")
	_, err = db.ExecContext(ctx, `
		INSERT INTO community_nsfw_flag_events
		    (community_did, old_nsfw, new_nsfw, occurred_at, delivered_at, attempts, last_error_code, next_attempt_at) VALUES
		    ('did:plc:clsmetricsflagged', false, true, '2026-11-12T16:00:00Z', '2026-11-12T16:00:05Z', 0, NULL, '2026-11-12T16:00:00Z'),
		    ('did:plc:clsmetricsflagged', true, false, '2026-11-12T17:00:00Z', NULL, 0, NULL, '2026-11-12T17:00:00Z'),
		    ('did:plc:clsmetricsflagged', false, true, '2026-11-12T17:30:00Z', NULL, 1, 'send_failed', '2026-11-12T19:00:00Z'),
		    ('did:plc:clsmetricsflagged', true, false, '2026-11-12T12:00:00Z', NULL, 3, 'send_failed', '2026-11-12T13:00:00Z')
	`)
	require.NoError(t, err)

	_, err = db.ExecContext(ctx, `
		INSERT INTO classification_score_alerts
		    (result_id, question_key, subject_kind, created_at, delivered_at, attempts, last_error_code, next_attempt_at) VALUES
		    ($1, 'sexual_minors', 'post', '2026-11-12T15:00:00Z', '2026-11-12T15:00:01Z', 0, NULL, NULL),
		    ($1, 'spam_scam', 'post', '2026-11-12T15:00:00Z', NULL, 0, NULL, NULL),
		    ($2, 'sexual_minors', 'post', '2026-11-12T15:00:00Z', NULL, 1, 'send_failed', '2026-11-12T19:00:00Z'),
		    ($2, 'spam_scam', 'post', '2026-11-12T15:00:00Z', NULL, 8, 'send_failed', '2026-11-12T16:00:00Z')
	`, resultIDs[0], resultIDs[1])
	require.NoError(t, err)

	metrics, err := NewClassificationMetricsRepository(db).ReadMetrics(ctx, &classificationMetricsEvaluation, classificationMetricsNow)
	require.NoError(t, err)

	assert.Equal(t, classification.Metrics{
		Jobs: classification.JobCounts{
			Queued:           2,
			Deferred:         1,
			Retrying:         1,
			Sent:             2,
			Failed:           1,
			ClosedSuperseded: 1,
			ClosedNotVisible: 2,
			// olderqueued, olderdeferred and olderretrying.
			WaitingStaleEvaluation: 3,
		},
		Usage: []classification.UsageDay{
			{ModelID: "@cf/test/model-a", Day: "2026-11-12", Requests: 10, InputTokens: 1000},
			{ModelID: "@cf/test/model-b", Day: "2026-11-12", Requests: 3, InputTokens: 300},
			{ModelID: "@cf/test/model-a", Day: "2026-11-11", Requests: 4, InputTokens: 400},
			{ModelID: "@cf/test/model-b", Day: "2026-11-11", Requests: 1, InputTokens: 100},
			{ModelID: "@cf/test/model-a", Day: "2026-10-03", Requests: 2, InputTokens: 200},
		},
		WorkerLag:              180 * time.Second,
		UndeliveredFlagEvents:  3,
		UndeliveredScoreAlerts: 3,
	}, metrics)
}

// TestClassificationMetricsWorkerLagIsZeroWhenNothingIsDue: with every
// non-terminal job due in the future, the lag is 0, not negative.
func TestClassificationMetricsWorkerLagIsZeroWhenNothingIsDue(t *testing.T) {
	db := testkit.DB(t)

	insertMetricsJob(t, db, "futurequeued", "queued", "", time.Date(2026, 11, 12, 18, 5, 0, 0, time.UTC))
	insertMetricsJob(t, db, "futuredeferred", "deferred", "", time.Date(2026, 11, 12, 18, 10, 0, 0, time.UTC))
	insertMetricsJob(t, db, "futureretrying", "retrying", "", time.Date(2026, 11, 12, 18, 1, 0, 0, time.UTC))

	metrics, err := NewClassificationMetricsRepository(db).ReadMetrics(t.Context(), &classificationMetricsEvaluation, classificationMetricsNow)
	require.NoError(t, err)

	assert.Equal(t, classification.JobCounts{Queued: 1, Deferred: 1, Retrying: 1}, metrics.Jobs)
	assert.Equal(t, time.Duration(0), metrics.WorkerLag)
}

// TestClassificationMetricsWithoutEvaluationCoversEveryEvaluation: with the
// classifier disabled (no evaluation), the pending counts and the lag cover
// jobs under every evaluation.
func TestClassificationMetricsWithoutEvaluationCoversEveryEvaluation(t *testing.T) {
	db := testkit.DB(t)

	insertMetricsJob(t, db, "currentqueued", "queued", "", time.Date(2026, 11, 12, 17, 59, 0, 0, time.UTC))
	insertMetricsJobUnder(t, db, classificationMetricsOlderEvaluation, "olderqueued", "queued", "", time.Date(2026, 11, 12, 17, 0, 0, 0, time.UTC))
	insertMetricsJobUnder(t, db, classificationMetricsOlderEvaluation, "olderretrying", "retrying", "", time.Date(2026, 11, 12, 18, 30, 0, 0, time.UTC))

	metrics, err := NewClassificationMetricsRepository(db).ReadMetrics(t.Context(), nil, classificationMetricsNow)
	require.NoError(t, err)

	assert.Equal(t, classification.JobCounts{Queued: 2, Retrying: 1}, metrics.Jobs)
	assert.Equal(t, time.Hour, metrics.WorkerLag)
}

// TestClassificationMetricsCountsClosedTooOld: jobs closed as too old for the
// age limit count under ClosedTooOld across every evaluation, like the other
// terminal counts, and apart from the superseded and not-visible closes (A5).
func TestClassificationMetricsCountsClosedTooOld(t *testing.T) {
	db := testkit.DB(t)
	due := time.Date(2026, 11, 12, 15, 0, 0, 0, time.UTC)
	insertMetricsJob(t, db, "tooold1", "closed", "too_old", due)
	insertMetricsJob(t, db, "tooold2", "closed", "too_old", due)
	insertMetricsJobUnder(t, db, classificationMetricsOlderEvaluation, "toooldolder", "closed", "too_old", due)
	insertMetricsJob(t, db, "superseded", "closed", "superseded", due)
	insertMetricsJob(t, db, "notvisible", "closed", "not_visible", due)

	metrics, err := NewClassificationMetricsRepository(db).ReadMetrics(t.Context(), &classificationMetricsEvaluation, classificationMetricsNow)
	require.NoError(t, err)

	assert.Equal(t, classification.JobCounts{
		ClosedSuperseded: 1,
		ClosedNotVisible: 1,
		ClosedTooOld:     3,
	}, metrics.Jobs)
}

// TestClassificationMetricsCountsStaleEvaluationWork: with an evaluation set,
// WaitingStaleEvaluation counts the queued, deferred and retrying jobs under
// any other evaluation (a different policy version, text model or image
// model), whether or not they are due; with no evaluation there is no current
// one, so it is 0 and those jobs count in the pending counts instead.
// ClosedStaleEvaluation counts the jobs closed stale_evaluation under every
// evaluation either way.
func TestClassificationMetricsCountsStaleEvaluationWork(t *testing.T) {
	otherPolicy := classification.Evaluation{PolicyVersion: "v0", TextModelID: "@cf/test/model-a", ImageModelID: "@cf/test/image"}
	otherTextModel := classification.Evaluation{PolicyVersion: "v1", TextModelID: "@cf/test/model-old", ImageModelID: "@cf/test/image"}
	otherImageModel := classification.Evaluation{PolicyVersion: "v1", TextModelID: "@cf/test/model-a", ImageModelID: "@cf/test/image-old"}
	past := time.Date(2026, 11, 12, 17, 0, 0, 0, time.UTC)
	future := time.Date(2026, 11, 12, 18, 30, 0, 0, time.UTC)

	seed := func(t *testing.T, db *sql.DB) {
		t.Helper()
		// Waiting stale jobs: one per differing evaluation part, one not yet
		// due, and two on one subject.
		insertMetricsJobUnder(t, db, otherPolicy, "stalepolicy", "queued", "", past)
		insertMetricsJobUnder(t, db, otherTextModel, "staletextmodel", "deferred", "", past)
		insertMetricsJobUnder(t, db, otherImageModel, "staleimagemodel", "retrying", "", past)
		insertMetricsJobUnder(t, db, otherPolicy, "stalefuture", "queued", "", future)
		insertMetricsJobUnder(t, db, otherPolicy, "staletwice", "queued", "", past)
		insertMetricsJobUnder(t, db, otherTextModel, "staletwice", "retrying", "", past)
		// Waiting jobs under the current evaluation are not stale.
		insertMetricsJob(t, db, "currentqueued", "queued", "", past)
		// Terminal jobs under other evaluations are not waiting.
		insertMetricsJobUnder(t, db, otherPolicy, "stalefailed", "failed", "", past)
		insertMetricsJobUnder(t, db, otherTextModel, "stalesuperseded", "closed", "superseded", past)
		// Jobs the sweep closed, under other evaluations and the current one.
		insertMetricsJobUnder(t, db, otherPolicy, "closedstalepolicy", "closed", "stale_evaluation", past)
		insertMetricsJobUnder(t, db, otherImageModel, "closedstaleimage", "closed", "stale_evaluation", past)
		insertMetricsJob(t, db, "closedstalecurrent", "closed", "stale_evaluation", past)
	}

	for _, test := range []struct {
		name       string
		evaluation *classification.Evaluation
		want       classification.JobCounts
	}{
		{
			name:       "with the current evaluation",
			evaluation: &classificationMetricsEvaluation,
			want: classification.JobCounts{
				Queued:                 1,
				Failed:                 1,
				ClosedSuperseded:       1,
				WaitingStaleEvaluation: 6,
				ClosedStaleEvaluation:  3,
			},
		},
		{
			name:       "without an evaluation",
			evaluation: nil,
			want: classification.JobCounts{
				Queued:                4,
				Deferred:              1,
				Retrying:              2,
				Failed:                1,
				ClosedSuperseded:      1,
				ClosedStaleEvaluation: 3,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := testkit.DB(t)
			seed(t, db)

			metrics, err := NewClassificationMetricsRepository(db).ReadMetrics(t.Context(), test.evaluation, classificationMetricsNow)
			require.NoError(t, err)

			assert.Equal(t, test.want, metrics.Jobs)
		})
	}
}

// TestClassificationMetricsCountsAutomaticLabels: the metrics count every
// automatic label action, and not an admin's label action (I9).
func TestClassificationMetricsCountsAutomaticLabels(t *testing.T) {
	db := testkit.DB(t)
	for _, action := range []struct {
		id, actorDID string
		resultID     sql.NullInt64
		modelID      sql.NullString
		policy       sql.NullString
	}{
		{
			id: "clsmetrics-auto-1", actorDID: classificationInstanceDID,
			resultID: sql.NullInt64{Int64: 101, Valid: true},
			modelID:  sql.NullString{String: "@cf/cloudflare/clef", Valid: true},
			policy:   sql.NullString{String: "v1", Valid: true},
		},
		{
			id: "clsmetrics-auto-2", actorDID: classificationInstanceDID,
			resultID: sql.NullInt64{Int64: 102, Valid: true},
			modelID:  sql.NullString{String: "@cf/cloudflare/clef", Valid: true},
			policy:   sql.NullString{String: "v1", Valid: true},
		},
		{id: "clsmetrics-admin", actorDID: "did:plc:clsmetricsadmin"},
	} {
		_, err := db.ExecContext(t.Context(), `
			INSERT INTO moderation_actions
			    (id, actor_did, authority_did, scope_kind, subject_uri, subject_collection, action, label_value, origin,
			     created_at, classification_result_id, classification_model_id, classification_policy_version)
			VALUES ($1, $2, $3, 'instance', $4, 'social.coves.community.postv2', 'label', 'nsfw', 'local',
			        NOW(), $5, $6, $7)
		`, action.id, action.actorDID, classificationInstanceDID,
			"at://did:plc:clsmetricsauthor/social.coves.community.postv2/"+action.id,
			action.resultID, action.modelID, action.policy)
		require.NoErrorf(t, err, "inserting label action %s", action.id)
	}

	metrics, err := NewClassificationMetricsRepository(db).ReadMetrics(t.Context(), nil, classificationMetricsNow)
	require.NoError(t, err)
	assert.EqualValues(t, 2, metrics.AutoLabelsApplied)
}
