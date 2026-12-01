//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"Coves/internal/core/classification"
	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The enqueue repoint suite: an update that leaves the classified fields
// unchanged moves the subject's pending job to the new CID instead of adding
// a row; an update that changes them adds the new job and closes the older
// pending ones as superseded. Jobs are seeded directly so their counters,
// due times and batches are known literals.

// repointEvaluation is the evaluation every enqueue in this suite runs under.
var repointEvaluation = classification.Evaluation{
	PolicyVersion: "v1",
	TextModelID:   "@cf/cloudflare/clef-flash",
	ImageModelID:  "@cf/cloudflare/clef",
}

// repointDue is the seeded jobs' next_attempt_at: their queue position.
var repointDue = time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC)

const (
	repointAuthorDID    = "did:plc:repointauthor"
	repointCommunityDID = "did:plc:repointcommunity"
	repointPostURI      = "at://did:plc:repointauthor/social.coves.community.post/repointpost"
	repointCommentURI   = "at://did:plc:repointauthor/social.coves.community.comment/repointcomment"
	repointOtherPostURI = "at://did:plc:repointauthor/social.coves.community.post/repointother"
)

// repointSubject is one subject an enqueue targets.
type repointSubject struct {
	kind         classification.SubjectKind
	uri          string
	authorDID    string
	communityDID string
}

var (
	repointPost      = repointSubject{classification.SubjectKindPost, repointPostURI, repointAuthorDID, repointCommunityDID}
	repointComment   = repointSubject{classification.SubjectKindComment, repointCommentURI, repointAuthorDID, repointCommunityDID}
	repointCommunity = repointSubject{classification.SubjectKindCommunity, repointCommunityDID, repointCommunityDID, repointCommunityDID}
)

// repointJobSeed is one job inserted directly. Zero evaluation means
// repointEvaluation; zero nextAttemptAt means repointDue; empty
// lastErrorCode means none.
type repointJobSeed struct {
	subject       repointSubject
	cid           string
	evaluation    classification.Evaluation
	status        string
	attemptCount  int
	deferralCount int
	nextAttemptAt time.Time
	closeReason   string
	lastErrorCode string
	batches       int
}

// repointJobRow is a job as stored, with its stored batch count.
type repointJobRow struct {
	ID            int64
	RecordCID     string
	Status        string
	AttemptCount  int
	DeferralCount int
	NextAttemptAt time.Time
	CloseReason   sql.NullString
	Evaluation    classification.Evaluation
	Batches       int
}

// seedRepointJob inserts seed's job with seed.batches stored image batches
// and returns its id.
func seedRepointJob(t *testing.T, db *sql.DB, seed repointJobSeed) int64 {
	t.Helper()
	evaluation := seed.evaluation
	if evaluation == (classification.Evaluation{}) {
		evaluation = repointEvaluation
	}
	nextAttemptAt := seed.nextAttemptAt
	if nextAttemptAt.IsZero() {
		nextAttemptAt = repointDue
	}
	closeReason := sql.NullString{String: seed.closeReason, Valid: seed.closeReason != ""}
	lastErrorCode := sql.NullString{String: seed.lastErrorCode, Valid: seed.lastErrorCode != ""}
	ctx := context.Background()
	var id int64
	require.NoError(t, db.QueryRowContext(ctx, `
		INSERT INTO classification_jobs
		    (subject_uri, subject_kind, record_cid, policy_version, text_model_id, image_model_id,
		     status, attempt_count, deferral_count, next_attempt_at, close_reason, author_did, community_did,
		     last_error_code)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		RETURNING id
	`, seed.subject.uri, string(seed.subject.kind), seed.cid,
		evaluation.PolicyVersion, evaluation.TextModelID, evaluation.ImageModelID,
		seed.status, seed.attemptCount, seed.deferralCount, nextAttemptAt, closeReason,
		seed.subject.authorDID, seed.subject.communityDID, lastErrorCode).Scan(&id), "seeding job %s at %s", seed.subject.uri, seed.cid)
	for index := 0; index < seed.batches; index++ {
		_, err := db.ExecContext(ctx, `
			INSERT INTO classification_job_batches (job_id, batch_index, model_id, probabilities, images_sent, images_skipped)
			VALUES ($1, $2, '@cf/cloudflare/clef', '{"sexual_explicit": 0.11}'::jsonb, 4, 0)
		`, id, index)
		require.NoError(t, err)
	}
	return id
}

