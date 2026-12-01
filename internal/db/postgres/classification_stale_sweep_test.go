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

// The stale-evaluation sweep (Sweep A) moves a subject's waiting work under
// an evaluation other than the current one to current. When it is safe, the
// subject's newest stale waiting job is relabeled in place: it keeps its id
// (so its queue position), status, due time, counters, last error, author
// and community, takes the current evaluation and loses its stored batches.
// Relabeling is safe when the subject is present and its author not erased,
// that job is at the subject's CURRENT CID, is due (no old-evaluation worker
// holds a live lease on it), carries no result, and the subject has no job
// under the current evaluation at its current CID and no waiting one at any
// CID. Otherwise the subject falls back to the enqueue path: it is enqueued
// at its current CID under the current evaluation, without the age limit.
// Either way every other stale waiting job of the subject is closed
// stale_evaluation (kept, never deleted, its batches discarded). A missing,
// soft-deleted or erased subject gets nothing enqueued and its stale jobs
// closed not_visible. Terminal jobs are never touched. The sweep reports
// subjects per outcome. Jobs are seeded directly so their evaluations, CIDs
// and batches are literals; every assertion reads jobs by id or by
// evaluation.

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
// and returns its subjects per outcome.
func (f *sweepFixture) sweep(t *testing.T, maxSubjects int) StaleEvaluationSweep {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	sweep, err := f.repo.RequeueStaleEvaluations(ctx, sweepCurrent, maxSubjects)
	require.NoError(t, err)
	return sweep
}

