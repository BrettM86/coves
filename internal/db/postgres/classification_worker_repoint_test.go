//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"Coves/internal/classifier/cloudflare/cloudflaretest"
	"Coves/internal/core/classification"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The worker half of the repoint suite: a subject rewritten while the worker
// holds its claimed job. A rewrite that leaves the classified fields
// unchanged repoints the job, so the worker's superseded check must not
// close it and its result scores the new CID; a rewrite that changes them
// supersedes the job, which then stores nothing.

// rewritePost re-indexes postURI at newCID in one transaction, as the post
// consumer's update does: the post row moves to newCID (its content set to
// newContent when that is not empty), the community's acceptance is pinned
// to newCID, and the job is enqueued for newCID with classifiedFieldsChanged.
// It returns an error rather than failing the test, since it runs inside
// the worker or the provider transport.
func rewritePost(ctx context.Context, db *sql.DB, repo *ClassificationRepository, postURI, newCID, newContent string, classifiedFieldsChanged bool) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var authorDID, communityDID string
	if err := tx.QueryRowContext(ctx, `
		UPDATE posts SET cid = $2, content = COALESCE(NULLIF($3, ''), content)
		WHERE uri = $1
		RETURNING author_did, community_did
	`, postURI, newCID, newContent).Scan(&authorDID, &communityDID); err != nil {
		return fmt.Errorf("rewriting post %s: %w", postURI, err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE community_post_admissions SET accepted_cid = $2, evaluated_cid = $2, updated_at = NOW()
		WHERE post_uri = $1
	`, postURI, newCID); err != nil {
		return fmt.Errorf("pinning the acceptance of %s: %w", postURI, err)
	}
	if err := repo.EnqueueInTx(ctx, tx, classification.NewJob{
		SubjectURI:   postURI,
		SubjectKind:  classification.SubjectKindPost,
		RecordCID:    newCID,
		AuthorDID:    authorDID,
		CommunityDID: communityDID,
		Evaluation:   repointEvaluation,
	}, classifiedFieldsChanged); err != nil {
		return err
	}
	return tx.Commit()
}

// rewriteOnLoadRepository is a queue whose first LoadPostSubject runs rewrite
// before reading the subject: the rewrite lands after the claim and before
// the worker's CID check.
type rewriteOnLoadRepository struct {
	classification.Repository
	once    sync.Once
	rewrite func(ctx context.Context) error
	err     error
}

func (r *rewriteOnLoadRepository) LoadPostSubject(ctx context.Context, subjectURI string) (classification.PostSubject, error) {
	r.once.Do(func() { r.err = r.rewrite(ctx) })
	return r.Repository.LoadPostSubject(ctx, subjectURI)
}

// repointWorkerJob is a job row as the worker suite reads it.
type repointWorkerJob struct {
	RecordCID   string
	Status      string
	CloseReason sql.NullString
}

// jobByID reads the job id.
func (f *classificationFixture) jobByID(t *testing.T, id int64) repointWorkerJob {
	t.Helper()
	var row repointWorkerJob
	require.NoError(t, f.db.QueryRowContext(t.Context(),
		`SELECT record_cid, status, close_reason FROM classification_jobs WHERE id = $1`, id).
		Scan(&row.RecordCID, &row.Status, &row.CloseReason))
	return row
}

// jobIDAt reads the id of subjectURI's job at cid.
func (f *classificationFixture) jobIDAt(t *testing.T, subjectURI, cid string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, f.db.QueryRowContext(t.Context(),
		`SELECT id FROM classification_jobs WHERE subject_uri = $1 AND record_cid = $2`, subjectURI, cid).Scan(&id),
		"the job of %s at %s", subjectURI, cid)
	return id
}

// resultCIDs lists the subject_cid of every result of subjectURI, by id.
func (f *classificationFixture) resultCIDs(t *testing.T, subjectURI string) []string {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(),
		`SELECT subject_cid FROM classification_results WHERE subject_uri = $1 ORDER BY id`, subjectURI)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var cids []string
	for rows.Next() {
		var cid string
		require.NoError(t, rows.Scan(&cid))
		cids = append(cids, cid)
	}
	require.NoError(t, rows.Err())
	return cids
}

// TestClassificationWorkerKeepsAJobRepointedBeforeItsCIDCheck: a claimed job
// repointed by an unchanged rewrite between the claim and the worker's CID
// check is not closed as superseded; it stays non-terminal at the new CID
// with no result, its claim is released with a superseded_close_skipped_repointed
// log, and the very next run, without waiting out the lease, classifies it
// at the new CID (B6, F2).
func TestClassificationWorkerKeepsAJobRepointedBeforeItsCIDCheck(t *testing.T) {
	f := newClassificationFixture(t, cloudflaretest.Canned(classificationCanned, classificationCannedInputTokens))
	authorDID := f.author(t, "clsrepointrace")
	postURI := f.visiblePost(t, f.community, authorDID, "3lclsrprace01", "Kelp forest survey")
	f.enqueue(t, postURI, classificationT0)
	jobID := f.jobIDAt(t, postURI, "bafypostv23lclsrprace01")
	wrapped := &rewriteOnLoadRepository{
		Repository: f.repo,
		rewrite: func(ctx context.Context) error {
			return rewritePost(ctx, f.db, f.repo, postURI, "bafy-cid-2", "", false)
		},
	}
	f.workerRepository = wrapped
	worker := f.worker(t, nil)

	f.run(t, worker, classificationT0)
	require.NoError(t, wrapped.err, "fixture: the rewrite applies")

	pending := f.jobByID(t, jobID)
	assert.Equal(t, "bafy-cid-2", pending.RecordCID, "the claimed job was repointed")
	assert.Contains(t, []string{"queued", "retrying", "deferred"}, pending.Status, "the repointed job is not closed")
	assert.False(t, pending.CloseReason.Valid, "the repointed job has no close reason")
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM classification_jobs WHERE subject_uri = $1`, postURI),
		"the subject has one job")
	assert.Empty(t, f.resultCIDs(t, postURI), "no result from the run that skipped the close")
	assert.Equal(t, 1, f.logs.countCode("superseded_close_skipped_repointed"), "the skipped close is logged once")

	f.run(t, worker, classificationT0)

	classified := f.jobByID(t, jobID)
	assert.Equal(t, "classified", classified.Status, "the released job is classified by the next run, without waiting out the lease")
	assert.Equal(t, "bafy-cid-2", classified.RecordCID)
	assert.Equal(t, []string{"bafy-cid-2"}, f.resultCIDs(t, postURI), "one result, scoring the new CID")
}

