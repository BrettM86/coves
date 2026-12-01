//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/classification"
	"Coves/internal/core/comments"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The stale-evaluation sweep (Sweep A): a waiting job under an evaluation
// other than the current one is closed stale_evaluation (kept, never
// deleted, its batches discarded), and its subject is enqueued at the
// subject's CURRENT CID under the current evaluation through the shared
// enqueue path, without the age limit. Terminal jobs are never touched. Jobs
// are seeded directly so their evaluations, CIDs and batches are literals;
// every assertion reads jobs by id or by evaluation.

// sweepCurrent is the current evaluation every sweep runs under.
var sweepCurrent = classification.Evaluation{
	PolicyVersion: "v3",
	TextModelID:   "@cf/cloudflare/clef-flash",
	ImageModelID:  "@cf/cloudflare/clef",
}

// sweepOldPolicy is the stale evaluation of most cases: the previous policy
// with the same models.
var sweepOldPolicy = classification.Evaluation{
	PolicyVersion: "v2",
	TextModelID:   "@cf/cloudflare/clef-flash",
	ImageModelID:  "@cf/cloudflare/clef",
}

var sweepStaleEvaluation = sql.NullString{String: "stale_evaluation", Valid: true}

// sweepFixture is a database with a community the seeded posts belong to,
// and the repository the sweep runs on.
type sweepFixture struct {
	db        *sql.DB
	repo      *ClassificationRepository
	community string
}

func newSweepFixture(t *testing.T) *sweepFixture {
	t.Helper()
	db := testkit.DB(t)
	return &sweepFixture{
		db:        db,
		repo:      NewClassificationRepository(db, classificationInstanceDID),
		community: visibilityCommunity(t, db, "sweep"),
	}
}

// post seeds a visible post by a new author, created at createdAt, at cid.
func (f *sweepFixture) post(t *testing.T, rkey, cid string, createdAt time.Time) repointSubject {
	t.Helper()
	authorDID := "did:plc:sweep" + rkey
	createTestUser(t, f.db, "sweep"+rkey+".test", authorDID)
	uri := seedVisibilityPost(t, f.db, f.community, authorDID, rkey, "Sweep post "+rkey, createdAt)
	subject := repointSubject{classification.SubjectKindPost, uri, authorDID, f.community}
	setSweepSubjectCID(t, f.db, subject, cid)
	return subject
}

// comment seeds a comment by a new commenter on a new post, at cid.
func (f *sweepFixture) comment(t *testing.T, rkey, cid string) repointSubject {
	t.Helper()
	root := f.post(t, rkey+"root", "bafy-root-"+rkey, classificationT0.Add(-time.Hour))
	commenterDID := "did:plc:sweep" + rkey
	createTestUser(t, f.db, "sweep"+rkey+".test", commenterDID)
	uri := seedClassificationComment(t, f.db, commenterDID, rkey, root.uri, root.uri, "Sweep comment "+rkey)
	subject := repointSubject{classification.SubjectKindComment, uri, commenterDID, f.community}
	setSweepSubjectCID(t, f.db, subject, cid)
	return subject
}

// communitySubject seeds a community at record CID cid; it is its own
// subject, author and community.
func (f *sweepFixture) communitySubject(t *testing.T, label, cid string) repointSubject {
	t.Helper()
	did := "did:plc:sweep" + label + "community"
	seedClassificationCommunity(t, f.db, did, "sweep"+label+".coves.social", "did:plc:vissweepowner",
		"Sweep "+label, "Sweep "+label, "Sweep community "+label, cid)
	return repointSubject{classification.SubjectKindCommunity, did, did, did}
}

// subject seeds a subject of kind at cid.
func (f *sweepFixture) subject(t *testing.T, kind classification.SubjectKind, label, cid string) repointSubject {
	t.Helper()
	switch kind {
	case classification.SubjectKindComment:
		return f.comment(t, label, cid)
	case classification.SubjectKindCommunity:
		return f.communitySubject(t, label, cid)
	default:
		return f.post(t, label, cid, classificationT0.Add(-time.Hour))
	}
}

// setSweepSubjectCID moves the subject's current CID to cid, as indexing an
// edit does.
func setSweepSubjectCID(t *testing.T, db *sql.DB, subject repointSubject, cid string) {
	t.Helper()
	editReviewSubject(t, db, reviewSubject{kind: subject.kind, uri: subject.uri}, cid)
}

// sweep runs one sweep under sweepCurrent over at most maxSubjects subjects
// and returns how many it re-queued.
func (f *sweepFixture) sweep(t *testing.T, maxSubjects int) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	requeued, err := f.repo.RequeueStaleEvaluations(ctx, sweepCurrent, maxSubjects)
	require.NoError(t, err)
	return requeued
}

// sweepJobs reads subject's jobs under evaluation, by id.
func sweepJobs(t *testing.T, db *sql.DB, subject repointSubject, evaluation classification.Evaluation) []repointJobRow {
	t.Helper()
	return repointJobsWhere(t, db,
		`j.subject_uri = $1 AND j.policy_version = $2 AND j.text_model_id = $3 AND j.image_model_id = $4`,
		subject.uri, evaluation.PolicyVersion, evaluation.TextModelID, evaluation.ImageModelID)
}

