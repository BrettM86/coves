//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/classification"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The enqueue age limit applies only to a bridged author's never-seen subject: one with no job
// under any evaluation other than closed too_old ones. With limits set, a
// create or classified-field edit of such a subject older than its kind's
// limit records one job closed too_old and touches nothing else; any other
// update of it does nothing. A subject within its limit, a subject that has
// any other job, and a community enqueue as before. The repository's clock
// is fixed at ageNow, so createdAt values are literals relative to it; ageNow
// lies in the future, so a repository reading the wall clock instead fails.

// ageNow is the fixed enqueue clock.
var ageNow = time.Date(2027, 6, 1, 12, 0, 0, 0, time.UTC)

var (
	// ageOldCreatedAt is 8 days before ageNow.
	ageOldCreatedAt = time.Date(2027, 5, 24, 12, 0, 0, 0, time.UTC)
	// ageRecentCreatedAt is 1 day before ageNow.
	ageRecentCreatedAt = time.Date(2027, 5, 31, 12, 0, 0, 0, time.UTC)
	// ageTextLimit limits text-only subjects to 7 days and images not at all.
	ageTextLimit = classification.AgeLimits{TextMaxAgeDays: 7, ImageMaxAgeDays: 0}
)

var ageTooOld = sql.NullString{String: classification.CloseReasonTooOld, Valid: true}

// ageJobState is the part of a job row an age enqueue decides, without its
// id and queue position.
type ageJobState struct {
	RecordCID     string
	Status        string
	CloseReason   sql.NullString
	AttemptCount  int
	DeferralCount int
	Batches       int
}

// ageSubjectStates reads subject's jobs under repointEvaluation as states,
// by id.
func ageSubjectStates(t *testing.T, db *sql.DB, subject repointSubject) []ageJobState {
	t.Helper()
	rows := repointSubjectJobs(t, db, subject)
	states := make([]ageJobState, 0, len(rows))
	for _, row := range rows {
		states = append(states, ageJobState{
			RecordCID: row.RecordCID, Status: row.Status, CloseReason: row.CloseReason,
			AttemptCount: row.AttemptCount, DeferralCount: row.DeferralCount, Batches: row.Batches,
		})
	}
	return states
}

// ageEnqueue enqueues subject at cid, created at createdAt, by a bridged
// author, through a repository with limits on the fixed clock, and commits.
func ageEnqueue(t *testing.T, db *sql.DB, limits classification.AgeLimits, subject repointSubject, cid string, createdAt time.Time, hasImages, classifiedFieldsChanged bool) {
	t.Helper()
	ageEnqueueBy(t, db, limits, subject, cid, createdAt, hasImages, true, classifiedFieldsChanged)
}

// ageEnqueueBy is ageEnqueue with whether the author is bridged.
func ageEnqueueBy(t *testing.T, db *sql.DB, limits classification.AgeLimits, subject repointSubject, cid string, createdAt time.Time, hasImages, bridged, classifiedFieldsChanged bool) {
	t.Helper()
	ctx := context.Background()
	repo := NewClassificationRepository(db, classificationInstanceDID).
		WithAgeLimits(limits, func() time.Time { return ageNow })
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, repo.EnqueueInTx(ctx, tx, classification.NewJob{
		SubjectURI:   subject.uri,
		SubjectKind:  subject.kind,
		RecordCID:    cid,
		AuthorDID:    subject.authorDID,
		CommunityDID: subject.communityDID,
		Evaluation:   repointEvaluation,
		CreatedAt:    createdAt,
		HasImages:    hasImages,
		Bridged:      bridged,
	}, classifiedFieldsChanged))
	require.NoError(t, tx.Commit())
}