// TestClassificationWorkerRewriteDuringTheRequest: a subject rewritten while
// its request is in flight. An unchanged rewrite repoints the job, which is
// classified with its result at the new CID; a changed rewrite supersedes
// the job, which stores nothing, and the new CID's job is classified by a
// later run (B7).
func TestClassificationWorkerRewriteDuringTheRequest(t *testing.T) {
	t.Run("unchanged fields", func(t *testing.T) {
		f := newClassificationFixture(t, nil)
		authorDID := f.author(t, "clsrpreqsame")
		postURI := f.visiblePost(t, f.community, authorDID, "3lclsrpsame01", "Kelp forest survey")
		f.enqueue(t, postURI, classificationT0)
		jobID := f.jobIDAt(t, postURI, "bafypostv23lclsrpsame01")
		rewriteErr := f.rewriteDuringFirstRequest(postURI, "bafy-cid-2", "", false)

		f.run(t, f.worker(t, nil), classificationT0)
		require.NoError(t, *rewriteErr, "fixture: the rewrite applies")

		classified := f.jobByID(t, jobID)
		assert.Equal(t, "classified", classified.Status)
		assert.Equal(t, "bafy-cid-2", classified.RecordCID)
		assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM classification_jobs WHERE subject_uri = $1`, postURI),
			"the subject has one job")
		assert.Equal(t, []string{"bafy-cid-2"}, f.resultCIDs(t, postURI), "one result, scoring the new CID")
	})

	t.Run("changed fields", func(t *testing.T) {
		f := newClassificationFixture(t, nil)
		authorDID := f.author(t, "clsrpreqedit")
		postURI := f.visiblePost(t, f.community, authorDID, "3lclsrpedit01", "Kelp forest survey")
		f.enqueue(t, postURI, classificationT0)
		oldJobID := f.jobIDAt(t, postURI, "bafypostv23lclsrpedit01")
		rewriteErr := f.rewriteDuringFirstRequest(postURI, "bafy-cid-2", "Divers counted urchins", true)
		worker := f.worker(t, nil)

		f.run(t, worker, classificationT0)
		require.NoError(t, *rewriteErr, "fixture: the rewrite applies")

		superseded := f.jobByID(t, oldJobID)
		assert.Equal(t, "closed", superseded.Status, "the old CID's job is closed")
		assert.Equal(t, repointSuperseded, superseded.CloseReason)
		assert.Equal(t, "bafypostv23lclsrpedit01", superseded.RecordCID)
		assert.Empty(t, f.resultCIDs(t, postURI), "the superseded job stores no result")
		newJobID := f.jobIDAt(t, postURI, "bafy-cid-2")
		assert.Equal(t, "queued", f.jobByID(t, newJobID).Status, "the new CID is queued")

		due := classificationT0.Add(time.Minute)
		_, err := f.db.ExecContext(t.Context(), `UPDATE classification_jobs SET next_attempt_at = $2 WHERE id = $1`, newJobID, due)
		require.NoError(t, err)
		f.run(t, worker, due)

		assert.Equal(t, "classified", f.jobByID(t, newJobID).Status)
		assert.Equal(t, []string{"bafy-cid-2"}, f.resultCIDs(t, postURI), "one result, scoring the new CID")
		assert.Equal(t, []string{"Community: Test Community\n\nKelp forest survey", "Community: Test Community\n\nKelp forest survey\n\nDivers counted urchins"}, f.states(t),
			"the later run sends the rewritten content")
	})
}

// rewriteDuringFirstRequest answers every request with the canned answer and
// rewrites postURI (rewritePost) while the first request is in flight. The
// returned error is the rewrite's, read after the run.
func (f *classificationFixture) rewriteDuringFirstRequest(postURI, newCID, newContent string, classifiedFieldsChanged bool) *error {
	return f.rewriteDuringFirstRequestAnswering(postURI, newCID, newContent, classifiedFieldsChanged, classificationCanned)
}

// rewriteDuringFirstRequestAnswering is rewriteDuringFirstRequest answering
// every request with answer.
func (f *classificationFixture) rewriteDuringFirstRequestAnswering(postURI, newCID, newContent string, classifiedFieldsChanged bool, answer map[string]float64) *error {
	var (
		once sync.Once
		err  error
	)
	canned := cloudflaretest.Canned(answer, classificationCannedInputTokens)
	f.transport = cloudflaretest.NewTransport(func(req *http.Request) (*http.Response, error) {
		once.Do(func() {
			err = rewritePost(context.Background(), f.db, f.repo, postURI, newCID, newContent, classifiedFieldsChanged)
		})
		return canned(req)
	})
	return &err
}

// repointClaimedJob is the worker's claimed copy of a job seeded at
// bafy-cid-1: it keeps the claimed CID whatever the row says later.
func repointClaimedJob(id int64) classification.ClaimedJob {
	return classification.ClaimedJob{
		ID: id, SubjectURI: repointPostURI, SubjectKind: classification.SubjectKindPost, RecordCID: "bafy-cid-1",
		AuthorDID: repointAuthorDID, CommunityDID: repointCommunityDID, Evaluation: repointEvaluation,
		Status: classification.StatusQueued, NextAttemptAt: repointDue,
	}
}

// TestClassificationEnqueueRepointRacesTheResultStore: the repoint and the
// worker's result store meet on the job row (B11). A repoint arriving while
// another transaction holds the row waits for it: when that transaction
// ended the job, the repoint leaves the now-terminal job alone and adds no
// row; when it left the job pending (a retry), the repoint moves it to the
// new CID (T1). A repoint committed before the store makes the store's
// result score the new CID.
func TestClassificationEnqueueRepointRacesTheResultStore(t *testing.T) {
	for _, row := range []struct {
		name      string
		holder    string
		want      repointJobRow
		wantClaim string
	}{
		{
			name:   "store holds the row",
			holder: `UPDATE classification_jobs SET status = 'classified', updated_at = NOW() WHERE id = $1`,
			want: repointJobRow{
				RecordCID: "bafy-cid-1", Status: classification.StatusClassified,
				NextAttemptAt: repointDue, Evaluation: repointEvaluation,
			},
			wantClaim: "the terminal job keeps the CID it was classified at",
		},
		{
			name: "retry holds the row",
			holder: `UPDATE classification_jobs SET status = 'retrying', attempt_count = attempt_count + 1, updated_at = NOW()
				WHERE id = $1`,
			want: repointJobRow{
				RecordCID: "bafy-cid-2", Status: classification.StatusRetrying, AttemptCount: 1,
				NextAttemptAt: repointDue, Evaluation: repointEvaluation,
			},
			wantClaim: "the job left pending is repointed once the holder commits",
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			db := testkit.DB(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			jobID := seedRepointJob(t, db, repointJobSeed{subject: repointPost, cid: "bafy-cid-1", status: classification.StatusQueued})

			holder, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = holder.Rollback() }()
			_, err = holder.ExecContext(ctx, row.holder, jobID)
			require.NoError(t, err)

			waited, enqueueErr := enqueueWhileHeld(ctx, t, db, holder)

			require.NoError(t, enqueueErr)
			assert.True(t, waited, "the enqueue waits on the held job row")
			want := row.want
			want.ID = jobID
			assert.Equal(t, []repointJobRow{want}, repointSubjectJobs(t, db, repointPost),
				"%s, and no row is added", row.wantClaim)
		})
	}

	t.Run("repoint commits first", func(t *testing.T) {
		db := testkit.DB(t)
		ctx := t.Context()
		jobID := seedRepointJob(t, db, repointJobSeed{subject: repointPost, cid: "bafy-cid-1", status: classification.StatusQueued})

		repointEnqueue(t, db, repointPost, "bafy-cid-2", false, true)
		repo := NewClassificationRepository(db, classificationInstanceDID)
		stored, err := repo.StoreResult(ctx, repointClaimedJob(jobID), classification.Result{
			ModelID:       "@cf/cloudflare/clef-flash",
			Probabilities: map[string]float64{"spam_scam": 0.06},
		})
		require.NoError(t, err)
		assert.True(t, stored, "the repointed job's result is stored")

		var subjectCID string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT subject_cid FROM classification_results WHERE job_id = $1`, jobID).Scan(&subjectCID))
		assert.Equal(t, "bafy-cid-2", subjectCID, "the result scores the repointed CID")
		jobs := repointSubjectJobs(t, db, repointPost)
		require.Len(t, jobs, 1)
		assert.Equal(t, classification.StatusClassified, jobs[0].Status)
	})
}