// sweepJobState is the part of a job row a sweep decides about a stale job.
type sweepJobState struct {
	ID          int64
	RecordCID   string
	Status      string
	CloseReason sql.NullString
	Batches     int
	Evaluation  classification.Evaluation
}

// sweepStates reads the jobs ids as states, by id.
func sweepStates(t *testing.T, db *sql.DB, ids ...int64) []sweepJobState {
	t.Helper()
	rows := repointJobsByID(t, db, ids)
	states := make([]sweepJobState, 0, len(rows))
	for _, row := range rows {
		states = append(states, sweepJobState{
			ID: row.ID, RecordCID: row.RecordCID, Status: row.Status, CloseReason: row.CloseReason,
			Batches: row.Batches, Evaluation: row.Evaluation,
		})
	}
	return states
}

// staleClosed is the state of a stale job the sweep closed.
func staleClosed(id int64, cid string, evaluation classification.Evaluation) sweepJobState {
	return sweepJobState{
		ID: id, RecordCID: cid, Status: classification.StatusClosed, CloseReason: sweepStaleEvaluation,
		Evaluation: evaluation,
	}
}

// requireRequeued asserts subject has exactly one job under sweepCurrent: a
// fresh queued job at cid, due at the database's now, carrying the subject's
// author and community. It returns the job's id.
func requireRequeued(t *testing.T, db *sql.DB, subject repointSubject, cid string) int64 {
	t.Helper()
	jobs := sweepJobs(t, db, subject, sweepCurrent)
	require.Len(t, jobs, 1, "%s has exactly one job under the current evaluation", subject.uri)
	job := jobs[0]
	assert.Equal(t, repointJobRow{
		ID: job.ID, RecordCID: cid, Status: classification.StatusQueued,
		NextAttemptAt: job.NextAttemptAt, Evaluation: sweepCurrent,
	}, job, "the re-queued job is a fresh queued job at the subject's current CID")
	var dueNow bool
	var authorDID, communityDID string
	require.NoError(t, db.QueryRowContext(context.Background(), `
		SELECT next_attempt_at <= NOW() AND next_attempt_at > NOW() - interval '1 minute', author_did, community_did
		FROM classification_jobs WHERE id = $1
	`, job.ID).Scan(&dueNow, &authorDID, &communityDID))
	assert.True(t, dueNow, "the re-queued job is due at the database's now")
	assert.Equal(t, subject.authorDID, authorDID, "the re-queued job keeps the subject's author")
	assert.Equal(t, subject.communityDID, communityDID, "the re-queued job keeps the subject's community")
	return job.ID
}

// TestClassificationSweepRequeuesStaleWaitingJobs: a waiting job under a
// different policy, text model or image model is closed stale_evaluation
// with its batches discarded, and its post, comment or community gets one
// queued job at its current CID under the current evaluation (S1, S8, S10).
// The subject's terminal stale jobs and other subjects' jobs are untouched; a
// second sweep finds nothing.
func TestClassificationSweepRequeuesStaleWaitingJobs(t *testing.T) {
	cases := []struct {
		name       string
		kind       classification.SubjectKind
		evaluation classification.Evaluation
		status     string
	}{
		{"queued post under an old policy", classification.SubjectKindPost, sweepOldPolicy, classification.StatusQueued},
		{"retrying post under an old policy", classification.SubjectKindPost, sweepOldPolicy, classification.StatusRetrying},
		{"deferred post under an old policy", classification.SubjectKindPost, sweepOldPolicy, classification.StatusDeferred},
		{"post under an old text model", classification.SubjectKindPost, classification.Evaluation{
			PolicyVersion: "v3", TextModelID: "@cf/test/old-text", ImageModelID: "@cf/cloudflare/clef",
		}, classification.StatusQueued},
		{"post under an old image model", classification.SubjectKindPost, classification.Evaluation{
			PolicyVersion: "v3", TextModelID: "@cf/cloudflare/clef-flash", ImageModelID: "@cf/test/old-image",
		}, classification.StatusQueued},
		{"comment under an old policy", classification.SubjectKindComment, sweepOldPolicy, classification.StatusQueued},
		{"community under an old policy", classification.SubjectKindCommunity, sweepOldPolicy, classification.StatusQueued},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSweepFixture(t)
			subject := f.subject(t, tc.kind, "requeue", "bafy-cid-1")
			staleID := seedRepointJob(t, f.db, repointJobSeed{
				subject: subject, cid: "bafy-cid-1", evaluation: tc.evaluation, status: tc.status,
				attemptCount: 2, deferralCount: 1, batches: 1,
			})
			other := f.post(t, "sweepother", "bafy-other-1", classificationT0.Add(-time.Hour))
			untouched := []int64{
				seedRepointJob(t, f.db, repointJobSeed{
					subject: subject, cid: "bafy-cid-0", evaluation: tc.evaluation, status: classification.StatusClassified,
				}),
				seedRepointJob(t, f.db, repointJobSeed{
					subject: subject, cid: "bafy-cid-00", evaluation: tc.evaluation, status: classification.StatusFailed,
					attemptCount: 5,
				}),
				seedRepointJob(t, f.db, repointJobSeed{
					subject: subject, cid: "bafy-cid-01", evaluation: tc.evaluation, status: classification.StatusClosed,
					closeReason: classification.CloseReasonSuperseded,
				}),
				seedRepointJob(t, f.db, repointJobSeed{
					subject: other, cid: "bafy-other-1", evaluation: sweepCurrent, status: classification.StatusQueued, batches: 1,
				}),
			}
			untouchedBefore := repointJobsByID(t, f.db, untouched)

			assert.Equal(t, 1, f.sweep(t, 200), "the sweep re-queues the one subject with stale waiting work")

			assert.Equal(t, []sweepJobState{staleClosed(staleID, "bafy-cid-1", tc.evaluation)},
				sweepStates(t, f.db, staleID),
				"the stale job is kept, closed stale_evaluation, with its batches discarded")
			requireRequeued(t, f.db, subject, "bafy-cid-1")
			assert.Equal(t, untouchedBefore, repointJobsByID(t, f.db, untouched),
				"terminal stale jobs and other subjects' current jobs are untouched")

			assert.Equal(t, 0, f.sweep(t, 200), "a second sweep finds no stale waiting work")
			requireRequeued(t, f.db, subject, "bafy-cid-1")
		})
	}
}