// repointJobsWhere reads the jobs matching where (over classification_jobs
// j), ordered by id.
func repointJobsWhere(t *testing.T, db *sql.DB, where string, args ...any) []repointJobRow {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `
		SELECT j.id, j.record_cid, j.status, j.attempt_count, j.deferral_count, j.next_attempt_at, j.close_reason,
		       j.policy_version, j.text_model_id, j.image_model_id,
		       (SELECT count(*) FROM classification_job_batches b WHERE b.job_id = j.id)
		FROM classification_jobs j
		WHERE `+where+`
		ORDER BY j.id
	`, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var jobs []repointJobRow
	for rows.Next() {
		var row repointJobRow
		require.NoError(t, rows.Scan(&row.ID, &row.RecordCID, &row.Status, &row.AttemptCount, &row.DeferralCount,
			&row.NextAttemptAt, &row.CloseReason,
			&row.Evaluation.PolicyVersion, &row.Evaluation.TextModelID, &row.Evaluation.ImageModelID, &row.Batches))
		row.NextAttemptAt = row.NextAttemptAt.UTC()
		jobs = append(jobs, row)
	}
	require.NoError(t, rows.Err())
	return jobs
}

// repointSubjectJobs reads subject's jobs under repointEvaluation, by id.
func repointSubjectJobs(t *testing.T, db *sql.DB, subject repointSubject) []repointJobRow {
	t.Helper()
	return repointJobsWhere(t, db,
		`j.subject_uri = $1 AND j.policy_version = $2 AND j.text_model_id = $3 AND j.image_model_id = $4`,
		subject.uri, repointEvaluation.PolicyVersion, repointEvaluation.TextModelID, repointEvaluation.ImageModelID)
}

// repointJobsByID reads the jobs ids, by id.
func repointJobsByID(t *testing.T, db *sql.DB, ids []int64) []repointJobRow {
	t.Helper()
	return repointJobsWhere(t, db, `j.id = ANY($1)`, pq.Array(ids))
}

// seedRepointSentinels seeds the jobs an enqueue for subject must not touch:
// another subject's queued job, and subject's queued jobs at cid under
// evaluations differing in policy version, text model and image model. Each
// has a stored batch. It returns their ids.
func seedRepointSentinels(t *testing.T, db *sql.DB, subject repointSubject, cid string) []int64 {
	t.Helper()
	other := repointSubject{classification.SubjectKindPost, repointOtherPostURI, repointAuthorDID, repointCommunityDID}
	otherPolicy := repointEvaluation
	otherPolicy.PolicyVersion = "v2"
	otherText := repointEvaluation
	otherText.TextModelID = "@cf/test/other-text"
	otherImage := repointEvaluation
	otherImage.ImageModelID = "@cf/test/other-image"
	return []int64{
		seedRepointJob(t, db, repointJobSeed{subject: other, cid: cid, status: classification.StatusQueued, batches: 1}),
		seedRepointJob(t, db, repointJobSeed{subject: subject, cid: cid, evaluation: otherPolicy, status: classification.StatusQueued, batches: 1}),
		seedRepointJob(t, db, repointJobSeed{subject: subject, cid: cid, evaluation: otherText, status: classification.StatusQueued, batches: 1}),
		seedRepointJob(t, db, repointJobSeed{subject: subject, cid: cid, evaluation: otherImage, status: classification.StatusQueued, batches: 1}),
	}
}

// repointEnqueue runs enqueue for subject at cid in a transaction on db,
// then commits it, or rolls it back when commit is false. A community goes
// through the community repository's wrapper.
func repointEnqueue(t *testing.T, db *sql.DB, subject repointSubject, cid string, classifiedFieldsChanged, commit bool) {
	t.Helper()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	if subject.kind == classification.SubjectKindCommunity {
		evaluation := repointEvaluation
		restriction := accountRestriction{communityClassification: &evaluation}
		err = restriction.enqueueCommunityClassificationTx(ctx, tx, subject.uri, cid, classifiedFieldsChanged)
	} else {
		repo := NewClassificationRepository(db, classificationInstanceDID)
		err = repo.EnqueueInTx(ctx, tx, classification.NewJob{
			SubjectURI:   subject.uri,
			SubjectKind:  subject.kind,
			RecordCID:    cid,
			AuthorDID:    subject.authorDID,
			CommunityDID: subject.communityDID,
			Evaluation:   repointEvaluation,
		}, classifiedFieldsChanged)
	}
	require.NoError(t, err)
	if commit {
		require.NoError(t, tx.Commit())
	} else {
		require.NoError(t, tx.Rollback())
	}
}

