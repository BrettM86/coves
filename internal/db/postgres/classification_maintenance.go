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
//   - when the subject's newest stale non-terminal job can be relabeled (see
//     relabelStaleJobTx), it is moved to the current evaluation in place: it
//     keeps its id, and so its queue position, its status, due time, counts
//     and last error, and its stored batches are discarded;
//   - otherwise the subject's current CID is enqueued under current through
//     the shared enqueue path as a classified-field change, without the age
//     limit (the subject was already queued); author and community come from
//     the newest stale job;
//   - either way, every other non-terminal job of the subject under another
//     evaluation is closed stale_evaluation and its stored batches discarded.
//     The rows, and any result and score alerts they carry, are kept; an
//     old-evaluation worker still holding one finds it terminal and stores
//     nothing.
//
// A subject whose row is gone or soft-deleted, or whose author is erased,
// gets nothing enqueued and its stale jobs closed not_visible. A subject
// with no stale non-terminal job left once its row is locked is left as it
// is and counted under no outcome. A subject
// whose transaction fails is rolled back, logged by a fixed code and its
// SQLSTATE, counted under no outcome, and skipped; the run continues with the
// next subject. After the rollback, a separate statement defers that
// subject's stale non-terminal jobs by setting next_attempt_at an hour ahead,
// so a subject that keeps failing cannot hold the finder's window and starve
// the subjects behind it; it is retried once due. A failed deferral is logged
// by a fixed code and its SQLSTATE and the run continues.
// It returns the subjects it handled per outcome, and an error only when the
// finder fails or the context ends; on a context error it returns the counts
// so far. The finder reads at most maxSubjects stale rows that are due
// (next_attempt_at <= NOW()), oldest due first, so a subject with many stale
// rows can take a run's whole budget; the next run continues.
// Workers claim only current-evaluation jobs, so next_attempt_at of a
// stale-evaluation job is read only by the sweep: the finder selects due
// jobs, and relabeling refuses a job that is not yet due. A relabeled job
// keeps its next_attempt_at as its due time under the current evaluation.
func (r *ClassificationRepository) RequeueStaleEvaluations(ctx context.Context, current classification.Evaluation, maxSubjects int) (StaleEvaluationSweep, error) {
	var sweep StaleEvaluationSweep
	if maxSubjects <= 0 {
		return sweep, nil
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
		return sweep, fmt.Errorf("finding stale-evaluation classification jobs: %w", err)
	}
	var subjects []staleSubject
	for rows.Next() {
		var subject staleSubject
		if err := rows.Scan(&subject.uri, &subject.kind); err != nil {
			_ = rows.Close()
			return sweep, fmt.Errorf("scanning stale-evaluation classification subject: %w", err)
		}
		subjects = append(subjects, subject)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return sweep, fmt.Errorf("reading stale-evaluation classification subjects: %w", err)
	}
	if err := rows.Close(); err != nil {
		return sweep, fmt.Errorf("reading stale-evaluation classification subjects: %w", err)
	}

	failed := 0
	for _, subject := range subjects {
		if err := ctx.Err(); err != nil {
			return sweep, err
		}
		outcome, err := r.requeueStaleSubject(ctx, current, subject.uri, subject.kind)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return sweep, ctxErr
			}
			// The error can wrap subject detail: log a fixed code and the
			// SQLSTATE only.
			failed++
			slog.Warn("classification stale-evaluation re-queue failed for a subject",
				"error_code", "classification_requeue_subject_failed",
				"sqlstate", PostgresSQLState(err))
			if deferErr := r.deferStaleSubject(ctx, current, subject.uri); deferErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return sweep, ctxErr
				}
				slog.Warn("classification stale-evaluation deferral failed for a subject",
					"error_code", "classification_requeue_defer_failed",
					"sqlstate", PostgresSQLState(deferErr))
			}
			continue
		}
		switch outcome {
		case staleSubjectRelabeled:
			sweep.Relabeled++
		case staleSubjectRecreated:
			sweep.Recreated++
		case staleSubjectClosedNotVisible:
			sweep.ClosedNotVisible++
		}
	}
	if failed > 0 {
		slog.Warn("classification stale-evaluation sweep skipped failing subjects",
			"error_code", "classification_requeue_subjects_failed", "subjects_failed", failed)
	}
	return sweep, nil
}