// TestClassificationSweepRequeuesTheSubjectsCurrentCID: with stale jobs at
// several CIDs, the re-queued job is at the CID the subject's row holds now,
// whichever stale row that matches, and every stale job is closed (S2).
func TestClassificationSweepRequeuesTheSubjectsCurrentCID(t *testing.T) {
	for _, tc := range []struct {
		name       string
		currentCID string
	}{
		{"current CID is the newer stale row's", "bafy-cid-2"},
		{"current CID is the older stale row's", "bafy-cid-1"},
		{"current CID is in no stale row", "bafy-cid-3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSweepFixture(t)
			subject := f.post(t, "current", tc.currentCID, classificationT0.Add(-time.Hour))
			older := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued})
			newer := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-2", evaluation: sweepOldPolicy, status: classification.StatusQueued, batches: 1})

			f.sweep(t, 200)

			requireRequeued(t, f.db, subject, tc.currentCID)
			assert.Equal(t, []sweepJobState{
				staleClosed(older, "bafy-cid-1", sweepOldPolicy),
				staleClosed(newer, "bafy-cid-2", sweepOldPolicy),
			}, sweepStates(t, f.db, older, newer), "every stale waiting job of the subject is closed")
		})
	}

	t.Run("the newer stale row is locked by another transaction", func(t *testing.T) {
		f := newSweepFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		subject := f.post(t, "locked", "bafy-cid-2", classificationT0.Add(-time.Hour))
		older := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued})
		newer := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-2", evaluation: sweepOldPolicy, status: classification.StatusQueued})

		holder, err := f.db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = holder.Rollback() }()
		_, err = holder.ExecContext(ctx, `SELECT id FROM classification_jobs WHERE id = $1 FOR UPDATE`, newer)
		require.NoError(t, err)

		_, sweepErr := runWhileHeld(ctx, t, f.db, holder, func(ctx context.Context) error {
			_, err := f.repo.RequeueStaleEvaluations(ctx, sweepCurrent, 200)
			return err
		})
		require.NoError(t, sweepErr)
		f.sweep(t, 200)

		requireRequeued(t, f.db, subject, "bafy-cid-2")
		assert.Equal(t, []sweepJobState{
			staleClosed(older, "bafy-cid-1", sweepOldPolicy),
			staleClosed(newer, "bafy-cid-2", sweepOldPolicy),
		}, sweepStates(t, f.db, older, newer), "both stale jobs end closed, and only one current job exists")
	})

	t.Run("subjects split across runs of one subject each", func(t *testing.T) {
		f := newSweepFixture(t)
		first := f.post(t, "splitfirst", "bafy-first-2", classificationT0.Add(-time.Hour))
		second := f.post(t, "splitsecond", "bafy-second-1", classificationT0.Add(-time.Hour))
		staleIDs := map[string][]int64{
			first.uri: {
				seedRepointJob(t, f.db, repointJobSeed{subject: first, cid: "bafy-first-1", evaluation: sweepOldPolicy, status: classification.StatusQueued}),
				seedRepointJob(t, f.db, repointJobSeed{subject: first, cid: "bafy-first-2", evaluation: sweepOldPolicy, status: classification.StatusQueued}),
			},
			second.uri: {
				seedRepointJob(t, f.db, repointJobSeed{subject: second, cid: "bafy-second-1", evaluation: sweepOldPolicy, status: classification.StatusRetrying}),
			},
		}

		assert.Equal(t, 1, f.sweep(t, 1), "a run re-queues at most maxSubjects subjects")
		var done, waiting repointSubject
		switch {
		case len(sweepJobs(t, f.db, first, sweepCurrent)) == 1 && len(sweepJobs(t, f.db, second, sweepCurrent)) == 0:
			done, waiting = first, second
		case len(sweepJobs(t, f.db, second, sweepCurrent)) == 1 && len(sweepJobs(t, f.db, first, sweepCurrent)) == 0:
			done, waiting = second, first
		default:
			require.FailNow(t, "exactly one subject is re-queued by a run of one subject")
		}
		for _, row := range sweepStates(t, f.db, staleIDs[done.uri]...) {
			assert.Equal(t, sweepStaleEvaluation, row.CloseReason, "a re-queued subject has all its stale jobs closed in the same run")
		}
		for _, row := range sweepStates(t, f.db, staleIDs[waiting.uri]...) {
			assert.NotEqual(t, classification.StatusClosed, row.Status, "the subject left for the next run keeps its stale job waiting")
		}

		assert.Equal(t, 1, f.sweep(t, 1), "the next run re-queues the other subject")
		assert.Equal(t, 0, f.sweep(t, 1), "nothing is left")

		requireRequeued(t, f.db, first, "bafy-first-2")
		requireRequeued(t, f.db, second, "bafy-second-1")
		assert.Equal(t, []sweepJobState{
			staleClosed(staleIDs[first.uri][0], "bafy-first-1", sweepOldPolicy),
			staleClosed(staleIDs[first.uri][1], "bafy-first-2", sweepOldPolicy),
			staleClosed(staleIDs[second.uri][0], "bafy-second-1", sweepOldPolicy),
		}, sweepStates(t, f.db, staleIDs[first.uri][0], staleIDs[first.uri][1], staleIDs[second.uri][0]))
	})
}