var repointSuperseded = sql.NullString{String: classification.CloseReasonSuperseded, Valid: true}

// TestClassificationEnqueueRepointsPendingJob: an unchanged update repoints
// the subject's pending job to the new CID, keeping its id, status,
// counters, queue position and stored batches, and adds no row (B1). Jobs
// of other subjects and other evaluations are untouched. A rolled-back
// enqueue leaves the job at its old CID.
func TestClassificationEnqueueRepointsPendingJob(t *testing.T) {
	cases := []struct {
		name    string
		subject repointSubject
		status  string
	}{
		{"queued post", repointPost, classification.StatusQueued},
		{"queued comment", repointComment, classification.StatusQueued},
		{"queued community", repointCommunity, classification.StatusQueued},
		{"retrying post", repointPost, classification.StatusRetrying},
		{"deferred post", repointPost, classification.StatusDeferred},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := testkit.DB(t)
			id := seedRepointJob(t, db, repointJobSeed{
				subject: tc.subject, cid: "bafy-cid-1", status: tc.status,
				attemptCount: 2, deferralCount: 1, batches: 1,
			})
			sentinels := seedRepointSentinels(t, db, tc.subject, "bafy-cid-1")
			sentinelsBefore := repointJobsByID(t, db, sentinels)

			repointEnqueue(t, db, tc.subject, "bafy-cid-2", false, true)

			assert.Equal(t, []repointJobRow{{
				ID: id, RecordCID: "bafy-cid-2", Status: tc.status, AttemptCount: 2, DeferralCount: 1,
				NextAttemptAt: repointDue, Evaluation: repointEvaluation, Batches: 1,
			}}, repointSubjectJobs(t, db, tc.subject),
				"the pending job moves to the new CID with its state and batches, and no row is added")
			assert.Equal(t, sentinelsBefore, repointJobsByID(t, db, sentinels),
				"other subjects' and other evaluations' jobs are untouched")
		})
	}

	t.Run("rolled back", func(t *testing.T) {
		db := testkit.DB(t)
		id := seedRepointJob(t, db, repointJobSeed{
			subject: repointPost, cid: "bafy-cid-1", status: classification.StatusQueued,
			attemptCount: 2, deferralCount: 1, batches: 1,
		})

		repointEnqueue(t, db, repointPost, "bafy-cid-2", false, false)

		assert.Equal(t, []repointJobRow{{
			ID: id, RecordCID: "bafy-cid-1", Status: classification.StatusQueued, AttemptCount: 2, DeferralCount: 1,
			NextAttemptAt: repointDue, Evaluation: repointEvaluation, Batches: 1,
		}}, repointSubjectJobs(t, db, repointPost), "a rolled-back repoint leaves the job at its old CID")
	})
}

