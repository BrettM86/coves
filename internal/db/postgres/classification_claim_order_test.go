//go:build integration

package postgres

import (
	"context"
	"testing"
	"time"

	"Coves/internal/classifier/cloudflare/cloudflaretest"
	"Coves/internal/core/classification"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// claimOrderEvaluation is the evaluation every claim-order job is enqueued
// under (enqueueJob's).
var claimOrderEvaluation = classification.Evaluation{
	PolicyVersion: "v1",
	TextModelID:   "@cf/cloudflare/clef-flash",
	ImageModelID:  "@cf/cloudflare/clef",
}

// claimOrderJob is one job a claim-order case seeds: its label names the
// subject, status is what the job is set to after enqueueing, due its
// next_attempt_at. Jobs are enqueued in slice order, so ids ascend with it.
type claimOrderJob struct {
	label  string
	status string
	due    time.Time
}

// claimOrderURI is the subject URI of the claim-order job labelled label.
func claimOrderURI(label string) string {
	return "at://did:plc:clsclaimorder/social.coves.community.post/" + label
}

// seedClaimOrderJobs enqueues jobs in order through the indexing API, sets
// each one's status, and returns their ids by label.
func (f *classificationFixture) seedClaimOrderJobs(t *testing.T, jobs []claimOrderJob) map[string]int64 {
	t.Helper()
	ids := make(map[string]int64, len(jobs))
	for _, job := range jobs {
		uri := claimOrderURI(job.label)
		f.enqueueJob(t, classification.SubjectKindPost, uri, "bafy-"+job.label,
			"did:plc:clsclaimorder", f.community, job.due)
		var id int64
		require.NoError(t, f.db.QueryRowContext(t.Context(),
			`UPDATE classification_jobs SET status = $2 WHERE subject_uri = $1 RETURNING id`,
			uri, job.status).Scan(&id))
		ids[job.label] = id
	}
	return ids
}

// claimLabels claims up to limit jobs at classificationT0 with a five-minute
// lease, bounded so a claim that waits on a lock fails instead of hanging,
// and returns the claimed jobs' labels in the order ClaimDue returned them.
func (f *classificationFixture) claimLabels(t *testing.T, limit int) ([]string, []classification.ClaimedJob) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	claimed, err := f.repo.ClaimDue(ctx, claimOrderEvaluation, classificationT0, limit, 5*time.Minute)
	require.NoError(t, err, "the claim must not wait on a row another transaction holds")
	labels := make([]string, 0, len(claimed))
	for _, job := range claimed {
		labels = append(labels, job.SubjectURI[len(claimOrderURI("")):])
	}
	return labels, claimed
}

// claimOrderNextAttempt reads the stored next_attempt_at of the job
// labelled label.
func (f *classificationFixture) claimOrderNextAttempt(t *testing.T, label string) time.Time {
	t.Helper()
	var next time.Time
	require.NoError(t, f.db.QueryRowContext(t.Context(),
		`SELECT next_attempt_at FROM classification_jobs WHERE subject_uri = $1`, claimOrderURI(label)).Scan(&next))
	return next.UTC()
}

// holdRowLock locks the job id FOR UPDATE in a transaction that stays open
// until the test ends.
func (f *classificationFixture) holdRowLock(t *testing.T, id int64) {
	t.Helper()
	tx, err := f.db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	var locked int64
	require.NoError(t, tx.QueryRowContext(t.Context(),
		`SELECT id FROM classification_jobs WHERE id = $1 FOR UPDATE`, id).Scan(&locked))
}