// TestClassificationSweepKeepsCurrentEvaluationWork: a subject that already
// has a job at its current CID under the current evaluation keeps that job as
// the shared enqueue path's replay leaves it: a waiting or classified job is
// untouched and no row is added, a closed one is reopened queued. The stale
// job is closed either way (S3).
func TestClassificationSweepKeepsCurrentEvaluationWork(t *testing.T) {
	t.Run("waiting current job", func(t *testing.T) {
		f := newSweepFixture(t)
		subject := f.post(t, "waiting", "bafy-cid-2", classificationT0.Add(-time.Hour))
		currentID := seedRepointJob(t, f.db, repointJobSeed{
			subject: subject, cid: "bafy-cid-2", evaluation: sweepCurrent, status: classification.StatusRetrying,
			attemptCount: 1, batches: 1,
		})
		staleID := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued})
		currentBefore := repointJobsByID(t, f.db, []int64{currentID})

		f.sweep(t, 200)

		assert.Equal(t, currentBefore, sweepJobs(t, f.db, subject, sweepCurrent),
			"the current job is untouched and no second current job is added")
		assert.Equal(t, []sweepJobState{staleClosed(staleID, "bafy-cid-1", sweepOldPolicy)}, sweepStates(t, f.db, staleID))
	})

	t.Run("classified current job", func(t *testing.T) {
		f := newSweepFixture(t)
		subject := f.post(t, "classified", "bafy-cid-2", classificationT0.Add(-time.Hour))
		currentID := seedRepointJob(t, f.db, repointJobSeed{
			subject: subject, cid: "bafy-cid-2", evaluation: sweepCurrent, status: classification.StatusClassified,
		})
		staleID := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued})
		currentBefore := repointJobsByID(t, f.db, []int64{currentID})

		f.sweep(t, 200)

		assert.Equal(t, currentBefore, sweepJobs(t, f.db, subject, sweepCurrent),
			"the classified job is not reopened and no job is added")
		assert.Equal(t, []sweepJobState{staleClosed(staleID, "bafy-cid-1", sweepOldPolicy)}, sweepStates(t, f.db, staleID))
	})

	t.Run("closed current job", func(t *testing.T) {
		f := newSweepFixture(t)
		subject := f.post(t, "reopen", "bafy-cid-2", classificationT0.Add(-time.Hour))
		currentID := seedRepointJob(t, f.db, repointJobSeed{
			subject: subject, cid: "bafy-cid-2", evaluation: sweepCurrent, status: classification.StatusClosed,
			closeReason: classification.CloseReasonSuperseded, attemptCount: 3, deferralCount: 2,
		})
		staleID := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued})

		f.sweep(t, 200)

		reopenedID := requireRequeued(t, f.db, subject, "bafy-cid-2")
		assert.Equal(t, currentID, reopenedID, "the closed job at the current CID is reopened in place, not duplicated")
		assert.Equal(t, []sweepJobState{staleClosed(staleID, "bafy-cid-1", sweepOldPolicy)}, sweepStates(t, f.db, staleID))
	})
}

// sweepRowJSON reads the rows query selects, each as one JSON text column,
// for an all-columns comparison.
func sweepRowJSON(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), query, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var row string
		require.NoError(t, rows.Scan(&row))
		out = append(out, row)
	}
	require.NoError(t, rows.Err())
	return out
}