// TestClassificationEnqueueReplayClosesTheOtherPendingJobs: an enqueue for a
// CID the subject already has a job at, under the same evaluation, makes
// that CID current, whether or not the fields changed (B2, F1). The
// subject's other pending jobs are closed superseded with their batches
// deleted; the job at the CID is left as it is, unless it was closed, when
// it is reopened (below). A job at the CID under another evaluation is no
// replay: the pending job is repointed (T2).
func TestClassificationEnqueueReplayClosesTheOtherPendingJobs(t *testing.T) {
	type seeded struct{ old, target int64 }
	cases := []struct {
		name                    string
		seeds                   []repointJobSeed
		classifiedFieldsChanged bool
		want                    func(ids []int64) []repointJobRow
	}{
		{
			name: "pending job already at the CID",
			seeds: []repointJobSeed{
				{subject: repointPost, cid: "bafy-cid-2", status: classification.StatusQueued, attemptCount: 1, batches: 1},
			},
			want: func(ids []int64) []repointJobRow {
				return []repointJobRow{{
					ID: ids[0], RecordCID: "bafy-cid-2", Status: classification.StatusQueued, AttemptCount: 1,
					NextAttemptAt: repointDue, Evaluation: repointEvaluation, Batches: 1,
				}}
			},
		},
		{
			name: "pending jobs at the old and the new CID",
			seeds: []repointJobSeed{
				{subject: repointPost, cid: "bafy-cid-1", status: classification.StatusQueued, batches: 1},
				{subject: repointPost, cid: "bafy-cid-2", status: classification.StatusQueued, attemptCount: 1, batches: 1},
			},
			want: func(ids []int64) []repointJobRow {
				return []repointJobRow{
					{
						ID: ids[0], RecordCID: "bafy-cid-1", Status: classification.StatusClosed,
						NextAttemptAt: repointDue, CloseReason: repointSuperseded, Evaluation: repointEvaluation,
					},
					{
						ID: ids[1], RecordCID: "bafy-cid-2", Status: classification.StatusQueued, AttemptCount: 1,
						NextAttemptAt: repointDue, Evaluation: repointEvaluation, Batches: 1,
					},
				}
			},
		},
		{
			name: "unchanged with a pending job and a classified job at the CID",
			seeds: []repointJobSeed{
				{subject: repointPost, cid: "bafy-cid-1", status: classification.StatusQueued, attemptCount: 1, batches: 1},
				{subject: repointPost, cid: "bafy-cid-2", status: classification.StatusClassified},
			},
			want: pendingClosedTargetKept(classification.StatusClassified),
		},
		{
			name: "changed with a pending job and a classified job at the CID",
			seeds: []repointJobSeed{
				{subject: repointPost, cid: "bafy-cid-1", status: classification.StatusQueued, attemptCount: 1, batches: 1},
				{subject: repointPost, cid: "bafy-cid-2", status: classification.StatusClassified},
			},
			classifiedFieldsChanged: true,
			want:                    pendingClosedTargetKept(classification.StatusClassified),
		},
		{
			name: "unchanged with a pending job and a failed job at the CID",
			seeds: []repointJobSeed{
				{subject: repointPost, cid: "bafy-cid-1", status: classification.StatusQueued, attemptCount: 1, batches: 1},
				{subject: repointPost, cid: "bafy-cid-2", status: classification.StatusFailed},
			},
			want: pendingClosedTargetKept(classification.StatusFailed),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := testkit.DB(t)
			var ids []int64
			for _, seed := range tc.seeds {
				ids = append(ids, seedRepointJob(t, db, seed))
			}

			repointEnqueue(t, db, repointPost, "bafy-cid-2", tc.classifiedFieldsChanged, true)

			assert.Equal(t, tc.want(ids), repointSubjectJobs(t, db, repointPost),
				"the job at the CID is kept and the other pending job is closed superseded with its batches deleted")
		})
	}

	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("closed superseded job at the CID, changed=%t", changed), func(t *testing.T) {
			db := testkit.DB(t)
			ctx := context.Background()
			ids := seeded{
				old: seedRepointJob(t, db, repointJobSeed{
					subject: repointPost, cid: "bafy-cid-1", status: classification.StatusQueued, attemptCount: 1, batches: 1,
				}),
				target: seedRepointJob(t, db, repointJobSeed{
					subject: repointPost, cid: "bafy-cid-2", status: classification.StatusClosed,
					attemptCount: 3, deferralCount: 2, closeReason: classification.CloseReasonSuperseded,
				}),
			}
			_, err := db.ExecContext(ctx,
				`UPDATE classification_jobs SET last_error_code = 'provider_error' WHERE id = $1`, ids.target)
			require.NoError(t, err)
			var before time.Time
			require.NoError(t, db.QueryRowContext(ctx, `SELECT now()`).Scan(&before))

			repointEnqueue(t, db, repointPost, "bafy-cid-2", changed, true)

			var after time.Time
			require.NoError(t, db.QueryRowContext(ctx, `SELECT now()`).Scan(&after))
			jobs := repointSubjectJobs(t, db, repointPost)
			require.Len(t, jobs, 2, "the enqueue adds no row")
			assert.Equal(t, repointJobRow{
				ID: ids.old, RecordCID: "bafy-cid-1", Status: classification.StatusClosed, AttemptCount: 1,
				NextAttemptAt: repointDue, CloseReason: repointSuperseded, Evaluation: repointEvaluation,
			}, jobs[0], "the other pending job is closed superseded with its batches deleted")
			reopened := jobs[1]
			assert.Equal(t, ids.target, reopened.ID)
			assert.Equal(t, "bafy-cid-2", reopened.RecordCID)
			assert.Equal(t, classification.StatusQueued, reopened.Status, "the closed job at the CID is reopened")
			assert.False(t, reopened.CloseReason.Valid, "the reopened job has no close reason")
			assert.Zero(t, reopened.AttemptCount, "the reopened job's attempts restart")
			assert.Zero(t, reopened.DeferralCount, "the reopened job's deferrals restart")
			assert.False(t, reopened.NextAttemptAt.Before(before.UTC()), "the reopened job is due from the enqueue on")
			assert.False(t, reopened.NextAttemptAt.After(after.UTC()), "the reopened job is due now")
			var lastErrorCode sql.NullString
			require.NoError(t, db.QueryRowContext(ctx,
				`SELECT last_error_code FROM classification_jobs WHERE id = $1`, ids.target).Scan(&lastErrorCode))
			assert.False(t, lastErrorCode.Valid, "the reopened job has no last error")
		})
	}

	t.Run("job at the CID under another evaluation", func(t *testing.T) {
		db := testkit.DB(t)
		otherPolicy := repointEvaluation
		otherPolicy.PolicyVersion = "v2"
		otherID := seedRepointJob(t, db, repointJobSeed{
			subject: repointPost, cid: "bafy-cid-2", evaluation: otherPolicy, status: classification.StatusQueued, batches: 1,
		})
		otherBefore := repointJobsByID(t, db, []int64{otherID})
		pendingID := seedRepointJob(t, db, repointJobSeed{
			subject: repointPost, cid: "bafy-cid-1", status: classification.StatusQueued, attemptCount: 1, batches: 1,
		})

		repointEnqueue(t, db, repointPost, "bafy-cid-2", false, true)

		assert.Equal(t, []repointJobRow{{
			ID: pendingID, RecordCID: "bafy-cid-2", Status: classification.StatusQueued, AttemptCount: 1,
			NextAttemptAt: repointDue, Evaluation: repointEvaluation, Batches: 1,
		}}, repointSubjectJobs(t, db, repointPost), "the pending job is repointed: another evaluation's job is no replay")
		assert.Equal(t, otherBefore, repointJobsByID(t, db, []int64{otherID}), "the other evaluation's job is untouched")
	})
}

