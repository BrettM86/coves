package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"Coves/internal/core/adminreports"
	"Coves/internal/core/moderation"
)

// CreateCommunityAppeal stores an author's appeal of the community mark on
// their post or comment, populating ID, CreatedAt, TargetType,
// AppealedActionID and CommunityDID.
//
// It runs in the appeal creation transaction (beginAppealTx: the appellant's
// erasure gate and the subject's appeal lock), then, under share locks that
// hold until commit: the subject is indexed (else ErrSubjectNotIndexed) and
// the caller is its author (ErrNotSubjectAuthor); a community nsfw mark is
// active on it (ErrNoActiveLabel); that community is hosted here and not
// removed by the instance (ErrNotAppealable); the indexed record is the
// appealed version (ErrSubjectChanged); and no appeal of that community's
// mark is undecided (ErrAppealAlreadyOpen). The appeal names the mark's label
// action. A version already appealed to the community is ErrAlreadyAppealed.
// In the same transaction, the communityReport group of every usable roster
// member of the community except the appellant is bumped
// (bumpCommunityQueueGroupsTx); a failed bump fails the appeal. The bump only
// tries each member's erasure gate (tryRecipientErasureGateTx), because the
// subject's row is share-locked by then and an erasure holding the exclusive
// gate may be waiting to lock that row: a member whose erasure is in progress
// or done is skipped. The appellant is notified of nothing.
func (r *postgresAdminReportRepo) CreateCommunityAppeal(ctx context.Context, report *adminreports.Report) error {
	if report.SubjectCID == nil {
		return fmt.Errorf("%w: an appeal names its subject CID", adminreports.ErrInvalidAppeal)
	}

	tx, err := beginAppealTx(ctx, r.db, report.ReporterDID, report.TargetURI)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	indexed, err := readAppealRecord(ctx, tx, report.TargetURI, true)
	if err != nil {
		return err
	}
	if indexed.authorDID != report.ReporterDID {
		return adminreports.ErrNotSubjectAuthor
	}
	communityDID, labelActionID, err := activeCommunityNSFWMarkTx(ctx, tx, report.TargetURI)
	if err != nil {
		return err
	}
	if communityDID == "" {
		return adminreports.ErrNoActiveLabel
	}
	var appealable bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM communities
			WHERE did = $1 AND pds_refresh_token_encrypted IS NOT NULL)
		   AND NOT `+communityRemovedSQL("$1::text", "$2::text"),
		communityDID, r.gates.AuthorityDID()).Scan(&appealable); err != nil {
		return fmt.Errorf("check community of appealed mark: %w", err)
	}
	if !appealable {
		return adminreports.ErrNotAppealable
	}
	if indexed.cid != *report.SubjectCID {
		return adminreports.ErrSubjectChanged
	}
	openAppeal, err := openAppealExistsTx(ctx, tx, report.TargetURI, &communityDID)
	if err != nil {
		return err
	}
	if openAppeal {
		return adminreports.ErrAppealAlreadyOpen
	}

	report.TargetType = indexed.targetType
	report.AppealedActionID = &labelActionID
	report.CommunityDID = &communityDID
	if err := insertAppealTx(ctx, tx, report); err != nil {
		return err
	}
	if err := r.bumpCommunityQueueGroupsTx(ctx, tx, communityDID, report.ReporterDID, tryRecipientErasureGateTx); err != nil {
		return fmt.Errorf("notify community moderators of appeal: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit community appeal: %w", err)
	}
	return nil
}

// activeCommunityNSFWMarkTx returns the community and label action of the
// active community nsfw mark on uri, share-locking the decision so it stays
// active until commit, or empty strings when none is active.
func activeCommunityNSFWMarkTx(ctx context.Context, tx *sql.Tx, uri string) (communityDID, actionID string, err error) {
	err = tx.QueryRowContext(ctx, `
		SELECT scope_community_did, active_action_id FROM moderation_decisions
		WHERE kind = 'label' AND value = $2 AND active AND scope_kind = 'community'
		  AND authority_did = scope_community_did AND subject_uri = $1
		ORDER BY scope_community_did
		LIMIT 1
		FOR SHARE`, uri, moderation.LabelNSFW).Scan(&communityDID, &actionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("read active community nsfw mark: %w", err)
	}
	return communityDID, actionID, nil
}

// GetCommunityAppeal reads the community appeal with id; an unknown ID, a
// report that is not an appeal, and an instance appeal are
// adminreports.ErrReportNotFound.
func (r *postgresAdminReportRepo) GetCommunityAppeal(ctx context.Context, id int64) (*adminreports.Report, error) {
	appeal, err := scanAppeal(r.db.QueryRowContext(ctx, `
		SELECT `+appealColumns+` FROM admin_reports
		WHERE id = $1 AND reason = 'appeal' AND community_did IS NOT NULL`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("community appeal %d: %w", id, adminreports.ErrReportNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("read community appeal %d: %w", id, err)
	}
	return appeal, nil
}

// DenyOpenCommunityAppeal resolves an undecided (open or reviewing) community
// appeal as denied by moderatorDID with idempotencyKey at now. The mark stays
// and the appellant gets one appealResolved notification (denied) in the
// same transaction, naming the community and moderatorDID; a moderator who
// denies their own appeal gets none (notifyCommunityAppealResolvedTx). False
// when no undecided community appeal has the ID. The moderator's erasure gate is held across the update, so an account
// erasure (which clears resolved_by) cannot interleave and have the erased DID
// written back; an erased moderator is ErrCommunityQueueForbidden.
func (r *postgresAdminReportRepo) DenyOpenCommunityAppeal(ctx context.Context, id int64, moderatorDID, idempotencyKey string, now time.Time) (bool, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, fmt.Errorf("begin community appeal %d denial: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()

	erased, err := erasureGateTx(ctx, tx, moderatorDID)
	if err != nil {
		return false, err
	}
	if erased {
		return false, fmt.Errorf("%w: the moderator's account has been erased", adminreports.ErrCommunityQueueForbidden)
	}

	rows, err := tx.QueryContext(ctx, `
		UPDATE admin_reports
		SET status = 'resolved', appeal_outcome = 'denied', resolved_by = $2,
		    resolved_at = $3, resolution_idempotency_key = $4
		WHERE id = $1 AND reason = 'appeal' AND community_did IS NOT NULL
		  AND status IN ('open', 'reviewing')
		RETURNING id, reporter_did, target_uri, subject_cid,
		          (SELECT subject_root_uri FROM moderation_actions WHERE id = admin_reports.appealed_action_id),
		          community_did`,
		id, moderatorDID, now, idempotencyKey)
	if err != nil {
		return false, fmt.Errorf("deny community appeal %d: %w", id, err)
	}
	denials, err := scanCommunityAppealResolutions(rows)
	if err != nil {
		return false, fmt.Errorf("deny community appeal %d: %w", id, err)
	}
	for _, denial := range denials {
		if err := notifyCommunityAppealResolvedTx(ctx, tx, r.gates, denial, moderation.AppealOutcomeDenied, moderatorDID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit community appeal %d denial: %w", id, err)
	}
	return len(denials) > 0, nil
}