// TestClassificationSweepKeepsResultsOfClosedStaleJobs: a waiting stale job
// that carries a result (a revived partial) is closed, not deleted, so its
// result and score alerts stay exactly as they were (S4).
func TestClassificationSweepKeepsResultsOfClosedStaleJobs(t *testing.T) {
	f := newSweepFixture(t)
	ctx := context.Background()
	subject := f.post(t, "result", "bafy-cid-1", classificationT0.Add(-time.Hour))
	staleID := seedRepointJob(t, f.db, repointJobSeed{
		subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusRetrying,
		attemptCount: 5, batches: 1,
	})
	var resultID int64
	require.NoError(t, f.db.QueryRowContext(ctx, `
		INSERT INTO classification_results
		    (job_id, subject_uri, subject_cid, subject_kind, community_did, author_did, model_id, policy_version,
		     probabilities, images_sent, images_skipped, partial)
		VALUES ($1, $2, 'bafy-cid-1', 'post', $3, $4, '@cf/cloudflare/clef', 'v2', '{"sexual_minors": 0.91}'::jsonb, 2, 1, TRUE)
		RETURNING id
	`, staleID, subject.uri, subject.communityDID, subject.authorDID).Scan(&resultID))
	_, err := f.db.ExecContext(ctx, `
		INSERT INTO classification_score_alerts (result_id, question_key, subject_kind) VALUES ($1, 'sexual_minors', 'post')
	`, resultID)
	require.NoError(t, err)
	const resultQuery = `SELECT row_to_json(r)::text FROM classification_results r WHERE r.job_id = $1`
	const alertQuery = `SELECT row_to_json(a)::text FROM classification_score_alerts a WHERE a.result_id = $1 ORDER BY a.id`
	resultBefore := sweepRowJSON(t, f.db, resultQuery, staleID)
	alertsBefore := sweepRowJSON(t, f.db, alertQuery, resultID)
	require.Len(t, resultBefore, 1)
	require.Len(t, alertsBefore, 1)

	f.sweep(t, 200)

	assert.Equal(t, []sweepJobState{staleClosed(staleID, "bafy-cid-1", sweepOldPolicy)}, sweepStates(t, f.db, staleID),
		"the job carrying a result is closed, not deleted")
	assert.Equal(t, resultBefore, sweepRowJSON(t, f.db, resultQuery, staleID), "the stale job's result is unchanged")
	assert.Equal(t, alertsBefore, sweepRowJSON(t, f.db, alertQuery, resultID), "the result's score alerts are unchanged")
	requireRequeued(t, f.db, subject, "bafy-cid-1")
}

// TestClassificationSweepClosesJobsOfDeletedSubjects: a stale waiting job
// whose post, comment or community row is gone is closed, and nothing is
// queued for the subject (S5).
func TestClassificationSweepClosesJobsOfDeletedSubjects(t *testing.T) {
	for _, subject := range []repointSubject{repointPost, repointComment, repointCommunity} {
		t.Run(string(subject.kind), func(t *testing.T) {
			f := newSweepFixture(t)
			staleID := seedRepointJob(t, f.db, repointJobSeed{
				subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued, batches: 1,
			})

			f.sweep(t, 200)

			states := sweepStates(t, f.db, staleID)
			require.Len(t, states, 1, "the stale job is kept")
			assert.Equal(t, classification.StatusClosed, states[0].Status)
			assert.Contains(t, []sql.NullString{
				sweepStaleEvaluation,
				{String: classification.CloseReasonNotVisible, Valid: true},
			}, states[0].CloseReason, "the job of a missing subject closes stale_evaluation or not_visible")
			assert.Zero(t, states[0].Batches, "its batches are discarded")
			assert.Empty(t, sweepJobs(t, f.db, subject, sweepCurrent), "nothing is queued for a missing subject")
			assert.Equal(t, 0, f.sweep(t, 200), "a second sweep finds nothing")
		})
	}
}

// TestClassificationSweepClosesJobsOfSoftDeletedSubjects: a post or comment
// deleted through the production soft-delete path keeps its row and CID but
// is gone for classification, so its stale job closes not_visible, keeps
// nothing in batches, and nothing is queued under the current evaluation
// (F1).
func TestClassificationSweepClosesJobsOfSoftDeletedSubjects(t *testing.T) {
	cases := []struct {
		kind       classification.SubjectKind
		softDelete func(t *testing.T, db *sql.DB, subject repointSubject)
	}{
		{classification.SubjectKindPost, func(t *testing.T, db *sql.DB, subject repointSubject) {
			require.NoError(t, NewPostRepository(db).SoftDelete(t.Context(), subject.uri))
		}},
		{classification.SubjectKindComment, func(t *testing.T, db *sql.DB, subject repointSubject) {
			require.NoError(t, NewCommentRepository(db).SoftDeleteWithReason(t.Context(), subject.uri,
				comments.DeletionReasonAuthor, subject.authorDID))
		}},
	}
	for _, tc := range cases {
		t.Run(string(tc.kind), func(t *testing.T) {
			f := newSweepFixture(t)
			subject := f.subject(t, tc.kind, "softdeleted", "bafy-cid-1")
			staleID := seedRepointJob(t, f.db, repointJobSeed{
				subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued, batches: 1,
			})
			tc.softDelete(t, f.db, subject)
			table := map[classification.SubjectKind]string{
				classification.SubjectKindPost: "posts", classification.SubjectKindComment: "comments",
			}[tc.kind]
			var kept bool
			require.NoError(t, f.db.QueryRowContext(t.Context(),
				`SELECT deleted_at IS NOT NULL AND cid = 'bafy-cid-1' FROM `+table+` WHERE uri = $1`,
				subject.uri).Scan(&kept))
			require.True(t, kept, "fixture: the soft-deleted row keeps its CID")

			f.sweep(t, 200)

			assert.Equal(t, []sweepJobState{{
				ID: staleID, RecordCID: "bafy-cid-1", Status: classification.StatusClosed,
				CloseReason: sql.NullString{String: classification.CloseReasonNotVisible, Valid: true},
				Evaluation:  sweepOldPolicy,
			}}, sweepStates(t, f.db, staleID), "the soft-deleted subject's stale job closes not_visible with its batches discarded")
			assert.Empty(t, sweepJobs(t, f.db, subject, sweepCurrent), "nothing is queued for a soft-deleted subject")
		})
	}
}