// pendingClosedTargetKept is the outcome of a replay over a pending job at
// bafy-cid-1 (ids[0], one attempt) and a terminal job in status at
// bafy-cid-2 (ids[1]): the pending job closed superseded with its batches
// deleted, the terminal job as it was.
func pendingClosedTargetKept(status string) func(ids []int64) []repointJobRow {
	return func(ids []int64) []repointJobRow {
		return []repointJobRow{
			{
				ID: ids[0], RecordCID: "bafy-cid-1", Status: classification.StatusClosed, AttemptCount: 1,
				NextAttemptAt: repointDue, CloseReason: repointSuperseded, Evaluation: repointEvaluation,
			},
			{
				ID: ids[1], RecordCID: "bafy-cid-2", Status: status,
				NextAttemptAt: repointDue, Evaluation: repointEvaluation,
			},
		}
	}
}

// TestClassificationEnqueueChangedSupersedesPendingJobs: a changed update
// adds the new job and, in the same transaction, closes the subject's older
// pending job as superseded and deletes its batches; a classified job and
// other subjects' and evaluations' jobs are untouched (B3). A rolled-back
// enqueue leaves the pending job and its batches as they were.
func TestClassificationEnqueueChangedSupersedesPendingJobs(t *testing.T) {
	seed := func(t *testing.T, db *sql.DB) (classifiedID, pendingID int64) {
		classifiedID = seedRepointJob(t, db, repointJobSeed{subject: repointPost, cid: "bafy-cid-0", status: classification.StatusClassified})
		pendingID = seedRepointJob(t, db, repointJobSeed{
			subject: repointPost, cid: "bafy-cid-1", status: classification.StatusQueued, attemptCount: 1, batches: 2,
		})
		return classifiedID, pendingID
	}

	t.Run("committed", func(t *testing.T) {
		db := testkit.DB(t)
		classifiedID, pendingID := seed(t, db)
		sentinels := seedRepointSentinels(t, db, repointPost, "bafy-cid-1")
		sentinelsBefore := repointJobsByID(t, db, sentinels)

		repointEnqueue(t, db, repointPost, "bafy-cid-2", true, true)

		jobs := repointSubjectJobs(t, db, repointPost)
		require.Len(t, jobs, 3, "the changed update adds one job")
		assert.Equal(t, repointJobRow{
			ID: classifiedID, RecordCID: "bafy-cid-0", Status: classification.StatusClassified,
			NextAttemptAt: repointDue, Evaluation: repointEvaluation,
		}, jobs[0], "the classified job is untouched")
		assert.Equal(t, repointJobRow{
			ID: pendingID, RecordCID: "bafy-cid-1", Status: classification.StatusClosed, AttemptCount: 1,
			NextAttemptAt: repointDue, CloseReason: repointSuperseded, Evaluation: repointEvaluation,
		}, jobs[1], "the older pending job is closed superseded and its batches are deleted")
		assert.Equal(t, "bafy-cid-2", jobs[2].RecordCID)
		assert.Equal(t, classification.StatusQueued, jobs[2].Status, "the new job is queued")
		assert.Equal(t, sentinelsBefore, repointJobsByID(t, db, sentinels),
			"other subjects' and other evaluations' jobs are untouched")
	})

	t.Run("rolled back", func(t *testing.T) {
		db := testkit.DB(t)
		_, _ = seed(t, db)
		before := repointSubjectJobs(t, db, repointPost)

		repointEnqueue(t, db, repointPost, "bafy-cid-2", true, false)

		assert.Equal(t, before, repointSubjectJobs(t, db, repointPost),
			"a rolled-back enqueue leaves the pending job and its batches, and adds no job")
	})
}