// StaleEvaluationSweep counts the subjects one stale-evaluation sweep
// handled, by outcome. A subject whose transaction failed, or that another
// run or writer handled first, is in no count.
type StaleEvaluationSweep struct {
	// Relabeled counts subjects whose newest stale job was moved to the
	// current evaluation in place, keeping its id and queue position.
	Relabeled int
	// Recreated counts subjects that took the enqueue path: their current
	// CID was enqueued under the current evaluation (as a new job, or by
	// reusing or reopening an existing current job) and their stale jobs
	// closed stale_evaluation. A subject counts here even when the enqueue
	// left an existing classified or failed current job as it was.
	Recreated int
	// ClosedNotVisible counts subjects that are gone, soft-deleted or by an
	// erased author, whose stale jobs were closed not_visible.
	ClosedNotVisible int
}

// staleSubjectOutcome is what the sweep did with one subject.
type staleSubjectOutcome int

const (
	// staleSubjectUnchanged means no stale job was closed or relabeled.
	staleSubjectUnchanged staleSubjectOutcome = iota
	// staleSubjectRelabeled means the newest stale job was moved to the
	// current evaluation in place.
	staleSubjectRelabeled
	// staleSubjectRecreated means the subject took the enqueue path and its
	// stale jobs were closed stale_evaluation.
	staleSubjectRecreated
	// staleSubjectClosedNotVisible means the subject is gone, soft-deleted or
	// by an erased author and its stale jobs were closed not_visible.
	staleSubjectClosedNotVisible
)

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
// transaction, reporting what it did with the subject.
func (r *ClassificationRepository) requeueStaleSubject(ctx context.Context, current classification.Evaluation, subjectURI string, kind classification.SubjectKind) (outcome staleSubjectOutcome, err error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return staleSubjectUnchanged, fmt.Errorf("beginning stale-evaluation re-queue: %w", err)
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
		return staleSubjectUnchanged, tx.Rollback()
	}
	if err != nil {
		return staleSubjectUnchanged, fmt.Errorf("reading stale-evaluation classification job: %w", err)
	}

	erased := false
	if kind != classification.SubjectKindCommunity {
		if erased, err = r.ErasureGateTx(ctx, tx, authorDID); err != nil {
			return staleSubjectUnchanged, err
		}
	}
	cid, present, err := lockClassificationSubjectTx(ctx, tx, subjectURI, kind)
	if err != nil {
		return staleSubjectUnchanged, err
	}

	reason := classification.CloseReasonNotVisible
	outcome = staleSubjectClosedNotVisible
	if present && !erased {
		reason = classification.CloseReasonStaleEvaluation
		var relabel staleJobRelabel
		relabel, err = relabelStaleJobTx(ctx, tx, current, subjectURI, cid)
		if err != nil {
			return staleSubjectUnchanged, err
		}
		switch relabel {
		case staleJobNoneLeft:
			// The stale work ended (a worker stored its result, or another
			// writer closed it) between the unlocked read above and the
			// subject lock: there is nothing to move or close.
			return staleSubjectUnchanged, tx.Rollback()
		case staleJobRelabeled:
			outcome = staleSubjectRelabeled
		case staleJobRefused:
			outcome = staleSubjectRecreated
			if err = enqueueClassificationJobTx(ctx, tx, classification.NewJob{
				SubjectURI:   subjectURI,
				SubjectKind:  kind,
				RecordCID:    cid,
				AuthorDID:    authorDID,
				CommunityDID: communityDID,
				Evaluation:   current,
			}, true); err != nil {
				return staleSubjectUnchanged, err
			}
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
		return staleSubjectUnchanged, fmt.Errorf("closing stale-evaluation classification jobs: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return staleSubjectUnchanged, fmt.Errorf("committing stale-evaluation re-queue: %w", err)
	}
	if outcome != staleSubjectRelabeled && count == 0 {
		return staleSubjectUnchanged, nil
	}
	return outcome, nil
}

// staleJobRelabel is what relabelStaleJobTx did with a subject's newest
// stale job.
type staleJobRelabel int

const (
	// staleJobRelabeled means the newest stale job was moved to the current
	// evaluation in place.
	staleJobRelabeled staleJobRelabel = iota
	// staleJobRefused means the newest stale job could not be relabeled and
	// the subject takes the enqueue-and-close path.
	staleJobRefused
	// staleJobNoneLeft means the subject has no non-terminal job under
	// another evaluation any more, so there is nothing to move or close.
	staleJobNoneLeft
)

// relabelStaleJobTx moves a present subject's newest non-terminal job under
// another evaluation to current in place, in tx after the subject row is
// locked, when that is safe, and reports whether it relabeled the job,
// refused, or found no stale job left. The job keeps its id, status,
// next_attempt_at, attempt and deferral counts, last error code, author and
// community; only its evaluation and updated_at change, and its stored
// batches (scores under the old evaluation) are deleted.
//
// ClaimDue takes queued jobs highest id first, so a re-created job, with a
// new and higher id, would jump ahead of content queued since and bury it;
// keeping the id keeps the stranded backlog behind newer content. Keeping
// the counts and last error keeps a retrying or deferred job's status and
// backoff consistent with its counts: a retrying job does not get a fresh
// retry budget.
//
// Workers claim only current-evaluation jobs, so no worker can claim the job
// under its old evaluation after this commits. A job that is not yet due
// (next_attempt_at in the future) is refused: a lease only moves
// next_attempt_at, so a job leased by an old-evaluation worker cannot be told
// apart from a retrying or deferred job still in backoff, or one the sweep
// deferred. The enqueue-and-close path closes such a job and queues a fresh
// one, so a live old-evaluation worker finds its job terminal and stores
// nothing. A worker whose lease has expired but which is still running could
// still store old-evaluation batches or a result on a relabeled job, because
// StoreResult and StoreBatchProgress match the job by id and non-terminal
// status without checking its evaluation. That is accepted because a worker
// cycle is bounded by classifierCycleTimeout (2.5 minutes, in
// cmd/server/classifier_wiring.go) and its final batch and result writes,
// which outlive the cycle's context, by their own 10-second timeouts, well
// inside the 5-minute classification.ClaimLease; fencing those writes by
// evaluation is a separate proposal.
//
// It refuses, leaving the subject to the enqueue-and-close path, when the
// newest stale job:
//   - is at a CID other than the subject's current one (the record moved);
//   - is not yet due (leased by a worker, still backing off, or deferred by
//     the sweep);
//   - has a result (a partial result stays on the closed stale job);
//   - would collide on the unique key with an existing current-evaluation
//     job at the current CID, of any status (the enqueue path reuses,
//     reopens or keeps that job);
//   - or the subject already has a waiting current-evaluation job at another
//     CID: relabeling would leave two waiting current jobs, while the
//     enqueue path supersedes the older one.
func relabelStaleJobTx(ctx context.Context, tx *sql.Tx, current classification.Evaluation, subjectURI, currentCID string) (staleJobRelabel, error) {
	var candidateID int64
	var relabelable bool
	err := tx.QueryRowContext(ctx, `
		SELECT j.id,
		       j.record_cid = $5
		       AND j.next_attempt_at <= NOW()
		       AND NOT EXISTS (SELECT 1 FROM classification_results r WHERE r.job_id = j.id)
		FROM classification_jobs j
		WHERE j.subject_uri = $4 AND j.status IN `+classificationNonTerminalSQL+`
		  AND (j.policy_version <> $1 OR j.text_model_id <> $2 OR j.image_model_id <> $3)
		ORDER BY j.id DESC
		LIMIT 1
		FOR UPDATE OF j`,
		current.PolicyVersion, current.TextModelID, current.ImageModelID, subjectURI, currentCID).
		Scan(&candidateID, &relabelable)
	if errors.Is(err, sql.ErrNoRows) {
		return staleJobNoneLeft, nil
	}
	if err != nil {
		return staleJobRefused, fmt.Errorf("locking stale-evaluation classification job: %w", err)
	}
	if !relabelable {
		return staleJobRefused, nil
	}

	var conflicting bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM classification_jobs
			WHERE subject_uri = $4
			  AND policy_version = $1 AND text_model_id = $2 AND image_model_id = $3
			  AND (record_cid = $5 OR status IN `+classificationNonTerminalSQL+`)
		)`,
		current.PolicyVersion, current.TextModelID, current.ImageModelID, subjectURI, currentCID).
		Scan(&conflicting); err != nil {
		return staleJobRefused, fmt.Errorf("checking current-evaluation classification jobs: %w", err)
	}
	if conflicting {
		return staleJobRefused, nil
	}

	if _, err := tx.ExecContext(ctx, `
		WITH relabeled AS (
			UPDATE classification_jobs
			SET policy_version = $2, text_model_id = $3, image_model_id = $4, updated_at = NOW()
			WHERE id = $1
			RETURNING id
		)
		DELETE FROM classification_job_batches WHERE job_id IN (SELECT id FROM relabeled)`,
		candidateID, current.PolicyVersion, current.TextModelID, current.ImageModelID); err != nil {
		return staleJobRefused, fmt.Errorf("relabeling stale-evaluation classification job: %w", err)
	}
	return staleJobRelabeled, nil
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