// TestClassificationSweepContinuesPastAFailingSubject: one subject whose
// re-queue fails in the database (its current CID violates a constraint, so
// its enqueue is rejected with SQLSTATE 23514) does not stop the run: the
// other subjects are re-queued and counted, the run returns no error, and
// the failing subject's transaction rolls back, leaving its stale job
// waiting for a later run (F4).
func TestClassificationSweepContinuesPastAFailingSubject(t *testing.T) {
	f := newSweepFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	poisoned := f.post(t, "apoison", "bafy-poison", classificationT0.Add(-time.Hour))
	healthy := []repointSubject{
		f.post(t, "healthy1", "bafy-cid-1", classificationT0.Add(-time.Hour)),
		f.post(t, "healthy2", "bafy-cid-2", classificationT0.Add(-time.Hour)),
		f.post(t, "healthy3", "bafy-cid-3", classificationT0.Add(-time.Hour)),
	}
	poisonedID := seedRepointJob(t, f.db, repointJobSeed{subject: poisoned, cid: "bafy-cid-0", evaluation: sweepOldPolicy, status: classification.StatusQueued})
	healthyIDs := make([]int64, 0, len(healthy))
	for _, subject := range healthy {
		healthyIDs = append(healthyIDs, seedRepointJob(t, f.db, repointJobSeed{
			subject: subject, cid: "bafy-cid-0", evaluation: sweepOldPolicy, status: classification.StatusQueued,
		}))
	}
	_, err := f.db.ExecContext(ctx, `
		ALTER TABLE classification_jobs
		ADD CONSTRAINT sweep_test_rejects_poison CHECK (record_cid <> 'bafy-poison') NOT VALID`)
	require.NoError(t, err)

	requeued, err := f.repo.RequeueStaleEvaluations(ctx, sweepCurrent, 200)

	require.NoError(t, err, "a failing subject is logged and counted, not returned")
	assert.Equal(t, 3, requeued, "the three other subjects are re-queued")
	for i, subject := range healthy {
		requireRequeued(t, f.db, subject, []string{"bafy-cid-1", "bafy-cid-2", "bafy-cid-3"}[i])
		assert.Equal(t, []sweepJobState{staleClosed(healthyIDs[i], "bafy-cid-0", sweepOldPolicy)}, sweepStates(t, f.db, healthyIDs[i]))
	}
	assert.Equal(t, []sweepJobState{{
		ID: poisonedID, RecordCID: "bafy-cid-0", Status: classification.StatusQueued, Evaluation: sweepOldPolicy,
	}}, sweepStates(t, f.db, poisonedID), "the failing subject's transaction rolls back")
	assert.Empty(t, sweepJobs(t, f.db, poisoned, sweepCurrent))
}

// runWhileHeld runs run on its own goroutine while holder is open, waits
// until a backend of this test's database is waiting on a lock or run has
// finished, then commits holder and returns whether a lock wait was seen and
// run's error.
func runWhileHeld(ctx context.Context, t *testing.T, db *sql.DB, holder *sql.Tx, run func(context.Context) error) (bool, error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	var (
		waited   bool
		finished bool
		runErr   error
	)
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for !waited && !finished {
		select {
		case runErr = <-done:
			finished = true
		case <-poll.C:
			require.NoError(t, db.QueryRowContext(ctx, `
				SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')
			`).Scan(&waited))
		case <-ctx.Done():
			require.FailNow(t, "the run neither waited on a lock nor finished")
		}
	}
	require.NoError(t, holder.Commit())
	if !finished {
		select {
		case runErr = <-done:
		case <-ctx.Done():
			require.FailNow(t, "the run did not finish after the holder committed")
		}
	}
	return waited, runErr
}