// TestClassificationEnqueueRepointsNewestOfLegacyBacklog: with several
// pending jobs left from before repointing, an unchanged update repoints the
// newest pending one and closes the others as superseded with their batches
// deleted; a newer terminal job is untouched (B4).
func TestClassificationEnqueueRepointsNewestOfLegacyBacklog(t *testing.T) {
	db := testkit.DB(t)
	queuedID := seedRepointJob(t, db, repointJobSeed{subject: repointPost, cid: "bafy-cid-1", status: classification.StatusQueued, batches: 1})
	retryingID := seedRepointJob(t, db, repointJobSeed{
		subject: repointPost, cid: "bafy-cid-2", status: classification.StatusRetrying, attemptCount: 1, batches: 1,
	})
	deferredDue := time.Date(2026, 11, 21, 7, 15, 0, 0, time.UTC)
	deferredID := seedRepointJob(t, db, repointJobSeed{
		subject: repointPost, cid: "bafy-cid-3", status: classification.StatusDeferred,
		deferralCount: 2, nextAttemptAt: deferredDue, batches: 1,
	})
	classifiedID := seedRepointJob(t, db, repointJobSeed{subject: repointPost, cid: "bafy-cid-5", status: classification.StatusClassified})
	sentinels := seedRepointSentinels(t, db, repointPost, "bafy-cid-1")
	sentinelsBefore := repointJobsByID(t, db, sentinels)

	repointEnqueue(t, db, repointPost, "bafy-cid-4", false, true)

	assert.Equal(t, []repointJobRow{
		{
			ID: queuedID, RecordCID: "bafy-cid-1", Status: classification.StatusClosed,
			NextAttemptAt: repointDue, CloseReason: repointSuperseded, Evaluation: repointEvaluation,
		},
		{
			ID: retryingID, RecordCID: "bafy-cid-2", Status: classification.StatusClosed, AttemptCount: 1,
			NextAttemptAt: repointDue, CloseReason: repointSuperseded, Evaluation: repointEvaluation,
		},
		{
			ID: deferredID, RecordCID: "bafy-cid-4", Status: classification.StatusDeferred, DeferralCount: 2,
			NextAttemptAt: deferredDue, Evaluation: repointEvaluation, Batches: 1,
		},
		{
			ID: classifiedID, RecordCID: "bafy-cid-5", Status: classification.StatusClassified,
			NextAttemptAt: repointDue, Evaluation: repointEvaluation,
		},
	}, repointSubjectJobs(t, db, repointPost),
		"the newest pending job is repointed, older pending jobs are closed superseded, the terminal job is untouched")
	assert.Equal(t, sentinelsBefore, repointJobsByID(t, db, sentinels),
		"other subjects' and other evaluations' jobs are untouched")
}

