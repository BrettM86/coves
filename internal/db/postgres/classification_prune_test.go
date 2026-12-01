//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/classification"
	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The closed-job prune (Sweep B): a closed job last updated longer ago than
// the retention is deleted, unless it has a result or, under the current
// evaluation only, is the newest job of its subject under that evaluation or
// the newest such job that is not closed too_old (the age limit's "seen"
// witness). A closed job under any other evaluation is kept only when it has
// a result or is its subject's newest job, under any evaluation, that is not
// closed too_old: the age limit counts jobs under every evaluation as seen.
// Jobs are seeded directly with literal ages relative to the database clock.

const pruneRetention = 30 * 24 * time.Hour

// pruneSubject is a post subject for the prune suite; prune never reads the
// subject's row, so none is seeded.
func pruneSubject(label string) repointSubject {
	return repointSubject{
		classification.SubjectKindPost,
		"at://did:plc:pruneauthor/social.coves.community.post/" + label,
		"did:plc:pruneauthor",
		"did:plc:prunecommunity",
	}
}

// seedPruneJob seeds a job like seedRepointJob, last updated daysAgo days
// before the database's now, and returns its id.
func seedPruneJob(t *testing.T, db *sql.DB, seed repointJobSeed, daysAgo int) int64 {
	t.Helper()
	id := seedRepointJob(t, db, seed)
	_, err := db.ExecContext(context.Background(),
		`UPDATE classification_jobs SET updated_at = NOW() - make_interval(days => $2) WHERE id = $1`, id, daysAgo)
	require.NoError(t, err)
	return id
}

// prune runs one prune under sweepCurrent with the given retention and bounds.
func prune(t *testing.T, repo *ClassificationRepository, olderThan time.Duration, batchSize, maxBatches int) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	deleted, err := repo.PruneClosedJobs(ctx, sweepCurrent, olderThan, batchSize, maxBatches)
	require.NoError(t, err)
	return deleted
}

// existingJobIDs returns which of ids still exist, ascending.
func existingJobIDs(t *testing.T, db *sql.DB, ids ...int64) []int64 {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		`SELECT id FROM classification_jobs WHERE id = ANY($1) ORDER BY id`, pq.Array(ids))
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	existing := []int64{}
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		existing = append(existing, id)
	}
	require.NoError(t, rows.Err())
	return existing
}

func closedSeed(subject repointSubject, cid, reason string, evaluation classification.Evaluation) repointJobSeed {
	return repointJobSeed{subject: subject, cid: cid, evaluation: evaluation, status: classification.StatusClosed, closeReason: reason}
}