// TestClassificationSweepSerializesWithASubjectWrite: the sweep locks the
// subject row before it reads the current CID, as the consumers do, so an
// edit holding the row makes the sweep wait and the sweep then re-queues at
// the edited CID without a second current job (S6). An unchanged update
// after the sweep repoints the re-queued job.
func TestClassificationSweepSerializesWithASubjectWrite(t *testing.T) {
	t.Run("an edit holds the subject row", func(t *testing.T) {
		f := newSweepFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		subject := f.post(t, "held", "bafy-cid-1", classificationT0.Add(-time.Hour))
		staleID := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued})

		holder, err := f.db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = holder.Rollback() }()
		_, err = holder.ExecContext(ctx, `SELECT id FROM posts WHERE uri = $1 FOR UPDATE`, subject.uri)
		require.NoError(t, err)
		_, err = holder.ExecContext(ctx, `UPDATE posts SET cid = 'bafy-cid-2' WHERE uri = $1`, subject.uri)
		require.NoError(t, err)
		require.NoError(t, f.repo.EnqueueInTx(ctx, holder, classification.NewJob{
			SubjectURI: subject.uri, SubjectKind: subject.kind, RecordCID: "bafy-cid-2",
			AuthorDID: subject.authorDID, CommunityDID: subject.communityDID, Evaluation: sweepCurrent,
		}, true))

		waited, sweepErr := runWhileHeld(ctx, t, f.db, holder, func(ctx context.Context) error {
			_, err := f.repo.RequeueStaleEvaluations(ctx, sweepCurrent, 200)
			return err
		})

		require.NoError(t, sweepErr)
		assert.True(t, waited, "the sweep waits on the subject row the edit holds")
		requireRequeued(t, f.db, subject, "bafy-cid-2")
		assert.Equal(t, []sweepJobState{staleClosed(staleID, "bafy-cid-1", sweepOldPolicy)}, sweepStates(t, f.db, staleID))
	})

	t.Run("an unchanged update after the sweep", func(t *testing.T) {
		f := newSweepFixture(t)
		ctx := t.Context()
		subject := f.post(t, "after", "bafy-cid-1", classificationT0.Add(-time.Hour))
		seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued})
		f.sweep(t, 200)
		requeuedID := requireRequeued(t, f.db, subject, "bafy-cid-1")

		tx, err := f.db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		require.NoError(t, f.repo.EnqueueInTx(ctx, tx, classification.NewJob{
			SubjectURI: subject.uri, SubjectKind: subject.kind, RecordCID: "bafy-cid-2",
			AuthorDID: subject.authorDID, CommunityDID: subject.communityDID, Evaluation: sweepCurrent,
		}, false))
		require.NoError(t, tx.Commit())

		jobs := sweepJobs(t, f.db, subject, sweepCurrent)
		require.Len(t, jobs, 1, "the unchanged update adds no row")
		assert.Equal(t, requeuedID, jobs[0].ID)
		assert.Equal(t, "bafy-cid-2", jobs[0].RecordCID, "the re-queued job is repointed")
		assert.Equal(t, classification.StatusQueued, jobs[0].Status)
	})
}