// sweepJobCarried reads what a relabeled job carries over besides its
// counters: its last error code, author and community.
func sweepJobCarried(t *testing.T, db *sql.DB, id int64) (lastErrorCode sql.NullString, authorDID, communityDID string) {
	t.Helper()
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT last_error_code, author_did, community_did FROM classification_jobs WHERE id = $1`, id).
		Scan(&lastErrorCode, &authorDID, &communityDID))
	return lastErrorCode, authorDID, communityDID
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

// TestClassificationSweepRelabelsStaleWaitingJobs: a due waiting job under a
// different policy, text model or image model, at its post's, comment's or
// community's current CID, is relabeled in place to the current evaluation:
// it keeps its id, status, due time, attempt and deferral counts, last
// error, author and community, and its stored batches are discarded (S1, S8,
// S10). An older stale waiting job of the subject at another CID is closed
// stale_evaluation with its batches discarded. The subject's terminal stale
// jobs and other subjects' jobs are untouched; a second sweep finds nothing.
func TestClassificationSweepRelabelsStaleWaitingJobs(t *testing.T) {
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
			siblingID := seedRepointJob(t, f.db, repointJobSeed{
				subject: subject, cid: "bafy-cid-02", evaluation: tc.evaluation, status: classification.StatusQueued, batches: 1,
			})
			staleID := seedRepointJob(t, f.db, repointJobSeed{
				subject: subject, cid: "bafy-cid-1", evaluation: tc.evaluation, status: tc.status,
				attemptCount: 2, deferralCount: 1, lastErrorCode: "provider_error", batches: 1,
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

			assert.Equal(t, StaleEvaluationSweep{Relabeled: 1}, f.sweep(t, 200),
				"the sweep relabels the one subject with stale waiting work")

			relabeled := []repointJobRow{{
				ID: staleID, RecordCID: "bafy-cid-1", Status: tc.status, AttemptCount: 2, DeferralCount: 1,
				NextAttemptAt: repointDue, Evaluation: sweepCurrent,
			}}
			assert.Equal(t, relabeled, sweepJobs(t, f.db, subject, sweepCurrent),
				"the newest stale job is the subject's one current job, relabeled in place with its batches discarded")
			lastErrorCode, authorDID, communityDID := sweepJobCarried(t, f.db, staleID)
			assert.Equal(t, sql.NullString{String: "provider_error", Valid: true}, lastErrorCode, "the relabeled job keeps its last error")
			assert.Equal(t, subject.authorDID, authorDID, "the relabeled job keeps its author")
			assert.Equal(t, subject.communityDID, communityDID, "the relabeled job keeps its community")
			assert.Equal(t, []sweepJobState{staleClosed(siblingID, "bafy-cid-02", tc.evaluation)},
				sweepStates(t, f.db, siblingID),
				"the older stale sibling is kept, closed stale_evaluation, with its batches discarded")
			assert.Equal(t, untouchedBefore, repointJobsByID(t, f.db, untouched),
				"terminal stale jobs and other subjects' current jobs are untouched")

			assert.Equal(t, StaleEvaluationSweep{}, f.sweep(t, 200), "a second sweep finds no stale waiting work")
			assert.Equal(t, relabeled, sweepJobs(t, f.db, subject, sweepCurrent), "a second sweep leaves the relabeled job as it was")
		})
	}
}

// TestClassificationSweepRelabelKeepsQueuePosition: a relabeled backlog job
// keeps its id, so a newer subject's current-evaluation job is still claimed
// first and the backlog job is claimed after it, as the same job.
func TestClassificationSweepRelabelKeepsQueuePosition(t *testing.T) {
	f := newSweepFixture(t)
	ctx := t.Context()
	backlog := f.post(t, "backlog", "bafy-backlog-1", classificationT0.Add(-time.Hour))
	backlogID := seedRepointJob(t, f.db, repointJobSeed{
		subject: backlog, cid: "bafy-backlog-1", evaluation: sweepOldPolicy, status: classification.StatusQueued,
	})
	fresh := f.post(t, "fresh", "bafy-fresh-1", classificationT0.Add(-time.Hour))
	freshID := seedRepointJob(t, f.db, repointJobSeed{
		subject: fresh, cid: "bafy-fresh-1", evaluation: sweepCurrent, status: classification.StatusQueued,
	})
	require.Greater(t, freshID, backlogID, "fixture: the fresh job is newer than the backlog job")

	assert.Equal(t, StaleEvaluationSweep{Relabeled: 1}, f.sweep(t, 200))
	now := databaseNow(t, f.db)

	first, err := f.repo.ClaimDue(ctx, sweepCurrent, now, 1, 5*time.Minute)
	require.NoError(t, err)
	require.Len(t, first, 1, "the first claim takes one job")
	assert.Equal(t, freshID, first[0].ID, "the fresh subject's job is claimed before the relabeled backlog job")
	second, err := f.repo.ClaimDue(ctx, sweepCurrent, now, 1, 5*time.Minute)
	require.NoError(t, err)
	require.Len(t, second, 1, "the second claim takes one job")
	assert.Equal(t, backlogID, second[0].ID, "the backlog job is claimed next, as its original stale job")
	assert.Equal(t, sweepCurrent, second[0].Evaluation, "the backlog job is claimed under the current evaluation")
}

// TestClassificationSweepRequeuesTheSubjectsCurrentCID: with stale jobs at
// several CIDs, the subject's current job is at the CID the subject's row
// holds now (S2). When that is the newest stale row's CID, that row is
// relabeled and the older one closed; otherwise (A3b) the subject is
// re-queued at its current CID and every stale job is closed.
func TestClassificationSweepRequeuesTheSubjectsCurrentCID(t *testing.T) {
	t.Run("current CID is the newer stale row's", func(t *testing.T) {
		f := newSweepFixture(t)
		subject := f.post(t, "current", "bafy-cid-2", classificationT0.Add(-time.Hour))
		older := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued})
		newer := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-2", evaluation: sweepOldPolicy, status: classification.StatusQueued, batches: 1})

		assert.Equal(t, StaleEvaluationSweep{Relabeled: 1}, f.sweep(t, 200))

		assert.Equal(t, []sweepJobState{
			staleClosed(older, "bafy-cid-1", sweepOldPolicy),
			{ID: newer, RecordCID: "bafy-cid-2", Status: classification.StatusQueued, Evaluation: sweepCurrent},
		}, sweepStates(t, f.db, older, newer), "the newer stale row is relabeled, the older one closed")
		assert.Len(t, sweepJobs(t, f.db, subject, sweepCurrent), 1, "the relabeled row is the subject's one current job")
	})

	for _, tc := range []struct {
		name       string
		currentCID string
	}{
		{"current CID is the older stale row's", "bafy-cid-1"},
		{"current CID is in no stale row", "bafy-cid-3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSweepFixture(t)
			subject := f.post(t, "current", tc.currentCID, classificationT0.Add(-time.Hour))
			older := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued})
			newer := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-2", evaluation: sweepOldPolicy, status: classification.StatusQueued, batches: 1})

			assert.Equal(t, StaleEvaluationSweep{Recreated: 1}, f.sweep(t, 200))

			currentID := requireRequeued(t, f.db, subject, tc.currentCID)
			assert.NotContains(t, []int64{older, newer}, currentID, "the current job is a new row")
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

		var heldSweep StaleEvaluationSweep
		_, sweepErr := runWhileHeld(ctx, t, f.db, holder, func(ctx context.Context) error {
			var err error
			heldSweep, err = f.repo.RequeueStaleEvaluations(ctx, sweepCurrent, 200)
			return err
		})
		require.NoError(t, sweepErr)
		assert.Equal(t, StaleEvaluationSweep{}, f.sweep(t, 200), "the held run handled the subject")

		assert.Equal(t, StaleEvaluationSweep{Relabeled: 1}, heldSweep, "the run waits for the newer row and relabels it")
		assert.Equal(t, []sweepJobState{
			staleClosed(older, "bafy-cid-1", sweepOldPolicy),
			{ID: newer, RecordCID: "bafy-cid-2", Status: classification.StatusQueued, Evaluation: sweepCurrent},
		}, sweepStates(t, f.db, older, newer), "the newer stale row is relabeled, the older one closed")
		assert.Len(t, sweepJobs(t, f.db, subject, sweepCurrent), 1, "only one current job exists")
	})

	t.Run("subjects split across runs of one subject each", func(t *testing.T) {
		f := newSweepFixture(t)
		first := f.post(t, "splitfirst", "bafy-first-3", classificationT0.Add(-time.Hour))
		second := f.post(t, "splitsecond", "bafy-second-2", classificationT0.Add(-time.Hour))
		staleIDs := map[string][]int64{
			first.uri: {
				seedRepointJob(t, f.db, repointJobSeed{subject: first, cid: "bafy-first-1", evaluation: sweepOldPolicy, status: classification.StatusQueued}),
				seedRepointJob(t, f.db, repointJobSeed{subject: first, cid: "bafy-first-2", evaluation: sweepOldPolicy, status: classification.StatusQueued}),
			},
			second.uri: {
				seedRepointJob(t, f.db, repointJobSeed{subject: second, cid: "bafy-second-1", evaluation: sweepOldPolicy, status: classification.StatusRetrying}),
			},
		}

		assert.Equal(t, StaleEvaluationSweep{Recreated: 1}, f.sweep(t, 1), "a run re-queues at most maxSubjects subjects")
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

		assert.Equal(t, StaleEvaluationSweep{Recreated: 1}, f.sweep(t, 1), "the next run re-queues the other subject")
		assert.Equal(t, StaleEvaluationSweep{}, f.sweep(t, 1), "nothing is left")

		requireRequeued(t, f.db, first, "bafy-first-3")
		requireRequeued(t, f.db, second, "bafy-second-2")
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
// that carries a result (a revived partial) is not relabeled, even at the
// subject's current CID (A3a): it is closed, not deleted, so its result and
// score alerts stay exactly as they were, and the subject is re-queued as a
// new job (S4).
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

	assert.Equal(t, StaleEvaluationSweep{Recreated: 1}, f.sweep(t, 200))

	assert.Equal(t, []sweepJobState{staleClosed(staleID, "bafy-cid-1", sweepOldPolicy)}, sweepStates(t, f.db, staleID),
		"the job carrying a result is closed, not deleted")
	assert.Equal(t, resultBefore, sweepRowJSON(t, f.db, resultQuery, staleID), "the stale job's result is unchanged")
	assert.Equal(t, alertsBefore, sweepRowJSON(t, f.db, alertQuery, resultID), "the result's score alerts are unchanged")
	assert.NotEqual(t, staleID, requireRequeued(t, f.db, subject, "bafy-cid-1"), "the subject is re-queued as a new job")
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

			assert.Equal(t, StaleEvaluationSweep{ClosedNotVisible: 1}, f.sweep(t, 200))

			states := sweepStates(t, f.db, staleID)
			require.Len(t, states, 1, "the stale job is kept")
			assert.Equal(t, classification.StatusClosed, states[0].Status)
			assert.Contains(t, []sql.NullString{
				sweepStaleEvaluation,
				{String: classification.CloseReasonNotVisible, Valid: true},
			}, states[0].CloseReason, "the job of a missing subject closes stale_evaluation or not_visible")
			assert.Zero(t, states[0].Batches, "its batches are discarded")
			assert.Empty(t, sweepJobs(t, f.db, subject, sweepCurrent), "nothing is queued for a missing subject")
			assert.Equal(t, StaleEvaluationSweep{}, f.sweep(t, 200), "a second sweep finds nothing")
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

			assert.Equal(t, StaleEvaluationSweep{ClosedNotVisible: 1}, f.sweep(t, 200))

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

	sweep, err := f.repo.RequeueStaleEvaluations(ctx, sweepCurrent, 200)

	require.NoError(t, err, "a failing subject is logged and counted, not returned")
	assert.Equal(t, StaleEvaluationSweep{Recreated: 3}, sweep, "the three other subjects are re-queued")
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
	return runWhileHeldThen(ctx, t, db, holder, run, nil)
}

// runWhileHeldThen is runWhileHeld that, once a lock wait is seen and before
// holder commits, calls whileWaiting (when not nil) to change the database
// while run is blocked.
func runWhileHeldThen(ctx context.Context, t *testing.T, db *sql.DB, holder *sql.Tx, run func(context.Context) error, whileWaiting func()) (bool, error) {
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
	if waited && whileWaiting != nil {
		whileWaiting()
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
		seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-0", evaluation: sweepOldPolicy, status: classification.StatusQueued})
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

// TestClassificationSweepLeavesASubjectWhoseStaleWorkEnded: the sweep finds
// a subject by its due stale job, then waits on the subject row an edit
// holds. While it waits, the stale job becomes terminal (an old-evaluation
// worker stores its result; that write does not take the subject row). Once
// the sweep holds the subject row the subject has no stale waiting work, so
// the sweep does nothing for it: no current-evaluation job is created or
// reopened, the terminal job is left as it is, and the subject counts under
// no outcome.
func TestClassificationSweepLeavesASubjectWhoseStaleWorkEnded(t *testing.T) {
	f := newSweepFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	subject := f.post(t, "ended", "bafy-cid-1", classificationT0.Add(-time.Hour))
	staleID := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued})

	holder, err := f.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback() }()
	_, err = holder.ExecContext(ctx, `SELECT id FROM posts WHERE uri = $1 FOR UPDATE`, subject.uri)
	require.NoError(t, err)

	var heldSweep StaleEvaluationSweep
	waited, sweepErr := runWhileHeldThen(ctx, t, f.db, holder, func(ctx context.Context) error {
		var err error
		heldSweep, err = f.repo.RequeueStaleEvaluations(ctx, sweepCurrent, 200)
		return err
	}, func() {
		_, err := f.db.ExecContext(ctx, `UPDATE classification_jobs SET status = 'classified', updated_at = NOW() WHERE id = $1`, staleID)
		require.NoError(t, err)
	})

	require.NoError(t, sweepErr)
	require.True(t, waited, "fixture: the sweep waits on the subject row the edit holds")
	assert.Empty(t, sweepJobs(t, f.db, subject, sweepCurrent),
		"no current-evaluation job is created for a subject whose stale work ended while the sweep waited")
	assert.Equal(t, StaleEvaluationSweep{}, heldSweep, "the subject counts under no outcome")
	assert.Equal(t, []sweepJobState{{
		ID: staleID, RecordCID: "bafy-cid-1", Status: classification.StatusClassified, Evaluation: sweepOldPolicy,
	}}, sweepStates(t, f.db, staleID), "the job that ended is left as it is")
}

// TestClassificationSweepClosesJobsOfErasedAuthors: a post whose author has
// been erased is gone for classification even though its row and CID remain,
// so its due stale job at the current CID is closed not_visible, not
// relabeled, and nothing is queued under the current evaluation.
func TestClassificationSweepClosesJobsOfErasedAuthors(t *testing.T) {
	f := newSweepFixture(t)
	subject := f.post(t, "erased", "bafy-cid-1", classificationT0.Add(-time.Hour))
	staleID := seedRepointJob(t, f.db, repointJobSeed{
		subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued, batches: 1,
	})
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO deleted_accounts (did) VALUES ($1)`, subject.authorDID)
	require.NoError(t, err)

	assert.Equal(t, StaleEvaluationSweep{ClosedNotVisible: 1}, f.sweep(t, 200))

	assert.Equal(t, []sweepJobState{{
		ID: staleID, RecordCID: "bafy-cid-1", Status: classification.StatusClosed,
		CloseReason: sql.NullString{String: classification.CloseReasonNotVisible, Valid: true},
		Evaluation:  sweepOldPolicy,
	}}, sweepStates(t, f.db, staleID), "the erased author's stale job closes not_visible with its batches discarded")
	assert.Empty(t, sweepJobs(t, f.db, subject, sweepCurrent), "nothing is queued for an erased author's post")
}