// TestClassificationEnqueueAgeLimitOnASubjectWithoutJobs: a create (or
// classified-field edit) of a subject with no jobs records one row, closed
// too_old when the subject is past its kind's limit and queued otherwise; an
// unchanged update of an old subject records nothing (A3). A community is
// never age-limited, whatever its CreatedAt (G2).
func TestClassificationEnqueueAgeLimitOnASubjectWithoutJobs(t *testing.T) {
	cases := []struct {
		name      string
		limits    classification.AgeLimits
		subject   repointSubject
		createdAt time.Time
		hasImages bool
		changed   bool
		want      []ageJobState
	}{
		{
			name: "old text post created", limits: ageTextLimit, subject: repointPost,
			createdAt: ageOldCreatedAt, changed: true,
			want: []ageJobState{{RecordCID: "bafy-cid-1", Status: classification.StatusClosed, CloseReason: ageTooOld}},
		},
		{
			name: "old text comment created", limits: ageTextLimit, subject: repointComment,
			createdAt: ageOldCreatedAt, changed: true,
			want: []ageJobState{{RecordCID: "bafy-cid-1", Status: classification.StatusClosed, CloseReason: ageTooOld}},
		},
		{
			name: "old text post unchanged update", limits: ageTextLimit, subject: repointPost,
			createdAt: ageOldCreatedAt, changed: false,
			want: []ageJobState{},
		},
		{
			name: "recent text post created", limits: ageTextLimit, subject: repointPost,
			createdAt: ageRecentCreatedAt, changed: true,
			want: []ageJobState{{RecordCID: "bafy-cid-1", Status: classification.StatusQueued}},
		},
		{
			name: "old image post with only a text limit", limits: ageTextLimit, subject: repointPost,
			createdAt: ageOldCreatedAt, hasImages: true, changed: true,
			want: []ageJobState{{RecordCID: "bafy-cid-1", Status: classification.StatusQueued}},
		},
		{
			name: "old image post under an image limit", limits: classification.AgeLimits{ImageMaxAgeDays: 7},
			subject: repointPost, createdAt: ageOldCreatedAt, hasImages: true, changed: true,
			want: []ageJobState{{RecordCID: "bafy-cid-1", Status: classification.StatusClosed, CloseReason: ageTooOld}},
		},
		{
			name: "old text post with only an image limit", limits: classification.AgeLimits{ImageMaxAgeDays: 7},
			subject: repointPost, createdAt: ageOldCreatedAt, changed: true,
			want: []ageJobState{{RecordCID: "bafy-cid-1", Status: classification.StatusQueued}},
		},
		{
			name: "old community under a text limit", limits: ageTextLimit, subject: repointCommunity,
			createdAt: ageOldCreatedAt, changed: true,
			want: []ageJobState{{RecordCID: "bafy-cid-1", Status: classification.StatusQueued}},
		},
		{
			name: "old text post with no limits", limits: classification.AgeLimits{}, subject: repointPost,
			createdAt: ageOldCreatedAt, changed: true,
			want: []ageJobState{{RecordCID: "bafy-cid-1", Status: classification.StatusQueued}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := testkit.DB(t)

			ageEnqueue(t, db, tc.limits, tc.subject, "bafy-cid-1", tc.createdAt, tc.hasImages, tc.changed)

			assert.Equal(t, tc.want, ageSubjectStates(t, db, tc.subject))
		})
	}
}