// TestClassificationPruneDeletesOnlyOldRedundantClosedJobs (P1): old closed
// jobs without a result are deleted when they have a newer job of the same
// subject and evaluation or are under an evaluation other than the current
// one; everything else is kept. A shorter retention reaches a job the default
// retention keeps.
func TestClassificationPruneDeletesOnlyOldRedundantClosedJobs(t *testing.T) {
	db := testkit.DB(t)
	ctx := context.Background()
	repo := NewClassificationRepository(db, classificationInstanceDID)
	v3 := sweepCurrent
	v2 := sweepOldPolicy

	// Older closed siblings of a waiting job.
	siblings := pruneSubject("siblings")
	siblingOne := seedPruneJob(t, db, closedSeed(siblings, "bafy-cid-1", classification.CloseReasonSuperseded, v3), 40)
	siblingTwo := seedPruneJob(t, db, closedSeed(siblings, "bafy-cid-2", classification.CloseReasonSuperseded, v3), 40)
	siblingWaiting := seedPruneJob(t, db, repointJobSeed{subject: siblings, cid: "bafy-cid-3", evaluation: v3, status: classification.StatusQueued}, 40)

	// The subject's only job, closed and old: the newest.
	lone := seedPruneJob(t, db, closedSeed(pruneSubject("lone"), "bafy-cid-1", classification.CloseReasonNotVisible, v3), 40)

	// An old closed job carrying a result, with a newer job.
	withResult := pruneSubject("withresult")
	resultJob := seedPruneJob(t, db, closedSeed(withResult, "bafy-cid-1", "stale_evaluation", v2), 40)
	_, err := db.ExecContext(ctx, `
		INSERT INTO classification_results
		    (job_id, subject_uri, subject_cid, subject_kind, community_did, author_did, model_id, policy_version,
		     probabilities, partial)
		VALUES ($1, $2, 'bafy-cid-1', 'post', 'did:plc:prunecommunity', 'did:plc:pruneauthor', '@cf/cloudflare/clef', 'v2',
		        '{"spam_scam": 0.5}'::jsonb, TRUE)
	`, resultJob, withResult.uri)
	require.NoError(t, err)
	resultNewer := seedPruneJob(t, db, closedSeed(withResult, "bafy-cid-2", classification.CloseReasonSuperseded, v2), 40)
	resultNewest := seedPruneJob(t, db, repointJobSeed{subject: withResult, cid: "bafy-cid-3", evaluation: v2, status: classification.StatusQueued}, 40)

	// Old jobs in every other status.
	statuses := pruneSubject("statuses")
	otherStatuses := []int64{
		seedPruneJob(t, db, repointJobSeed{subject: statuses, cid: "bafy-cid-1", evaluation: v3, status: classification.StatusClassified}, 400),
		seedPruneJob(t, db, repointJobSeed{subject: statuses, cid: "bafy-cid-2", evaluation: v3, status: classification.StatusFailed, attemptCount: 5}, 400),
		seedPruneJob(t, db, repointJobSeed{subject: statuses, cid: "bafy-cid-3", evaluation: v3, status: classification.StatusRetrying, attemptCount: 1}, 400),
		seedPruneJob(t, db, repointJobSeed{subject: statuses, cid: "bafy-cid-4", evaluation: v3, status: classification.StatusDeferred, deferralCount: 1}, 400),
		seedPruneJob(t, db, repointJobSeed{subject: statuses, cid: "bafy-cid-5", evaluation: v3, status: classification.StatusQueued}, 400),
	}

	// A closed job within the retention, with a newer job.
	recentSubject := pruneSubject("recent")
	recent := seedPruneJob(t, db, closedSeed(recentSubject, "bafy-cid-1", classification.CloseReasonSuperseded, v3), 10)
	recentNewest := seedPruneJob(t, db, repointJobSeed{subject: recentSubject, cid: "bafy-cid-2", evaluation: v3, status: classification.StatusQueued}, 10)

	// The seen witness: the newest job is closed too_old, so the newest job
	// that is not too_old is kept too; an older closed job is not.
	witnessSubject := pruneSubject("witness")
	beforeWitness := seedPruneJob(t, db, closedSeed(witnessSubject, "bafy-cid-0", classification.CloseReasonSuperseded, v3), 40)
	witness := seedPruneJob(t, db, closedSeed(witnessSubject, "bafy-cid-1", classification.CloseReasonNotVisible, v3), 40)
	newestTooOld := seedPruneJob(t, db, closedSeed(witnessSubject, "bafy-cid-2", classification.CloseReasonTooOld, v3), 40)

	// The keep rules hold only under the current evaluation: the old
	// evaluation's newest job has no replay or witness role once the current
	// evaluation is v3, so it is deleted with its older sibling (F3).
	evaluations := pruneSubject("evaluations")
	oldEvaluationOlder := seedPruneJob(t, db, closedSeed(evaluations, "bafy-cid-1", classification.CloseReasonSuperseded, v2), 40)
	oldEvaluationNewest := seedPruneJob(t, db, closedSeed(evaluations, "bafy-cid-2", classification.CloseReasonSuperseded, v2), 40)
	currentEvaluation := seedPruneJob(t, db, repointJobSeed{subject: evaluations, cid: "bafy-cid-2", evaluation: v3, status: classification.StatusQueued}, 40)

	// A job the stale-evaluation sweep closed, the newest of its subject
	// under v2 and of the subject overall: kept with or without a result, as
	// the subject's seen witness.
	staleNoResult := seedPruneJob(t, db, closedSeed(pruneSubject("stalenoresult"), "bafy-cid-1", "stale_evaluation", v2), 40)
	staleWithResultSubject := pruneSubject("stalewithresult")
	staleWithResult := seedPruneJob(t, db, closedSeed(staleWithResultSubject, "bafy-cid-1", "stale_evaluation", v2), 40)
	_, err = db.ExecContext(ctx, `
		INSERT INTO classification_results
		    (job_id, subject_uri, subject_cid, subject_kind, community_did, author_did, model_id, policy_version,
		     probabilities, partial)
		VALUES ($1, $2, 'bafy-cid-1', 'post', 'did:plc:prunecommunity', 'did:plc:pruneauthor', '@cf/cloudflare/clef-flash', 'v2',
		        '{"spam_scam": 0.2}'::jsonb, FALSE)
	`, staleWithResult, staleWithResultSubject.uri)
	require.NoError(t, err)

	kept := append([]int64{
		siblingWaiting, lone, resultJob, resultNewest, recent, recentNewest,
		witness, newestTooOld, currentEvaluation, staleWithResult, staleNoResult,
	}, otherStatuses...)
	all := append([]int64{siblingOne, siblingTwo, beforeWitness, oldEvaluationOlder, oldEvaluationNewest, resultNewer}, kept...)

	assert.Equal(t, 6, prune(t, repo, pruneRetention, 5000, 10),
		"the old closed jobs with no result and, under the current evaluation, no replay or witness role are deleted")
	assert.Equal(t, existingJobIDs(t, db, kept...), existingJobIDs(t, db, all...),
		"only the redundant old closed jobs are gone")
	var results int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM classification_results WHERE job_id = $1`, resultJob).Scan(&results))
	assert.Equal(t, 1, results, "the result of a kept job is kept")

	assert.Equal(t, 0, prune(t, repo, pruneRetention, 5000, 10), "a second prune finds nothing")

	assert.Equal(t, 1, prune(t, repo, 5*24*time.Hour, 5000, 10), "a 5-day retention reaches the 10-day-old closed job")
	assert.Empty(t, existingJobIDs(t, db, recent))
}

// TestClassificationPruneIsBoundedPerRun: one run deletes at most
// batchSize × maxBatches jobs; the next run continues.
func TestClassificationPruneIsBoundedPerRun(t *testing.T) {
	db := testkit.DB(t)
	repo := NewClassificationRepository(db, classificationInstanceDID)
	subject := pruneSubject("bounded")
	var closed []int64
	for _, cid := range []string{"bafy-cid-1", "bafy-cid-2", "bafy-cid-3", "bafy-cid-4", "bafy-cid-5"} {
		closed = append(closed, seedPruneJob(t, db, closedSeed(subject, cid, classification.CloseReasonSuperseded, sweepCurrent), 40))
	}
	newest := seedPruneJob(t, db, repointJobSeed{subject: subject, cid: "bafy-cid-6", evaluation: sweepCurrent, status: classification.StatusQueued}, 40)

	assert.Equal(t, 4, prune(t, repo, pruneRetention, 2, 2), "two batches of two")
	assert.Len(t, existingJobIDs(t, db, closed...), 1)
	assert.Equal(t, 1, prune(t, repo, pruneRetention, 2, 2), "the next run deletes the rest")
	assert.Equal(t, 0, prune(t, repo, pruneRetention, 2, 2))
	assert.Equal(t, []int64{newest}, existingJobIDs(t, db, append(closed, newest)...))
}

// TestClassificationPruneKeepsAJobReopenedByAConcurrentEnqueue (P2): a
// candidate that a concurrent replay enqueue is reopening (locked, not yet
// committed) is not deleted, while an uncontended candidate is.
func TestClassificationPruneKeepsAJobReopenedByAConcurrentEnqueue(t *testing.T) {
	db := testkit.DB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repo := NewClassificationRepository(db, classificationInstanceDID)

	replayed := pruneSubject("replayed")
	reopened := seedPruneJob(t, db, closedSeed(replayed, "bafy-cid-1", classification.CloseReasonSuperseded, sweepCurrent), 40)
	pending := seedPruneJob(t, db, repointJobSeed{subject: replayed, cid: "bafy-cid-2", evaluation: sweepCurrent, status: classification.StatusQueued}, 40)
	control := pruneSubject("control")
	controlOld := seedPruneJob(t, db, closedSeed(control, "bafy-cid-1", classification.CloseReasonSuperseded, sweepCurrent), 40)
	controlNewest := seedPruneJob(t, db, repointJobSeed{subject: control, cid: "bafy-cid-2", evaluation: sweepCurrent, status: classification.StatusQueued}, 40)

	holder, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback() }()
	require.NoError(t, repo.EnqueueInTx(ctx, holder, classification.NewJob{
		SubjectURI: replayed.uri, SubjectKind: replayed.kind, RecordCID: "bafy-cid-1",
		AuthorDID: replayed.authorDID, CommunityDID: replayed.communityDID, Evaluation: sweepCurrent,
	}, true))

	var deleted int
	_, pruneErr := runWhileHeld(ctx, t, db, holder, func(ctx context.Context) error {
		var err error
		deleted, err = repo.PruneClosedJobs(ctx, sweepCurrent, pruneRetention, 5000, 10)
		return err
	})

	require.NoError(t, pruneErr)
	assert.Equal(t, 1, deleted, "only the uncontended candidate is deleted")
	assert.Equal(t, []int64{reopened, pending, controlNewest}, existingJobIDs(t, db, reopened, pending, controlOld, controlNewest))
	states := sweepStates(t, db, reopened, pending)
	require.Len(t, states, 2)
	assert.Equal(t, classification.StatusQueued, states[0].Status, "the replayed job is reopened, not deleted")
	assert.Equal(t, classification.StatusClosed, states[1].Status, "the replay closed the other pending job")
}

// TestClassificationPruneKeepsTheSeenWitnessUnderEarlierEvaluations: the age
// limit counts a job under any evaluation that is not closed too_old as
// seen, so a subject's newest such job under an earlier evaluation is kept
// even without a result; it is deleted once a newer such job of the subject
// exists under any evaluation. An earlier evaluation's too_old jobs witness
// nothing and are deleted.
func TestClassificationPruneKeepsTheSeenWitnessUnderEarlierEvaluations(t *testing.T) {
	db := testkit.DB(t)
	repo := NewClassificationRepository(db, classificationInstanceDID)
	current := sweepCurrent
	earlier := sweepOldPolicy

	// The subject's only job: closed not_visible under the earlier evaluation.
	only := seedPruneJob(t, db, closedSeed(pruneSubject("earlieronly"), "bafy-cid-1", classification.CloseReasonNotVisible, earlier), 40)

	// The earlier job is the witness: the newer current-evaluation job is too_old.
	beforeTooOld := pruneSubject("earlierbeforetooold")
	witness := seedPruneJob(t, db, closedSeed(beforeTooOld, "bafy-cid-1", classification.CloseReasonNotVisible, earlier), 40)
	currentTooOld := seedPruneJob(t, db, closedSeed(beforeTooOld, "bafy-cid-2", classification.CloseReasonTooOld, current), 40)

	// A newer earlier-evaluation job that is not too_old takes over the role.
	superseded := pruneSubject("earliersuperseded")
	older := seedPruneJob(t, db, closedSeed(superseded, "bafy-cid-1", classification.CloseReasonSuperseded, earlier), 40)
	newer := seedPruneJob(t, db, closedSeed(superseded, "bafy-cid-2", classification.CloseReasonNotVisible, earlier), 40)

	// An earlier evaluation's too_old job is no witness.
	tooOld := seedPruneJob(t, db, closedSeed(pruneSubject("earliertooold"), "bafy-cid-1", classification.CloseReasonTooOld, earlier), 40)

	kept := []int64{only, witness, currentTooOld, newer}
	assert.Equal(t, 2, prune(t, repo, pruneRetention, 5000, 10), "the superseded witness and the too_old job are deleted")
	assert.Equal(t, existingJobIDs(t, db, kept...), existingJobIDs(t, db, append([]int64{older, tooOld}, kept...)...))
}