// TestClassificationSweepRelabelsPastTerminalCurrentJobsAtOldCIDs: a
// terminal current-evaluation job at a CID the subject has moved away from
// neither collides with the relabeled job nor is waiting, so it does not
// block relabeling the due stale job at the current CID, and it is left as
// it is.
func TestClassificationSweepRelabelsPastTerminalCurrentJobsAtOldCIDs(t *testing.T) {
	cases := []struct {
		name    string
		current repointJobSeed
	}{
		{"classified current job at an old CID", repointJobSeed{
			cid: "bafy-cid-0", evaluation: sweepCurrent, status: classification.StatusClassified,
		}},
		{"closed superseded current job at an old CID", repointJobSeed{
			cid: "bafy-cid-0", evaluation: sweepCurrent, status: classification.StatusClosed,
			closeReason: classification.CloseReasonSuperseded,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSweepFixture(t)
			subject := f.post(t, "pastterminal", "bafy-cid-1", classificationT0.Add(-time.Hour))
			currentSeed := tc.current
			currentSeed.subject = subject
			currentID := seedRepointJob(t, f.db, currentSeed)
			staleID := seedRepointJob(t, f.db, repointJobSeed{
				subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued, batches: 1,
			})
			currentBefore := repointJobsByID(t, f.db, []int64{currentID})

			assert.Equal(t, StaleEvaluationSweep{Relabeled: 1}, f.sweep(t, 200))

			assert.Equal(t, []repointJobRow{
				currentBefore[0],
				{ID: staleID, RecordCID: "bafy-cid-1", Status: classification.StatusQueued, NextAttemptAt: repointDue, Evaluation: sweepCurrent},
			}, sweepJobs(t, f.db, subject, sweepCurrent),
				"the stale job is relabeled in place and the terminal current job at the old CID is untouched")
		})
	}
}