// TestClassificationEnqueueUnchangedWithoutPendingJobInsertsNothing: an
// unchanged update of a subject with no pending job under the evaluation
// adds no job and leaves its terminal jobs as they are (B5).
func TestClassificationEnqueueUnchangedWithoutPendingJobInsertsNothing(t *testing.T) {
	cases := []struct {
		name  string
		seeds []repointJobSeed
	}{
		{"no jobs", nil},
		{"classified job", []repointJobSeed{{subject: repointPost, cid: "bafy-cid-1", status: classification.StatusClassified}}},
		{"failed job", []repointJobSeed{{subject: repointPost, cid: "bafy-cid-1", status: classification.StatusFailed, attemptCount: 5}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := testkit.DB(t)
			for _, seed := range tc.seeds {
				seedRepointJob(t, db, seed)
			}
			before := repointSubjectJobs(t, db, repointPost)

			repointEnqueue(t, db, repointPost, "bafy-cid-2", false, true)

			assert.Equal(t, before, repointSubjectJobs(t, db, repointPost), "no job is added and none changes")
		})
	}
}

// TestClassificationStoreResultScoresTheRepointedCID: a revived job whose
// partial result was stored at its old CID, then repointed to a new CID,
// stores its next result in place at the job's current CID, by StoreResult
// or StorePartialResult (B9). The repoint is applied directly; B1 owns how
// the enqueue makes it.
func TestClassificationStoreResultScoresTheRepointedCID(t *testing.T) {
	cases := []struct {
		name        string
		store       func(ctx context.Context, repo *ClassificationRepository, job classification.ClaimedJob, result classification.Result) (bool, error)
		wantPartial bool
	}{
		{
			name: "StoreResult",
			store: func(ctx context.Context, repo *ClassificationRepository, job classification.ClaimedJob, result classification.Result) (bool, error) {
				return repo.StoreResult(ctx, job, result)
			},
		},
		{
			name: "StorePartialResult",
			store: func(ctx context.Context, repo *ClassificationRepository, job classification.ClaimedJob, result classification.Result) (bool, error) {
				return repo.StorePartialResult(ctx, job, result, classification.Failure{ErrorCode: "provider_error", Final: true})
			},
			wantPartial: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := testkit.DB(t)
			ctx := context.Background()
			jobID := seedRepointJob(t, db, repointJobSeed{
				subject: repointPost, cid: "bafy-cid-1", status: classification.StatusRetrying, attemptCount: 1,
			})
			var resultID int64
			require.NoError(t, db.QueryRowContext(ctx, `
				INSERT INTO classification_results
				    (job_id, subject_uri, subject_cid, subject_kind, community_did, author_did, model_id,
				     policy_version, probabilities, images_sent, images_skipped, partial)
				VALUES ($1, $2, 'bafy-cid-1', 'post', $3, $4, '@cf/cloudflare/clef', 'v1',
				        '{"sexual_explicit": 0.11}'::jsonb, 4, 1, TRUE)
				RETURNING id
			`, jobID, repointPostURI, repointCommunityDID, repointAuthorDID).Scan(&resultID))
			_, err := db.ExecContext(ctx, `UPDATE classification_jobs SET record_cid = 'bafy-cid-2' WHERE id = $1`, jobID)
			require.NoError(t, err)

			repo := NewClassificationRepository(db, classificationInstanceDID)
			stored, err := tc.store(ctx, repo, classification.ClaimedJob{
				ID: jobID, SubjectURI: repointPostURI, SubjectKind: classification.SubjectKindPost, RecordCID: "bafy-cid-2",
				AuthorDID: repointAuthorDID, CommunityDID: repointCommunityDID, Evaluation: repointEvaluation,
				Status: classification.StatusRetrying, AttemptCount: 1, NextAttemptAt: repointDue,
			}, classification.Result{
				ModelID:       "@cf/cloudflare/clef",
				Probabilities: map[string]float64{"sexual_explicit": 0.12},
				ImagesSent:    5,
			})
			require.NoError(t, err)
			require.True(t, stored)

			var (
				gotID      int64
				subjectCID string
				partial    bool
			)
			require.NoError(t, db.QueryRowContext(ctx,
				`SELECT id, subject_cid, partial FROM classification_results WHERE job_id = $1`, jobID).
				Scan(&gotID, &subjectCID, &partial))
			assert.Equal(t, resultID, gotID, "the result is replaced in place")
			assert.Equal(t, "bafy-cid-2", subjectCID, "the result scores the job's current CID")
			assert.Equal(t, tc.wantPartial, partial)
		})
	}
}