// TestClassificationClaimDueOrder: among due jobs, ClaimDue first takes
// retrying and deferred jobs, oldest due first, then queued jobs newest
// (highest id) first, whatever their due times; jobs not yet due are never
// taken. The returned slice is in that order, which is the order the worker
// processes a batch in.
func TestClassificationClaimDueOrder(t *testing.T) {
	cases := []struct {
		name  string
		jobs  []claimOrderJob
		limit int
		want  []string
	}{
		{
			name: "queued jobs newest first, the batch in that order",
			jobs: []claimOrderJob{
				{"qa", "queued", classificationT0.Add(-time.Hour)},
				{"qb", "queued", classificationT0.Add(-3 * time.Hour)},
				{"qc", "queued", classificationT0.Add(-2 * time.Hour)},
			},
			limit: 3,
			want:  []string{"qc", "qb", "qa"},
		},
		{
			name: "a due retrying job before the newest queued job, though due later",
			jobs: []claimOrderJob{
				{"rr", "retrying", classificationT0.Add(-30 * time.Minute)},
				{"qa", "queued", classificationT0.Add(-3 * time.Hour)},
				{"qb", "queued", classificationT0.Add(-2 * time.Hour)},
				{"qc", "queued", classificationT0.Add(-time.Hour)},
			},
			limit: 2,
			want:  []string{"rr", "qc"},
		},
		{
			name: "a due deferred job before the newest queued job, though due later",
			jobs: []claimOrderJob{
				{"dd", "deferred", classificationT0.Add(-30 * time.Minute)},
				{"qa", "queued", classificationT0.Add(-3 * time.Hour)},
				{"qb", "queued", classificationT0.Add(-2 * time.Hour)},
				{"qc", "queued", classificationT0.Add(-time.Hour)},
			},
			limit: 2,
			want:  []string{"dd", "qc"},
		},
		{
			name: "an earlier-due deferred job before a later-due retrying job",
			jobs: []claimOrderJob{
				{"rr", "retrying", classificationT0.Add(-20 * time.Minute)},
				{"dd", "deferred", classificationT0.Add(-40 * time.Minute)},
				{"qc", "queued", classificationT0.Add(-time.Hour)},
			},
			limit: 3,
			want:  []string{"dd", "rr", "qc"},
		},
		{
			name: "jobs not yet due are not taken, however new",
			jobs: []claimOrderJob{
				{"qa", "queued", classificationT0.Add(-time.Hour)},
				{"rd", "retrying", classificationT0.Add(-10 * time.Minute)},
				{"rf", "retrying", classificationT0.Add(time.Minute)},
				{"df", "deferred", classificationT0.Add(2 * time.Minute)},
				{"qf", "queued", classificationT0.Add(4 * time.Minute)},
			},
			limit: 10,
			want:  []string{"rd", "qa"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newClassificationFixture(t, cloudflaretest.Canned(classificationCanned, classificationCannedInputTokens))
			f.seedClaimOrderJobs(t, tc.jobs)
			got, _ := f.claimLabels(t, tc.limit)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestClassificationClaimDueTakesOneQueuedJobAtATimeNewestFirst: successive
// single-job claims take the queued jobs newest first, the oldest last,
// though the oldest has been due longest.
func TestClassificationClaimDueTakesOneQueuedJobAtATimeNewestFirst(t *testing.T) {
	f := newClassificationFixture(t, cloudflaretest.Canned(classificationCanned, classificationCannedInputTokens))
	f.seedClaimOrderJobs(t, []claimOrderJob{
		{"qa", "queued", classificationT0.Add(-3 * time.Hour)},
		{"qb", "queued", classificationT0.Add(-2 * time.Hour)},
		{"qc", "queued", classificationT0.Add(-time.Hour)},
	})
	var order []string
	for range 3 {
		got, _ := f.claimLabels(t, 1)
		require.Len(t, got, 1)
		order = append(order, got[0])
	}
	assert.Equal(t, []string{"qc", "qb", "qa"}, order)
}

// TestClassificationClaimDueSkipsLockedRows: a job another transaction holds
// is skipped without waiting, and the claim fills its slots from the jobs
// after it in the same order: retrying and deferred jobs first, then queued
// jobs newest first.
func TestClassificationClaimDueSkipsLockedRows(t *testing.T) {
	cases := []struct {
		name   string
		jobs   []claimOrderJob
		locked string
		limit  int
		want   []string
	}{
		{
			name: "the newest queued job locked: the next newest is taken",
			jobs: []claimOrderJob{
				{"qa", "queued", classificationT0.Add(-3 * time.Hour)},
				{"qb", "queued", classificationT0.Add(-2 * time.Hour)},
				{"qc", "queued", classificationT0.Add(-time.Hour)},
			},
			locked: "qc",
			limit:  1,
			want:   []string{"qb"},
		},
		{
			name: "the earliest retrying job locked: the next due retrying job comes before queued jobs",
			jobs: []claimOrderJob{
				{"ra", "retrying", classificationT0.Add(-3 * time.Hour)},
				{"rb", "retrying", classificationT0.Add(-2 * time.Hour)},
				{"qb", "queued", classificationT0.Add(-5 * time.Hour)},
				{"qc", "queued", classificationT0.Add(-4 * time.Hour)},
			},
			locked: "ra",
			limit:  2,
			want:   []string{"rb", "qc"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newClassificationFixture(t, cloudflaretest.Canned(classificationCanned, classificationCannedInputTokens))
			ids := f.seedClaimOrderJobs(t, tc.jobs)
			f.holdRowLock(t, ids[tc.locked])
			got, _ := f.claimLabels(t, tc.limit)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestClassificationClaimDueLeasesOnlyTheJobsItTakes: retrying jobs that fill
// the limit leave every queued job unleased, its next_attempt_at as it was.
func TestClassificationClaimDueLeasesOnlyTheJobsItTakes(t *testing.T) {
	f := newClassificationFixture(t, cloudflaretest.Canned(classificationCanned, classificationCannedInputTokens))
	f.seedClaimOrderJobs(t, []claimOrderJob{
		{"qa", "queued", classificationT0.Add(-3 * time.Hour)},
		{"qb", "queued", classificationT0.Add(-2 * time.Hour)},
		{"ra", "retrying", classificationT0.Add(-time.Hour)},
		{"rb", "retrying", classificationT0.Add(-30 * time.Minute)},
	})
	got, _ := f.claimLabels(t, 2)
	assert.Equal(t, []string{"ra", "rb"}, got)
	assert.Equal(t, classificationT0.Add(-3*time.Hour), f.claimOrderNextAttempt(t, "qa"), "qa is not leased")
	assert.Equal(t, classificationT0.Add(-2*time.Hour), f.claimOrderNextAttempt(t, "qb"), "qb is not leased")
}

// TestClassificationClaimDueMixedLeaseAndRelease: a claim taking a deferred
// and a queued job returns each with its own pre-claim next_attempt_at,
// stores the lease end on both, and ReleaseClaim restores each job's status
// and pre-claim next_attempt_at.
func TestClassificationClaimDueMixedLeaseAndRelease(t *testing.T) {
	f := newClassificationFixture(t, cloudflaretest.Canned(classificationCanned, classificationCannedInputTokens))
	f.seedClaimOrderJobs(t, []claimOrderJob{
		{"qc", "queued", classificationT0.Add(-time.Hour)},
		{"dd", "deferred", classificationT0.Add(-40 * time.Minute)},
	})
	got, claimed := f.claimLabels(t, 2)
	require.Equal(t, []string{"dd", "qc"}, got)

	assert.Equal(t, classificationT0.Add(-40*time.Minute), claimed[0].NextAttemptAt.UTC(), "dd returns its pre-claim due time")
	assert.Equal(t, classificationT0.Add(-time.Hour), claimed[1].NextAttemptAt.UTC(), "qc returns its pre-claim due time")
	leaseEnd := classificationT0.Add(5 * time.Minute)
	assert.Equal(t, leaseEnd, f.claimOrderNextAttempt(t, "dd"), "dd is leased")
	assert.Equal(t, leaseEnd, f.claimOrderNextAttempt(t, "qc"), "qc is leased")

	for _, job := range claimed {
		require.NoError(t, f.repo.ReleaseClaim(t.Context(), job))
	}
	assert.Equal(t, classificationT0.Add(-40*time.Minute), f.claimOrderNextAttempt(t, "dd"), "dd's due time is restored")
	assert.Equal(t, classificationT0.Add(-time.Hour), f.claimOrderNextAttempt(t, "qc"), "qc's due time is restored")
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM classification_jobs WHERE subject_uri = $1 AND status = 'deferred'`, claimOrderURI("dd")))
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM classification_jobs WHERE subject_uri = $1 AND status = 'queued'`, claimOrderURI("qc")))
}

// TestClassificationWorkerClassifiesTheNewestPostFirst: with a backlog of
// older queued posts, a worker taking one job per run classifies the post
// enqueued last first and leaves the backlog queued.
func TestClassificationWorkerClassifiesTheNewestPostFirst(t *testing.T) {
	f := newClassificationFixture(t, cloudflaretest.Canned(classificationCanned, classificationCannedInputTokens))
	authorDID := f.author(t, "clsnewestfirst")
	backlog := []string{
		f.visiblePost(t, f.community, authorDID, "3lclsnewest01", "Backlog fulmar"),
		f.visiblePost(t, f.community, authorDID, "3lclsnewest02", "Backlog gannet"),
		f.visiblePost(t, f.community, authorDID, "3lclsnewest03", "Backlog skua"),
	}
	for i, postURI := range backlog {
		f.enqueue(t, postURI, classificationT0.Add(-time.Duration(30-i)*time.Hour))
	}
	newest := f.visiblePost(t, f.community, authorDID, "3lclsnewest04", "Newest puffin")
	f.enqueue(t, newest, classificationT0)

	f.run(t, f.worker(t, func(cfg *classification.WorkerConfig) { cfg.BatchSize = 1 }), classificationT0)

	assert.Equal(t, 1, f.requestsContaining("Newest puffin"), "the newest post is sent")
	assert.Equal(t, 0, f.requestsContaining("Backlog"), "no backlog post is sent")
	assert.Equal(t, "classified", f.job(t, newest).Status)
	for _, postURI := range backlog {
		assert.Equal(t, "queued", f.job(t, postURI).Status, "%s stays queued", postURI)
	}
}
