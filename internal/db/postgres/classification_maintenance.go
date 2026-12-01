package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"Coves/internal/core/classification"

	"github.com/lib/pq"
)

// classificationStaleEvaluationSQL is the condition, over a job row with
// $1-$3 the current evaluation's policy version, text model and image model,
// that the job is under another evaluation.
const classificationStaleEvaluationSQL = `(policy_version <> $1 OR text_model_id <> $2 OR image_model_id <> $3)`

// RequeueStaleEvaluations moves waiting work stranded under an old evaluation
// (a policy or model change) to current. It finds up to maxSubjects subjects
// with a non-terminal job under another evaluation, skipping job rows another
// transaction holds, and handles each subject in a transaction of its own,
// locking the subject row before its jobs as the consumers do:
//
//   - the subject's current CID is enqueued under current through the shared
//     enqueue path as a classified-field change, without the age limit (the
//     subject was already queued); author and community come from the newest
//     stale job;
//   - every non-terminal job of the subject under another evaluation is
//     closed stale_evaluation and its stored batches discarded. The rows, and
//     any result and score alerts they carry, are kept; an old-evaluation
//     worker still holding one finds it terminal and stores nothing.
//
// A subject whose row is gone or soft-deleted, or whose author is erased,
// gets nothing enqueued and its stale jobs closed not_visible. A subject
// whose transaction fails is rolled back, logged by a fixed code and its
// SQLSTATE, counted, and skipped; the run continues with the next subject.
// After the rollback, a separate statement defers that subject's stale
// non-terminal jobs by setting next_attempt_at an hour ahead, so a subject
// that keeps failing cannot hold the finder's window and starve the subjects
// behind it; it is retried once due. A failed deferral is logged by a fixed
// code and its SQLSTATE and the run continues.
// It returns how many subjects it closed stale jobs for, and an error only
// when the finder fails or the context ends. The finder reads at most
// maxSubjects stale rows that are due (next_attempt_at <= NOW()), oldest due
// first, so a subject with many stale rows can take a run's whole budget; the
// next run continues. next_attempt_at of a stale-evaluation job is otherwise
// unused: workers claim only current-evaluation jobs.
func (r *ClassificationRepository) RequeueStaleEvaluations(ctx context.Context, current classification.Evaluation, maxSubjects int) (int, error) {
	if maxSubjects <= 0 {
		return 0, nil
	}
	type staleSubject struct {
		uri  string
		kind classification.SubjectKind
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT DISTINCT subject_uri, subject_kind FROM (
			SELECT subject_uri, subject_kind FROM classification_jobs
			WHERE status IN `+classificationNonTerminalSQL+` AND `+classificationStaleEvaluationSQL+`
			  AND next_attempt_at <= NOW()
			ORDER BY next_attempt_at, id
			LIMIT $4
			FOR UPDATE SKIP LOCKED
		) stale`,
		current.PolicyVersion, current.TextModelID, current.ImageModelID, maxSubjects)
	if err != nil {
		return 0, fmt.Errorf("finding stale-evaluation classification jobs: %w", err)
	}
	var subjects []staleSubject
	for rows.Next() {
		var subject staleSubject
		if err := rows.Scan(&subject.uri, &subject.kind); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scanning stale-evaluation classification subject: %w", err)
		}
		subjects = append(subjects, subject)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("reading stale-evaluation classification subjects: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("reading stale-evaluation classification subjects: %w", err)
	}

	requeued, failed := 0, 0
	for _, subject := range subjects {
		if err := ctx.Err(); err != nil {
			return requeued, err
		}
		closed, err := r.requeueStaleSubject(ctx, current, subject.uri, subject.kind)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return requeued, ctxErr
			}
			// The error can wrap subject detail: log a fixed code and the
			// SQLSTATE only.
			failed++
			slog.Warn("classification stale-evaluation re-queue failed for a subject",
				"error_code", "classification_requeue_subject_failed",
				"sqlstate", PostgresSQLState(err))
			if deferErr := r.deferStaleSubject(ctx, current, subject.uri); deferErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return requeued, ctxErr
				}
				slog.Warn("classification stale-evaluation deferral failed for a subject",
					"error_code", "classification_requeue_defer_failed",
					"sqlstate", PostgresSQLState(deferErr))
			}
			continue
		}
		if closed {
			requeued++
		}
	}
	if failed > 0 {
		slog.Warn("classification stale-evaluation sweep skipped failing subjects",
			"error_code", "classification_requeue_subjects_failed", "subjects_failed", failed)
	}
	return requeued, nil
}

// staleSubjectDeferral is how long a subject whose stale-evaluation re-queue
// failed waits before the sweep's finder selects it again.
const staleSubjectDeferral = "1 hour"

// deferStaleSubject pushes the next_attempt_at of a subject's non-terminal
// jobs under another evaluation staleSubjectDeferral past now, after its
// re-queue transaction failed and was rolled back.
func (r *ClassificationRepository) deferStaleSubject(ctx context.Context, current classification.Evaluation, subjectURI string) error {
	if _, err := r.db.ExecContext(ctx, `
		UPDATE classification_jobs
		SET next_attempt_at = NOW() + interval '`+staleSubjectDeferral+`'
		WHERE subject_uri = $4 AND status IN `+classificationNonTerminalSQL+` AND `+classificationStaleEvaluationSQL,
		current.PolicyVersion, current.TextModelID, current.ImageModelID, subjectURI); err != nil {
		return fmt.Errorf("deferring stale-evaluation classification jobs: %w", err)
	}
	return nil
}

// PostgresSQLState returns the SQLSTATE of the Postgres error err wraps, or
// "" when it wraps none.
func PostgresSQLState(err error) string {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return string(pqErr.Code)
	}
	return ""
}

// requeueStaleSubject is RequeueStaleEvaluations for one subject, in one
// transaction, reporting whether it closed any stale job.
func (r *ClassificationRepository) requeueStaleSubject(ctx context.Context, current classification.Evaluation, subjectURI string, kind classification.SubjectKind) (closed bool, err error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("beginning stale-evaluation re-queue: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	var authorDID, communityDID string
	err = tx.QueryRowContext(ctx, `
		SELECT author_did, community_did FROM classification_jobs
		WHERE subject_uri = $4 AND status IN `+classificationNonTerminalSQL+` AND `+classificationStaleEvaluationSQL+`
		ORDER BY id DESC LIMIT 1`,
		current.PolicyVersion, current.TextModelID, current.ImageModelID, subjectURI).Scan(&authorDID, &communityDID)
	if errors.Is(err, sql.ErrNoRows) {
		// Another run or writer handled the subject since it was found.
		return false, tx.Rollback()
	}
	if err != nil {
		return false, fmt.Errorf("reading stale-evaluation classification job: %w", err)
	}

	erased := false
	if kind != classification.SubjectKindCommunity {
		if erased, err = r.ErasureGateTx(ctx, tx, authorDID); err != nil {
			return false, err
		}
	}
	cid, present, err := lockClassificationSubjectTx(ctx, tx, subjectURI, kind)
	if err != nil {
		return false, err
	}

	reason := classification.CloseReasonNotVisible
	if present && !erased {
		reason = classification.CloseReasonStaleEvaluation
		if err = enqueueClassificationJobTx(ctx, tx, classification.NewJob{
			SubjectURI:   subjectURI,
			SubjectKind:  kind,
			RecordCID:    cid,
			AuthorDID:    authorDID,
			CommunityDID: communityDID,
			Evaluation:   current,
		}, true); err != nil {
			return false, err
		}
	}

	var count int
	if err = tx.QueryRowContext(ctx, `
		WITH closed AS (
			UPDATE classification_jobs
			SET status = '`+classification.StatusClosed+`', close_reason = $5, updated_at = NOW()
			WHERE subject_uri = $4 AND status IN `+classificationNonTerminalSQL+` AND `+classificationStaleEvaluationSQL+`
			RETURNING id
		), discarded AS (
			DELETE FROM classification_job_batches WHERE job_id IN (SELECT id FROM closed)
		)
		SELECT COUNT(*) FROM closed`,
		current.PolicyVersion, current.TextModelID, current.ImageModelID, subjectURI, reason).Scan(&count); err != nil {
		return false, fmt.Errorf("closing stale-evaluation classification jobs: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return false, fmt.Errorf("committing stale-evaluation re-queue: %w", err)
	}
	return count > 0, nil
}

// lockClassificationSubjectTx locks a subject's row FOR UPDATE, as the
// consumers do before enqueueing, and returns its current record CID and
// whether the row exists with one. A soft-deleted post or comment (row and
// CID kept, deleted_at set) is reported missing.
func lockClassificationSubjectTx(ctx context.Context, tx *sql.Tx, subjectURI string, kind classification.SubjectKind) (string, bool, error) {
	var query string
	switch kind {
	case classification.SubjectKindPost:
		query = `SELECT cid, deleted_at IS NOT NULL FROM posts WHERE uri = $1 FOR UPDATE`
	case classification.SubjectKindComment:
		query = `SELECT cid, deleted_at IS NOT NULL FROM comments WHERE uri = $1 FOR UPDATE`
	case classification.SubjectKindCommunity:
		query = `SELECT record_cid, FALSE FROM communities WHERE did = $1 FOR UPDATE`
	default:
		return "", false, fmt.Errorf("locking classification subject: unknown subject kind %q", kind)
	}
	var cid sql.NullString
	var deleted bool
	err := tx.QueryRowContext(ctx, query, subjectURI).Scan(&cid, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("locking classification %s subject: %w", kind, err)
	}
	if deleted {
		return "", false, nil
	}
	return cid.String, cid.Valid && cid.String != "", nil
}

// PruneClosedJobs deletes closed jobs last updated more than olderThan ago,
// in batches of batchSize, at most maxBatches per run, and returns how many
// it deleted. It never deletes a job with a result. Under the current
// evaluation it also keeps a subject's newest job (the replay target) and its
// newest job that is not closed too_old (the age limit's "seen" witness); a
// closed job under any other evaluation is deleted once past the cutoff
// unless it is its subject's newest job, under any evaluation, that is not
// closed too_old: the age limit counts jobs under every evaluation as seen. Each batch is one statement that skips rows another
// transaction holds and rechecks the closed status and cutoff on delete, so a
// job a concurrent enqueue reopens is kept. The candidates are a materialized
// CTE: as a plain IN-subquery the planner can rescan the LIMIT on the inner
// side of a join and delete more than batchSize rows. Batches continue past the last
// deleted id and stop at a short batch.
func (r *ClassificationRepository) PruneClosedJobs(ctx context.Context, current classification.Evaluation, olderThan time.Duration, batchSize, maxBatches int) (int, error) {
	if batchSize <= 0 || maxBatches <= 0 {
		return 0, nil
	}
	cutoffSeconds := int64(olderThan / time.Second)
	total := 0
	var afterID int64
	for batch := 0; batch < maxBatches; batch++ {
		var deleted int
		var lastID sql.NullInt64
		err := r.db.QueryRowContext(ctx, `
			WITH candidates AS MATERIALIZED (
				SELECT c.id FROM classification_jobs c
				WHERE c.id > $3
				  AND c.status = '`+classification.StatusClosed+`'
				  AND c.updated_at < NOW() - $1 * interval '1 second'
				  AND NOT EXISTS (SELECT 1 FROM classification_results r WHERE r.job_id = c.id)
				  AND (((c.policy_version <> $4 OR c.text_model_id <> $5 OR c.image_model_id <> $6)
				      AND (c.close_reason IS NOT DISTINCT FROM '`+classification.CloseReasonTooOld+`'
				           OR EXISTS (
				             SELECT 1 FROM classification_jobs w
				             WHERE w.subject_uri = c.subject_uri
				               AND w.id > c.id
				               AND NOT (w.status = '`+classification.StatusClosed+`'
				                        AND w.close_reason IS NOT DISTINCT FROM '`+classification.CloseReasonTooOld+`'))))
				    OR EXISTS (
				      SELECT 1 FROM classification_jobs n
				      WHERE n.subject_uri = c.subject_uri
				        AND n.policy_version = c.policy_version
				        AND n.text_model_id = c.text_model_id
				        AND n.image_model_id = c.image_model_id
				        AND n.id > c.id
				        AND (c.close_reason IS NOT DISTINCT FROM '`+classification.CloseReasonTooOld+`'
				             OR NOT (n.status = '`+classification.StatusClosed+`'
				                     AND n.close_reason IS NOT DISTINCT FROM '`+classification.CloseReasonTooOld+`'))
				  ))
				ORDER BY c.id
				LIMIT $2
				FOR UPDATE OF c SKIP LOCKED
			), pruned AS (
				DELETE FROM classification_jobs j
				WHERE j.id IN (SELECT id FROM candidates)
				  AND j.status = '`+classification.StatusClosed+`'
				  AND j.updated_at < NOW() - $1 * interval '1 second'
				RETURNING j.id
			)
			SELECT COUNT(*), MAX(id) FROM pruned`,
			cutoffSeconds, batchSize, afterID,
			current.PolicyVersion, current.TextModelID, current.ImageModelID).Scan(&deleted, &lastID)
		if err != nil {
			return total, fmt.Errorf("pruning closed classification jobs: %w", err)
		}
		total += deleted
		if deleted < batchSize || !lastID.Valid {
			break
		}
		afterID = lastID.Int64
	}
	return total, nil
}