// TestClassificationSweepDropsAnOldEvaluationWorkersWrites: a stale job at
// the subject's current CID that an old-evaluation worker has claimed (its
// lease runs past the database's now) is not relabeled out from under the
// worker (A3d). The subject is found through an older stale sibling that is
// due; the sweep closes both stale jobs and re-queues the subject as a new
// job, so the worker's batch and result stores store nothing: no batch, no
// result, no alert under the old evaluation (S7). Its token usage is counted
// by design and not asserted.
func TestClassificationSweepDropsAnOldEvaluationWorkersWrites(t *testing.T) {
	f := newSweepFixture(t)
	ctx := t.Context()
	subject := f.post(t, "inflight", "bafy-cid-1", classificationT0.Add(-time.Hour))
	siblingID := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-0", evaluation: sweepOldPolicy, status: classification.StatusQueued})
	staleID := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued})
	claimedAt := databaseNow(t, f.db)
	claimed, err := f.repo.ClaimDue(ctx, sweepOldPolicy, claimedAt, 1, 5*time.Minute)
	require.NoError(t, err)
	require.Len(t, claimed, 1, "fixture: the old-evaluation worker claims one stale job")
	require.Equal(t, staleID, claimed[0].ID, "fixture: the old-evaluation worker claims the newest stale job")

	assert.Equal(t, StaleEvaluationSweep{Recreated: 1}, f.sweep(t, 200))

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

	assert.Equal(t, []sweepJobState{
		staleClosed(siblingID, "bafy-cid-0", sweepOldPolicy),
		staleClosed(staleID, "bafy-cid-1", sweepOldPolicy),
	}, sweepStates(t, f.db, siblingID, staleID), "both stale jobs are closed, the claimed one included")
	var results, alerts int
	require.NoError(t, f.db.QueryRowContext(ctx,
		`SELECT count(*) FROM classification_results WHERE subject_uri = $1`, subject.uri).Scan(&results))
	require.NoError(t, f.db.QueryRowContext(ctx, `SELECT count(*) FROM classification_score_alerts`).Scan(&alerts))
	assert.Zero(t, results, "no result is stored under the old evaluation")
	assert.Zero(t, alerts, "no score alert is raised under the old evaluation")
	assert.NotEqual(t, staleID, requireRequeued(t, f.db, subject, "bafy-cid-1"), "the subject is re-queued as a new job")
}