// TestClassificationSweepDropsAnOldEvaluationWorkersWrites: a stale job an
// old-evaluation worker has claimed is closed by the sweep, so that worker's
// batch and result stores for it store nothing: no batch, no result, no
// alert under the old evaluation (S7). Its token usage is counted by design
// and not asserted.
func TestClassificationSweepDropsAnOldEvaluationWorkersWrites(t *testing.T) {
	f := newSweepFixture(t)
	ctx := t.Context()
	subject := f.post(t, "inflight", "bafy-cid-1", classificationT0.Add(-time.Hour))
	staleID := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued})
	claimedAt := repointDue.Add(time.Minute)
	claimed, err := f.repo.ClaimDue(ctx, sweepOldPolicy, claimedAt, 10, 5*time.Minute)
	require.NoError(t, err)
	require.Len(t, claimed, 1, "fixture: the old-evaluation worker claims the stale job")
	require.Equal(t, staleID, claimed[0].ID)

	f.sweep(t, 200)

	storedBatch, err := f.repo.StoreBatchProgress(ctx, staleID, classification.BatchProgress{
		Index: 0, ModelID: "@cf/cloudflare/clef", Probabilities: map[string]float64{"sexual_explicit": 0.2},
		ImagesSent: 4, InputTokens: 120,
	}, claimedAt)
	require.NoError(t, err)
	assert.False(t, storedBatch, "the closed job's batch is not stored")
	storedResult, err := f.repo.StoreResult(ctx, claimed[0], classification.Result{
		ModelID: "@cf/cloudflare/clef-flash", Probabilities: map[string]float64{"sexual_minors": 0.9},
		AlertQuestions: []string{"sexual_minors"},
	})
	require.NoError(t, err)
	assert.False(t, storedResult, "the closed job's result is not stored")

	assert.Equal(t, []sweepJobState{staleClosed(staleID, "bafy-cid-1", sweepOldPolicy)}, sweepStates(t, f.db, staleID))
	var results, alerts int
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT count(*) FROM classification_results WHERE subject_uri = $1`, subject.uri).Scan(&results))
	require.NoError(t, f.db.QueryRowContext(ctx, `SELECT count(*) FROM classification_score_alerts`).Scan(&alerts))
	assert.Zero(t, results, "no result is stored under the old evaluation")
	assert.Zero(t, alerts, "no score alert is raised under the old evaluation")
	requireRequeued(t, f.db, subject, "bafy-cid-1")
}

// TestClassificationSweepBypassesTheAgeLimit: a re-queued subject was
// already queued, so an old post by a bridged author on a repository with the
// text age limit is re-queued queued, not recorded closed too_old (S9). The
// control shows the limit is live for that author: an ordinary enqueue under
// the current evaluation of an equivalent unseen old post is closed too_old.
func TestClassificationSweepBypassesTheAgeLimit(t *testing.T) {
	f := newSweepFixture(t)
	ctx := t.Context()
	f.repo = NewClassificationRepository(f.db, classificationInstanceDID).
		WithAgeLimits(ageTextLimit, func() time.Time { return ageNow })
	subject := f.post(t, "bridgedold", "bafy-cid-1", ageOldCreatedAt)
	staleID := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued})

	controlURI := seedVisibilityPost(t, f.db, f.community, subject.authorDID, "bridgedcontrol", "Sweep control post", ageOldCreatedAt)
	control := repointSubject{classification.SubjectKindPost, controlURI, subject.authorDID, f.community}
	setSweepSubjectCID(t, f.db, control, "bafy-control-1")
	tx, err := f.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, f.repo.EnqueueInTx(ctx, tx, classification.NewJob{
		SubjectURI: control.uri, SubjectKind: control.kind, RecordCID: "bafy-control-1",
		AuthorDID: control.authorDID, CommunityDID: control.communityDID, Evaluation: sweepCurrent,
		CreatedAt: ageOldCreatedAt, Bridged: true,
	}, true))
	require.NoError(t, tx.Commit())
	controlJobs := sweepJobs(t, f.db, control, sweepCurrent)
	require.Len(t, controlJobs, 1, "control: the ordinary enqueue records one job")
	require.Equal(t, classification.StatusClosed, controlJobs[0].Status,
		"control: the bridged author's unseen old post is not queued by an ordinary enqueue")
	require.Equal(t, ageTooOld, controlJobs[0].CloseReason,
		"control: the bridged author's unseen old post is closed too_old by an ordinary enqueue")

	f.sweep(t, 200)

	requireRequeued(t, f.db, subject, "bafy-cid-1")
	assert.Equal(t, []sweepJobState{staleClosed(staleID, "bafy-cid-1", sweepOldPolicy)}, sweepStates(t, f.db, staleID))
}

// TestClassificationSweepDefersARepeatedlyFailingSubject: a subject whose
// re-queue keeps failing (its current CID violates a constraint) and whose
// stale rows, due first, fill a run's finder window must not starve the
// subjects behind it: repeated small runs reach and re-queue the healthy
// subject, and the failing subject's stale rows stay waiting, due later than
// before, for a later retry (G1).
func TestClassificationSweepDefersARepeatedlyFailingSubject(t *testing.T) {
	f := newSweepFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	failingDue := repointDue.Add(-time.Hour)
	poisoned := f.post(t, "defpoison", "bafy-poison", classificationT0.Add(-time.Hour))
	poisonedIDs := []int64{
		seedRepointJob(t, f.db, repointJobSeed{subject: poisoned, cid: "bafy-old-1", evaluation: sweepOldPolicy, status: classification.StatusQueued, nextAttemptAt: failingDue}),
		seedRepointJob(t, f.db, repointJobSeed{subject: poisoned, cid: "bafy-old-2", evaluation: sweepOldPolicy, status: classification.StatusRetrying, nextAttemptAt: failingDue}),
	}
	healthy := f.post(t, "defhealthy", "bafy-cid-1", classificationT0.Add(-time.Hour))
	healthyID := seedRepointJob(t, f.db, repointJobSeed{subject: healthy, cid: "bafy-cid-0", evaluation: sweepOldPolicy, status: classification.StatusQueued})
	_, err := f.db.ExecContext(ctx, `
		ALTER TABLE classification_jobs
		ADD CONSTRAINT sweep_test_rejects_poison CHECK (record_cid <> 'bafy-poison') NOT VALID`)
	require.NoError(t, err)

	// A window of two rows holds only the failing subject's two stale rows.
	requeued := 0
	for run := 0; run < 3; run++ {
		n, err := f.repo.RequeueStaleEvaluations(ctx, sweepCurrent, 2)
		require.NoError(t, err, "a failing subject is logged and counted, not returned")
		requeued += n
	}

	assert.Equal(t, 1, requeued, "repeated runs re-queue the healthy subject behind the failing one")
	requireRequeued(t, f.db, healthy, "bafy-cid-1")
	assert.Equal(t, []sweepJobState{staleClosed(healthyID, "bafy-cid-0", sweepOldPolicy)}, sweepStates(t, f.db, healthyID))

	assert.Empty(t, sweepJobs(t, f.db, poisoned, sweepCurrent), "nothing is queued for the failing subject")
	for _, row := range repointJobsByID(t, f.db, poisonedIDs) {
		assert.NotEqual(t, classification.StatusClosed, row.Status, "the failing subject's stale row %d stays waiting", row.ID)
		assert.True(t, row.NextAttemptAt.After(failingDue),
			"the failing subject's stale row %d is due later than before (was %s, now %s)", row.ID, failingDue, row.NextAttemptAt)
		var deferred bool
		require.NoError(t, f.db.QueryRowContext(ctx,
			`SELECT next_attempt_at > NOW() FROM classification_jobs WHERE id = $1`, row.ID).Scan(&deferred))
		assert.True(t, deferred, "the failing subject's stale row %d is deferred past the database's now", row.ID)
	}
}