// TestClassificationEnqueueAgeLimitSkipsOnlyNeverSeenSubjects: an old
// subject that has a job other than closed too_old is enqueued as if no
// limit were set (G1). An unchanged update repoints its pending job; a
// classified-field edit queues the new CID and closes the older pending job
// superseded; an edit after a classified job queues the new CID; an edit back
// to a CID whose job is closed reopens it by the replay path. An old subject
// whose only jobs are closed too_old is still never-seen: an edit records the
// new CID closed too_old.
func TestClassificationEnqueueAgeLimitSkipsOnlyNeverSeenSubjects(t *testing.T) {
	t.Run("unchanged update with a pending job", func(t *testing.T) {
		db := testkit.DB(t)
		id := seedRepointJob(t, db, repointJobSeed{
			subject: repointPost, cid: "bafy-cid-1", status: classification.StatusDeferred,
			attemptCount: 2, deferralCount: 1, batches: 1,
		})
		sentinels := seedRepointSentinels(t, db, repointPost, "bafy-cid-1")
		sentinelsBefore := repointJobsByID(t, db, sentinels)

		ageEnqueue(t, db, ageTextLimit, repointPost, "bafy-cid-2", ageOldCreatedAt, false, false)

		assert.Equal(t, []repointJobRow{{
			ID: id, RecordCID: "bafy-cid-2", Status: classification.StatusDeferred, AttemptCount: 2, DeferralCount: 1,
			NextAttemptAt: repointDue, Evaluation: repointEvaluation, Batches: 1,
		}}, repointSubjectJobs(t, db, repointPost),
			"the pending job moves to the new CID with its state and batches, and no row is added")
		assert.Equal(t, sentinelsBefore, repointJobsByID(t, db, sentinels),
			"other subjects' and other evaluations' jobs are untouched")
	})

	t.Run("classified-field edit with a pending job", func(t *testing.T) {
		db := testkit.DB(t)
		id := seedRepointJob(t, db, repointJobSeed{
			subject: repointPost, cid: "bafy-cid-1", status: classification.StatusRetrying,
			attemptCount: 3, deferralCount: 2, batches: 1,
		})
		sentinels := seedRepointSentinels(t, db, repointPost, "bafy-cid-1")
		sentinelsBefore := repointJobsByID(t, db, sentinels)

		ageEnqueue(t, db, ageTextLimit, repointPost, "bafy-cid-2", ageOldCreatedAt, false, true)

		jobs := repointSubjectJobs(t, db, repointPost)
		require.Len(t, jobs, 2, "the edit adds one row for the new CID")
		assert.Equal(t, repointJobRow{
			ID: id, RecordCID: "bafy-cid-1", Status: classification.StatusClosed, AttemptCount: 3, DeferralCount: 2,
			NextAttemptAt: repointDue, CloseReason: repointSuperseded, Evaluation: repointEvaluation,
		}, jobs[0], "the older pending job is closed superseded and its batches are deleted")
		assert.Equal(t, ageJobState{RecordCID: "bafy-cid-2", Status: classification.StatusQueued},
			ageSubjectStates(t, db, repointPost)[1], "the new CID is queued")
		assert.Equal(t, sentinelsBefore, repointJobsByID(t, db, sentinels),
			"other subjects' and other evaluations' jobs are untouched")
	})

	t.Run("classified-field edit after a classified job", func(t *testing.T) {
		db := testkit.DB(t)
		seedRepointJob(t, db, repointJobSeed{subject: repointPost, cid: "bafy-cid-1", status: classification.StatusClassified})

		ageEnqueue(t, db, ageTextLimit, repointPost, "bafy-cid-2", ageOldCreatedAt, false, true)

		assert.Equal(t, []ageJobState{
			{RecordCID: "bafy-cid-1", Status: classification.StatusClassified},
			{RecordCID: "bafy-cid-2", Status: classification.StatusQueued},
		}, ageSubjectStates(t, db, repointPost), "a subject scored before is queued again on an edit")
	})

	t.Run("classified-field edit when the only job is too_old", func(t *testing.T) {
		db := testkit.DB(t)
		seedRepointJob(t, db, repointJobSeed{
			subject: repointPost, cid: "bafy-cid-1", status: classification.StatusClosed,
			closeReason: classification.CloseReasonTooOld,
		})

		ageEnqueue(t, db, ageTextLimit, repointPost, "bafy-cid-2", ageOldCreatedAt, false, true)

		assert.Equal(t, []ageJobState{
			{RecordCID: "bafy-cid-1", Status: classification.StatusClosed, CloseReason: ageTooOld},
			{RecordCID: "bafy-cid-2", Status: classification.StatusClosed, CloseReason: ageTooOld},
		}, ageSubjectStates(t, db, repointPost), "a subject only ever skipped stays skipped")
	})

	// The subject has a closed superseded job, which is not too_old, so the
	// age limit does not apply and the replay path runs: the job at the CID is
	// reopened and the other pending job is closed superseded.
	t.Run("classified-field edit to a CID whose job is closed", func(t *testing.T) {
		db := testkit.DB(t)
		seedRepointJob(t, db, repointJobSeed{
			subject: repointPost, cid: "bafy-cid-1", status: classification.StatusClosed,
			attemptCount: 1, closeReason: classification.CloseReasonSuperseded,
		})
		seedRepointJob(t, db, repointJobSeed{
			subject: repointPost, cid: "bafy-cid-2", status: classification.StatusQueued,
			attemptCount: 2, deferralCount: 1, batches: 1,
		})

		ageEnqueue(t, db, ageTextLimit, repointPost, "bafy-cid-1", ageOldCreatedAt, false, true)

		assert.Equal(t, []ageJobState{
			{RecordCID: "bafy-cid-1", Status: classification.StatusQueued},
			{RecordCID: "bafy-cid-2", Status: classification.StatusClosed, CloseReason: repointSuperseded, AttemptCount: 2, DeferralCount: 1},
		}, ageSubjectStates(t, db, repointPost), "the closed job is reopened and the pending job is closed superseded")
	})
}