// TestClassificationSweepBypassesTheAgeLimit: a re-queued subject was
// already queued, so an old post by a bridged author on a repository with the
// text age limit is re-queued queued, not recorded closed too_old (S9). Its
// stale job is at an older CID, so the subject takes the enqueue path. The
// control shows the limit is live for that author: an ordinary enqueue under
// the current evaluation of an equivalent unseen old post is closed too_old.
func TestClassificationSweepBypassesTheAgeLimit(t *testing.T) {
	f := newSweepFixture(t)
	ctx := t.Context()
	f.repo = NewClassificationRepository(f.db, classificationInstanceDID).
		WithAgeLimits(ageTextLimit, func() time.Time { return ageNow })
	subject := f.post(t, "bridgedold", "bafy-cid-1", ageOldCreatedAt)
	staleID := seedRepointJob(t, f.db, repointJobSeed{subject: subject, cid: "bafy-cid-0", evaluation: sweepOldPolicy, status: classification.StatusQueued})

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

	assert.Equal(t, StaleEvaluationSweep{Recreated: 1}, f.sweep(t, 200))

	requireRequeued(t, f.db, subject, "bafy-cid-1")
	assert.Equal(t, []sweepJobState{staleClosed(staleID, "bafy-cid-0", sweepOldPolicy)}, sweepStates(t, f.db, staleID))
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
	var total StaleEvaluationSweep
	for run := 0; run < 3; run++ {
		sweep, err := f.repo.RequeueStaleEvaluations(ctx, sweepCurrent, 2)
		require.NoError(t, err, "a failing subject is logged and counted, not returned")
		total.Relabeled += sweep.Relabeled
		total.Recreated += sweep.Recreated
		total.ClosedNotVisible += sweep.ClosedNotVisible
	}

	assert.Equal(t, StaleEvaluationSweep{Recreated: 1}, total, "repeated runs re-queue the healthy subject behind the failing one")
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

// TestClassificationSweepRecreatesWhenRelabelingIsUnsafe: a due stale job at
// the subject's current CID is not relabeled when the subject already has a
// job under the current evaluation at that CID (relabeling would collide
// with it) or a waiting one at another CID (relabeling would leave two
// waiting current jobs). The subject takes the enqueue path instead (A3c,
// A3e, A3f): the stale job is closed stale_evaluation, the current job is
// what the enqueue path makes of it, and the subject counts as re-created.
func TestClassificationSweepRecreatesWhenRelabelingIsUnsafe(t *testing.T) {
	cases := []struct {
		name    string
		current repointJobSeed
		check   func(t *testing.T, f *sweepFixture, subject repointSubject, currentID int64, currentBefore []repointJobRow)
	}{
		{
			name:    "queued current job at the current CID is reused",
			current: repointJobSeed{cid: "bafy-cid-1", evaluation: sweepCurrent, status: classification.StatusQueued, batches: 1},
			check: func(t *testing.T, f *sweepFixture, subject repointSubject, currentID int64, currentBefore []repointJobRow) {
				assert.Equal(t, currentBefore, sweepJobs(t, f.db, subject, sweepCurrent),
					"the waiting current job is untouched and is the subject's one current job")
			},
		},
		{
			name: "closed current job at the current CID is reopened",
			current: repointJobSeed{
				cid: "bafy-cid-1", evaluation: sweepCurrent, status: classification.StatusClosed,
				closeReason: classification.CloseReasonSuperseded, attemptCount: 3, deferralCount: 2,
			},
			check: func(t *testing.T, f *sweepFixture, subject repointSubject, currentID int64, currentBefore []repointJobRow) {
				assert.Equal(t, currentID, requireRequeued(t, f.db, subject, "bafy-cid-1"),
					"the closed current job is reopened in place, not duplicated")
			},
		},
		{
			name:    "queued current job at an older CID is superseded",
			current: repointJobSeed{cid: "bafy-cid-0", evaluation: sweepCurrent, status: classification.StatusQueued, batches: 1},
			check: func(t *testing.T, f *sweepFixture, subject repointSubject, currentID int64, currentBefore []repointJobRow) {
				jobs := sweepJobs(t, f.db, subject, sweepCurrent)
				require.Len(t, jobs, 2, "the subject has the superseded current job and one new one")
				assert.Equal(t, repointJobRow{
					ID: currentID, RecordCID: "bafy-cid-0", Status: classification.StatusClosed,
					NextAttemptAt: repointDue, CloseReason: sql.NullString{String: classification.CloseReasonSuperseded, Valid: true},
					Evaluation: sweepCurrent,
				}, jobs[0], "the current job at the older CID is closed superseded with its batches discarded")
				assert.Equal(t, classification.StatusQueued, jobs[1].Status, "the one waiting current job is queued")
				assert.Equal(t, "bafy-cid-1", jobs[1].RecordCID, "the one waiting current job is at the current CID")
			},
		},
		{
			name:    "classified current job at the current CID is kept",
			current: repointJobSeed{cid: "bafy-cid-1", evaluation: sweepCurrent, status: classification.StatusClassified},
			check: func(t *testing.T, f *sweepFixture, subject repointSubject, currentID int64, currentBefore []repointJobRow) {
				assert.Equal(t, currentBefore, sweepJobs(t, f.db, subject, sweepCurrent),
					"the classified job is untouched and no waiting current job is added")
			},
		},
		{
			name:    "failed current job at the current CID is kept",
			current: repointJobSeed{cid: "bafy-cid-1", evaluation: sweepCurrent, status: classification.StatusFailed, attemptCount: 5},
			check: func(t *testing.T, f *sweepFixture, subject repointSubject, currentID int64, currentBefore []repointJobRow) {
				assert.Equal(t, currentBefore, sweepJobs(t, f.db, subject, sweepCurrent),
					"the failed job is untouched and no waiting current job is added")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSweepFixture(t)
			subject := f.post(t, "unsafe", "bafy-cid-1", classificationT0.Add(-time.Hour))
			currentSeed := tc.current
			currentSeed.subject = subject
			currentID := seedRepointJob(t, f.db, currentSeed)
			staleID := seedRepointJob(t, f.db, repointJobSeed{
				subject: subject, cid: "bafy-cid-1", evaluation: sweepOldPolicy, status: classification.StatusQueued, batches: 1,
			})
			currentBefore := repointJobsByID(t, f.db, []int64{currentID})

			assert.Equal(t, StaleEvaluationSweep{Recreated: 1}, f.sweep(t, 200))

			assert.Equal(t, []sweepJobState{staleClosed(staleID, "bafy-cid-1", sweepOldPolicy)}, sweepStates(t, f.db, staleID),
				"the stale job is closed stale_evaluation with its batches discarded, not relabeled")
			tc.check(t, f, subject, currentID, currentBefore)
		})
	}
}

// TestClassificationSweepRollsBackAFailedRelabel: when a subject's
// transaction fails after its newest stale job was chosen for relabeling (here
// closing its older stale sibling violates a constraint), the relabel rolls
// back: the job keeps its old evaluation and its stored batch, the subject is
// counted under no outcome, and its stale jobs are deferred past the
// database's now. Another subject in the same run is still relabeled (A6).
func TestClassificationSweepRollsBackAFailedRelabel(t *testing.T) {
	f := newSweepFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	failing := f.post(t, "relabelpoison", "bafy-rollback-1", classificationT0.Add(-time.Hour))
	siblingID := seedRepointJob(t, f.db, repointJobSeed{
		subject: failing, cid: "bafy-rollback-sibling", evaluation: sweepOldPolicy, status: classification.StatusQueued,
	})
	candidateID := seedRepointJob(t, f.db, repointJobSeed{
		subject: failing, cid: "bafy-rollback-1", evaluation: sweepOldPolicy, status: classification.StatusQueued, batches: 1,
	})
	healthy := f.post(t, "relabelhealthy", "bafy-healthy-1", classificationT0.Add(-time.Hour))
	healthyID := seedRepointJob(t, f.db, repointJobSeed{
		subject: healthy, cid: "bafy-healthy-1", evaluation: sweepOldPolicy, status: classification.StatusQueued,
	})
	_, err := f.db.ExecContext(ctx, `
		ALTER TABLE classification_jobs
		ADD CONSTRAINT sweep_test_rejects_sibling_close
		CHECK (close_reason IS DISTINCT FROM 'stale_evaluation' OR record_cid <> 'bafy-rollback-sibling') NOT VALID`)
	require.NoError(t, err)

	sweep, err := f.repo.RequeueStaleEvaluations(ctx, sweepCurrent, 200)

	require.NoError(t, err, "a failing subject is logged and counted, not returned")
	assert.Equal(t, StaleEvaluationSweep{Relabeled: 1}, sweep, "only the healthy subject is counted")
	assert.Equal(t, []sweepJobState{
		{ID: siblingID, RecordCID: "bafy-rollback-sibling", Status: classification.StatusQueued, Evaluation: sweepOldPolicy},
		{ID: candidateID, RecordCID: "bafy-rollback-1", Status: classification.StatusQueued, Batches: 1, Evaluation: sweepOldPolicy},
	}, sweepStates(t, f.db, siblingID, candidateID), "the failed relabel rolls back: old evaluation and stored batch kept")
	assert.Empty(t, sweepJobs(t, f.db, failing, sweepCurrent), "the failing subject has no current job")
	for _, id := range []int64{siblingID, candidateID} {
		var deferred bool
		require.NoError(t, f.db.QueryRowContext(ctx,
			`SELECT next_attempt_at > NOW() FROM classification_jobs WHERE id = $1`, id).Scan(&deferred))
		assert.True(t, deferred, "the failing subject's stale job %d is deferred past the database's now", id)
	}
	assert.Equal(t, []repointJobRow{{
		ID: healthyID, RecordCID: "bafy-healthy-1", Status: classification.StatusQueued,
		NextAttemptAt: repointDue, Evaluation: sweepCurrent,
	}}, sweepJobs(t, f.db, healthy, sweepCurrent), "the healthy subject's stale job is relabeled in the same run")
}