// enqueueWhileHeld runs an unchanged enqueue of repointPost at bafy-cid-2 in
// its own transaction while holder holds the job row, waits until the
// enqueue is waiting on a lock or has finished, then commits holder and
// returns whether the enqueue was seen waiting on a lock and its error.
func enqueueWhileHeld(ctx context.Context, t *testing.T, db *sql.DB, holder *sql.Tx) (bool, error) {
	t.Helper()
	repo := NewClassificationRepository(db, classificationInstanceDID)
	enqueuePID := make(chan int, 1)
	enqueued := make(chan error, 1)
	go func() {
		enqueued <- func() error {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			var pid int
			if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				return err
			}
			enqueuePID <- pid
			if err := repo.EnqueueInTx(ctx, tx, classification.NewJob{
				SubjectURI: repointPostURI, SubjectKind: classification.SubjectKindPost, RecordCID: "bafy-cid-2",
				AuthorDID: repointAuthorDID, CommunityDID: repointCommunityDID, Evaluation: repointEvaluation,
			}, false); err != nil {
				return err
			}
			return tx.Commit()
		}()
	}()

	var pid int
	select {
	case pid = <-enqueuePID:
	case err := <-enqueued:
		require.NoError(t, err)
		require.FailNow(t, "fixture: the enqueue finished before reporting its backend")
	case <-ctx.Done():
		require.FailNow(t, "fixture: the enqueue never started")
	}
	var (
		waited     bool
		finished   bool
		enqueueErr error
	)
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for !waited && !finished {
		select {
		case enqueueErr = <-enqueued:
			finished = true
		case <-poll.C:
			var waitType sql.NullString
			require.NoError(t, db.QueryRowContext(ctx,
				`SELECT wait_event_type FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&waitType))
			waited = waitType.String == "Lock"
		case <-ctx.Done():
			require.FailNow(t, "the enqueue neither waited on a lock nor finished")
		}
	}

	require.NoError(t, holder.Commit())
	if !finished {
		select {
		case enqueueErr = <-enqueued:
		case <-ctx.Done():
			require.FailNow(t, "the enqueue did not finish after the holder committed")
		}
	}
	return waited, enqueueErr
}

// TestClassificationWorkerAutoLabelsARepointedJobAtItsNewCID: a one-image
// post rewritten with unchanged classified fields while its request is in
// flight is classified at the new CID, and its qualifying score labels the
// post as observed at that CID, not the CID the job was claimed at (I4b).
func TestClassificationWorkerAutoLabelsARepointedJobAtItsNewCID(t *testing.T) {
	f := newClassificationFixture(t, nil)
	pds := &classificationImagePDS{}
	postURI := f.seedGalleryPost(t, pds, "clsrpautolabel", 1, 461)
	f.enqueue(t, postURI, classificationT0)
	jobID := f.jobIDAt(t, postURI, "bafypostv23lclsrpautolabel")
	rewriteErr := f.rewriteDuringFirstRequestAnswering(postURI, "bafyclsrpautolabelcid2", "", false, autoLabelAnswer(0.7, 0.02))
	option, _ := f.autoLabelOption(t, f.repo)

	f.run(t, f.imageWorker(t, pds, enableAutoLabel, option), classificationT0)
	require.NoError(t, *rewriteErr, "fixture: the rewrite applies")

	require.Equal(t, "classified", f.jobByID(t, jobID).Status)
	require.Equal(t, []string{"bafyclsrpautolabelcid2"}, f.resultCIDs(t, postURI), "one result, scoring the new CID")
	f.requireAutoLabelled(t, postURI, "bafyclsrpautolabelcid2")
}