// TestClassificationEnqueueAgeLimitAppliesOnlyToBridgedAuthors: a native
// author's old post or comment is queued whatever its createdAt, because
// createdAt is author-asserted and a native author could backdate it; the same
// subject from a bridged author is recorded closed too_old (B1).
func TestClassificationEnqueueAgeLimitAppliesOnlyToBridgedAuthors(t *testing.T) {
	cases := []struct {
		name      string
		limits    classification.AgeLimits
		subject   repointSubject
		hasImages bool
		bridged   bool
		want      []ageJobState
	}{
		{
			name: "native old text post", limits: ageTextLimit, subject: repointPost,
			want: []ageJobState{{RecordCID: "bafy-cid-1", Status: classification.StatusQueued}},
		},
		{
			name: "bridged old text post", limits: ageTextLimit, subject: repointPost, bridged: true,
			want: []ageJobState{{RecordCID: "bafy-cid-1", Status: classification.StatusClosed, CloseReason: ageTooOld}},
		},
		{
			name: "native old text comment", limits: ageTextLimit, subject: repointComment,
			want: []ageJobState{{RecordCID: "bafy-cid-1", Status: classification.StatusQueued}},
		},
		{
			name: "bridged old text comment", limits: ageTextLimit, subject: repointComment, bridged: true,
			want: []ageJobState{{RecordCID: "bafy-cid-1", Status: classification.StatusClosed, CloseReason: ageTooOld}},
		},
		{
			name: "native old image post under an image limit", limits: classification.AgeLimits{ImageMaxAgeDays: 7},
			subject: repointPost, hasImages: true,
			want: []ageJobState{{RecordCID: "bafy-cid-1", Status: classification.StatusQueued}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := testkit.DB(t)

			ageEnqueueBy(t, db, tc.limits, tc.subject, "bafy-cid-1", ageOldCreatedAt, tc.hasImages, tc.bridged, true)

			assert.Equal(t, tc.want, ageSubjectStates(t, db, tc.subject))
		})
	}

	// A native author's edit of an old subject whose only job is closed
	// too_old (skipped before the limit was narrowed to bridged authors) is
	// queued.
	t.Run("native classified-field edit when the only job is too_old", func(t *testing.T) {
		db := testkit.DB(t)
		seedRepointJob(t, db, repointJobSeed{
			subject: repointPost, cid: "bafy-cid-1", status: classification.StatusClosed,
			closeReason: classification.CloseReasonTooOld,
		})

		ageEnqueueBy(t, db, ageTextLimit, repointPost, "bafy-cid-2", ageOldCreatedAt, false, false, true)

		assert.Equal(t, []ageJobState{
			{RecordCID: "bafy-cid-1", Status: classification.StatusClosed, CloseReason: ageTooOld},
			{RecordCID: "bafy-cid-2", Status: classification.StatusQueued},
		}, ageSubjectStates(t, db, repointPost))
	})
}

// ageOlderEvaluation is a policy the suite's evaluation replaced: the same
// models under an earlier policy version.
var ageOlderEvaluation = classification.Evaluation{
	PolicyVersion: "v0",
	TextModelID:   repointEvaluation.TextModelID,
	ImageModelID:  repointEvaluation.ImageModelID,
}

// TestClassificationEnqueueAgeLimitCountsJobsUnderEarlierEvaluations: a
// subject queued under an earlier policy or model counts as seen after the
// evaluation changes, so a classified-field edit of an old bridged subject
// that was scored before is queued under the current evaluation rather than
// recorded too_old. A subject whose only earlier jobs were closed too_old is
// still never-seen.
func TestClassificationEnqueueAgeLimitCountsJobsUnderEarlierEvaluations(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      string
		closeReason string
		want        ageJobState
	}{
		{
			name:   "classified under the earlier evaluation",
			status: classification.StatusClassified,
			want:   ageJobState{RecordCID: "bafy-cid-2", Status: classification.StatusQueued},
		},
		{
			name: "closed stale_evaluation under the earlier evaluation", status: classification.StatusClosed,
			closeReason: classification.CloseReasonStaleEvaluation,
			want:        ageJobState{RecordCID: "bafy-cid-2", Status: classification.StatusQueued},
		},
		{
			name: "only closed too_old under the earlier evaluation", status: classification.StatusClosed,
			closeReason: classification.CloseReasonTooOld,
			want:        ageJobState{RecordCID: "bafy-cid-2", Status: classification.StatusClosed, CloseReason: ageTooOld},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testkit.DB(t)
			seedRepointJob(t, db, repointJobSeed{
				subject: repointPost, cid: "bafy-cid-1", evaluation: ageOlderEvaluation,
				status: tc.status, closeReason: tc.closeReason,
			})

			ageEnqueue(t, db, ageTextLimit, repointPost, "bafy-cid-2", ageOldCreatedAt, false, true)

			assert.Equal(t, []ageJobState{tc.want}, ageSubjectStates(t, db, repointPost),
				"the edit's job under the current evaluation")
		})
	}
}
