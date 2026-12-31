package postgres

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"Coves/internal/core/adminreports"
	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/lib/pq"
)

type postgresAdminReportRepo struct {
	db *sql.DB
	// gates hold the instance DID and the trusted-bridge hosts. The instance
	// DID's account bans, restrictions and community removals exclude
	// recipients of community report notifications, its community removals
	// make a subject unreportable in ReportableSubject, and its nsfw labels
	// are the ones an appeal may contest. Recipients on trusted-bridge PDS
	// hosts get no notification.
	gates notifications.ModerationOutcomeGates
}

// NewAdminReportRepository creates a new PostgreSQL admin report repository.
// gates names the instance authority DID and the trusted-bridge hosts that gate
// the recipients of the notifications the repository writes. It panics on zero
// gates: the only valid gates come from notifications.NewModerationOutcomeGates.
func NewAdminReportRepository(db *sql.DB, gates notifications.ModerationOutcomeGates) adminreports.Repository {
	if !moderationOutcomeGatesSet(gates) {
		panic("postgres.NewAdminReportRepository: zero moderation outcome gates")
	}
	return &postgresAdminReportRepo{db: db, gates: gates}
}

// NotificationGates returns the gates the repository was built with.
func (r *postgresAdminReportRepo) NotificationGates() notifications.ModerationOutcomeGates {
	return r.gates
}

// ReportableSubject reports whether uri may receive an ordinary report: it is
// an indexed Coves post or comment that the community report queue would list
// (communitySubjectSQL and communityVisibleSubjectSQL) in a community the
// instance has not removed (communityRemovedSQL). A URI outside the post and
// comment collections is not reportable.
func (r *postgresAdminReportRepo) ReportableSubject(ctx context.Context, uri string) (bool, error) {
	parsed, err := syntax.ParseATURI(uri)
	if err != nil {
		return false, nil
	}
	var targetType adminreports.TargetType
	switch parsed.Collection().String() {
	case "social.coves.community.post", "social.coves.community.postv2":
		targetType = adminreports.TargetTypePost
	case "social.coves.community.comment":
		targetType = adminreports.TargetTypeComment
	default:
		return false, nil
	}

	query := `
		SELECT EXISTS (
			SELECT 1
			FROM (SELECT CASE WHEN $2::text = 'post'
					THEN (SELECT subject_post.community_did FROM posts subject_post WHERE subject_post.uri = $1::text)
					ELSE (SELECT ` + commentChainCommunitySQL("subject_comment") + `
						FROM comments subject_comment WHERE subject_comment.uri = $1::text)
				END AS did) subject_community
			WHERE subject_community.did IS NOT NULL
			  AND ` + communitySubjectSQL("$2::text", "$1::text", "subject_community.did") + `
			  AND ` + communityVisibleSubjectSQL("$2::text", "$1::text", "subject_community.did") + `
			  AND NOT ` + communityRemovedSQL("subject_community.did", "$3::text") + `
		)`
	var reportable bool
	if err := r.db.QueryRowContext(ctx, query, uri, string(targetType), r.gates.AuthorityDID()).Scan(&reportable); err != nil {
		return false, fmt.Errorf("read reportable subject: %w", err)
	}
	return reportable, nil
}

// Create inserts a new admin report into the database
// It populates ID, CreatedAt and, for an indexed post, TargetCommunityDID.
//
// KNOWN DEFECT: the branch below that maps a "valid_target_type" violation to
// ErrInvalidTargetType is dead code — migration 028 declares no such constraint
// and target_type is bare TEXT. Masked today because adminreports.NewReport
// derives the value from the reported URI rather than taking it from the client
// (see TestAdminReportRepo_TargetTypeIsUnconstrained).
func (r *postgresAdminReportRepo) Create(ctx context.Context, report *adminreports.Report) error {
	query := `
		INSERT INTO admin_reports (
			reporter_did, target_uri, target_type,
			reason, explanation, status
		) VALUES (
			$1, $2, $3,
			$4, $5, $6
		)
		RETURNING id, created_at, COALESCE((SELECT community_did FROM posts WHERE uri = $2), '')
	`

	// Default status to 'open' if not set
	status := report.Status
	if status == "" {
		status = adminreports.StatusOpen
	}

	// Handle empty explanation as NULL
	var explanation *string
	if report.Explanation != "" {
		explanation = &report.Explanation
	}

	// The shared erasure gate keeps a report by an account out of the window of
	// its erasure, which deletes the reports it filed; an erased reporter
	// stores nothing.
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("failed to begin admin report creation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	erased, err := erasureGateTx(ctx, tx, report.ReporterDID)
	if err != nil {
		return fmt.Errorf("failed to check admin reporter erasure: %w", err)
	}
	if erased {
		return adminreports.ErrReporterErased
	}

	err = tx.QueryRowContext(
		ctx, query,
		report.ReporterDID, report.TargetURI, string(report.TargetType),
		string(report.Reason), explanation, string(status),
	).Scan(&report.ID, &report.CreatedAt, &report.TargetCommunityDID)
	if err != nil {
		// Check for constraint violations using pq.Error type
		if pqErr := extractPQError(err); pqErr != nil {
			if strings.Contains(pqErr.Constraint, "valid_reason") {
				return adminreports.ErrInvalidReason
			}
			if strings.Contains(pqErr.Constraint, "valid_status") {
				return adminreports.ErrInvalidStatus
			}
			if strings.Contains(pqErr.Constraint, "valid_target_type") {
				return adminreports.ErrInvalidTargetType
			}
		}
		return fmt.Errorf("failed to create admin report: %w", err)
	}
	// A report that lands in a hosted community's queue bumps its roster's
	// communityReport groups in the same transaction; a failure fails the report.
	if err := r.bumpCommunityReportGroupsTx(ctx, tx, report.ID, report.ReporterDID); err != nil {
		return fmt.Errorf("failed to notify community of admin report: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit admin report: %w", err)
	}

	report.Status = status
	return nil
}

// ListByStatus retrieves reports filtered by status with pagination
// Results are ordered by created_at DESC (newest first)
func (r *postgresAdminReportRepo) ListByStatus(ctx context.Context, status string, limit, offset int) ([]*adminreports.Report, error) {
	query := `
		SELECT
			id, reporter_did, target_uri, target_type,
			reason, explanation, status,
			resolved_by, resolution_notes,
			created_at, resolved_at
		FROM admin_reports
		WHERE status = $1
		ORDER BY created_at DESC
		LIMIT $2 OFFSET $3
	`

	rows, err := r.db.QueryContext(ctx, query, status, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("failed to list admin reports by status: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("failed to close rows in ListByStatus",
				slog.String("error", closeErr.Error()),
			)
		}
	}()

	var reports []*adminreports.Report
	for rows.Next() {
		report, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		reports = append(reports, report)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating admin reports: %w", err)
	}

	return reports, nil
}

// UpdateStatus updates a report's status and resolution details.
// Resolving or dismissing sets resolved_by, resolution_notes and resolved_at;
// any other status (e.g. reopening to "open" or "reviewing") clears them.
func (r *postgresAdminReportRepo) UpdateStatus(ctx context.Context, id int64, status, resolvedBy, notes string) error {
	var query string
	var args []interface{}

	// When resolving or dismissing, set resolved_at and resolution fields
	if status == string(adminreports.StatusResolved) || status == string(adminreports.StatusDismissed) {
		query = `
			UPDATE admin_reports
			SET status = $1,
				resolved_by = $2,
				resolution_notes = $3,
				resolved_at = $4
			WHERE id = $5
		`
		args = []interface{}{status, resolvedBy, notes, time.Now(), id}
	} else {
		// Non-terminal statuses carry no resolution, so clear any left from an
		// earlier resolve or dismiss
		query = `
			UPDATE admin_reports
			SET status = $1,
				resolved_by = NULL,
				resolution_notes = NULL,
				resolved_at = NULL
			WHERE id = $2
		`
		args = []interface{}{status, id}
	}

	result, err := r.db.ExecContext(ctx, query, args...)
	if err != nil {
		// Check for constraint violations using pq.Error type
		if pqErr := extractPQError(err); pqErr != nil {
			if strings.Contains(pqErr.Constraint, "valid_status") {
				return adminreports.ErrInvalidStatus
			}
			if strings.Contains(pqErr.Constraint, "valid_reason") {
				return adminreports.ErrInvalidReason
			}
		}
		return fmt.Errorf("failed to update admin report status: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to check update result: %w", err)
	}

	if rowsAffected == 0 {
		return adminreports.ErrReportNotFound
	}

	return nil
}

// scanReport scans a single report from a database row
func scanReport(rows *sql.Rows) (*adminreports.Report, error) {
	var report adminreports.Report
	var targetType, reason, status string
	var explanation sql.NullString
	var resolvedBy sql.NullString
	var resolutionNotes sql.NullString
	var resolvedAt sql.NullTime

	err := rows.Scan(
		&report.ID, &report.ReporterDID, &report.TargetURI, &targetType,
		&reason, &explanation, &status,
		&resolvedBy, &resolutionNotes,
		&report.CreatedAt, &resolvedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to scan admin report: %w", err)
	}

	// Convert string values to typed enums
	report.TargetType = adminreports.TargetType(targetType)
	report.Reason = adminreports.Reason(reason)
	report.Status = adminreports.Status(status)

	// Convert nullable fields
	if explanation.Valid {
		report.Explanation = explanation.String
	}
	if resolvedBy.Valid {
		report.ResolvedBy = &resolvedBy.String
	}
	if resolutionNotes.Valid {
		report.ResolutionNotes = &resolutionNotes.String
	}
	if resolvedAt.Valid {
		report.ResolvedAt = &resolvedAt.Time
	}

	return &report, nil
}

// extractPQError extracts a pq.Error from an error if present
// Returns nil if the error is not a pq.Error
func extractPQError(err error) *pq.Error {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return pqErr
	}
	return nil
}

// appealLockKeySQL keys the transaction advisory lock that serializes appeals
// of one subject URI.
const appealLockKeySQL = "hashtext('admin-report-appeal:' || $1)"

// Unique indexes of migrations 104 and 119 that refuse a duplicate appeal of
// one authority.
const (
	openAppealPerSubjectIndex = "admin_reports_open_appeal_per_subject"
	appealPerVersionIndex     = "admin_reports_appeal_per_version"
)

// CreateAppeal stores an appeal report, populating ID and CreatedAt.
//
// One READ COMMITTED transaction takes the reporter's shared erasure gate, then
// re-verifies under share locks what the service read: the appealed action is
// still the active instance nsfw label decision on the subject, and the
// indexed record is still the appealed version. The locks hold both facts
// until commit, so a retraction or re-index waits for the appeal or wins
// before it.
//
// Appeals of one URI serialize on a transaction advisory lock, and an open
// instance appeal is checked for under it before inserting; an open community
// appeal of the subject is independent. A duplicate at the same
// CID would violate both unique indexes; the check makes "already open" the
// answer deterministically, also when two appeals race. The unique indexes
// stay the backstop. An appeal is not a community report, so no community
// moderator notification is bumped.
func (r *postgresAdminReportRepo) CreateAppeal(ctx context.Context, report *adminreports.Report) error {
	if report.SubjectCID == nil || report.AppealedActionID == nil {
		return fmt.Errorf("%w: an appeal names its subject CID and appealed action", adminreports.ErrInvalidAppeal)
	}
	report.CommunityDID = nil

	tx, err := beginAppealTx(ctx, r.db, report.ReporterDID, report.TargetURI)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	openAppeal, err := openAppealExistsTx(ctx, tx, report.TargetURI, nil)
	if err != nil {
		return err
	}
	if openAppeal {
		return adminreports.ErrAppealAlreadyOpen
	}

	activeActionID, err := activeInstanceNSFWLabelTx(ctx, tx, r.gates.AuthorityDID(), report.TargetURI, true)
	if err != nil {
		return err
	}
	if activeActionID != *report.AppealedActionID {
		return adminreports.ErrNoActiveLabel
	}
	indexed, err := readAppealRecord(ctx, tx, report.TargetURI, true)
	if err != nil {
		return err
	}
	if indexed.cid != *report.SubjectCID {
		return adminreports.ErrSubjectChanged
	}

	if err := insertAppealTx(ctx, tx, report); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit appeal: %w", err)
	}
	return nil
}

// beginAppealTx opens the READ COMMITTED transaction that creates an appeal of
// targetURI: it takes the appellant's shared erasure gate (an erased appellant
// is ErrReporterErased) and the transaction advisory lock that serializes
// appeals of the subject, instance and community alike.
func beginAppealTx(ctx context.Context, db *sql.DB, reporterDID, targetURI string) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin appeal creation: %w", err)
	}
	erased, err := erasureGateTx(ctx, tx, reporterDID)
	if err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("check appellant erasure: %w", err)
	}
	if erased {
		_ = tx.Rollback()
		return nil, adminreports.ErrReporterErased
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(`+appealLockKeySQL+`)`, targetURI); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("lock appeals of subject: %w", err)
	}
	return tx, nil
}

// openAppealExistsTx reports whether targetURI has an undecided appeal of the
// authority communityDID names (nil is the instance).
func openAppealExistsTx(ctx context.Context, tx *sql.Tx, targetURI string, communityDID *string) (bool, error) {
	var openAppeal bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM admin_reports
			WHERE reason = 'appeal' AND target_uri = $1 AND status IN ('open', 'reviewing')
			  AND community_did IS NOT DISTINCT FROM $2)
	`, targetURI, communityDID).Scan(&openAppeal); err != nil {
		return false, fmt.Errorf("check open appeal: %w", err)
	}
	return openAppeal, nil
}

// insertAppealTx inserts report as an open appeal, populating ID, CreatedAt,
// Reason and Status. A duplicate refused by a unique index of migration 119 is
// ErrAppealAlreadyOpen or ErrAlreadyAppealed.
func insertAppealTx(ctx context.Context, tx *sql.Tx, report *adminreports.Report) error {
	var explanation *string
	if report.Explanation != "" {
		explanation = &report.Explanation
	}
	err := tx.QueryRowContext(ctx, `
		INSERT INTO admin_reports (
			reporter_did, target_uri, target_type, reason, explanation, status,
			subject_cid, appealed_action_id, community_did
		) VALUES ($1, $2, $3, 'appeal', $4, 'open', $5, $6, $7)
		RETURNING id, created_at
	`, report.ReporterDID, report.TargetURI, string(report.TargetType), explanation,
		*report.SubjectCID, *report.AppealedActionID, report.CommunityDID,
	).Scan(&report.ID, &report.CreatedAt)
	if err != nil {
		if pqErr := extractPQError(err); pqErr != nil && pqErr.Code == "23505" {
			switch pqErr.Constraint {
			case openAppealPerSubjectIndex:
				return adminreports.ErrAppealAlreadyOpen
			case appealPerVersionIndex:
				return adminreports.ErrAlreadyAppealed
			}
		}
		return fmt.Errorf("insert appeal: %w", err)
	}
	report.Reason = adminreports.ReasonAppeal
	report.Status = adminreports.StatusOpen
	return nil
}

// AppealSubject reads the indexed state of an appealed subject: the record's
// author (for a legacy community post, posts.author_did, not the community
// that owns the repository), its CID, and the active instance nsfw label
// decision by this instance. A row deleted by its author is still indexed, as
// the moderation reads treat it.
func (r *postgresAdminReportRepo) AppealSubject(ctx context.Context, uri string) (*adminreports.AppealSubject, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin appeal subject read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	record, err := readAppealRecord(ctx, tx, uri, false)
	if err != nil {
		return nil, err
	}
	actionID, err := activeInstanceNSFWLabelTx(ctx, tx, r.gates.AuthorityDID(), uri, false)
	if err != nil {
		return nil, err
	}
	return &adminreports.AppealSubject{
		URI:                 uri,
		CID:                 record.cid,
		AuthorDID:           record.authorDID,
		TargetType:          record.targetType,
		ActiveLabelActionID: actionID,
	}, nil
}

// appealRecord is the indexed post or comment an appeal names.
type appealRecord struct {
	cid        string
	authorDID  string
	targetType adminreports.TargetType
}

// readAppealRecord reads the indexed post or comment at uri, chosen by the
// URI's collection, optionally under a share lock. A URI in another collection
// or with no indexed row is adminreports.ErrSubjectNotIndexed.
func readAppealRecord(ctx context.Context, tx *sql.Tx, uri string, lock bool) (*appealRecord, error) {
	parsed, err := syntax.ParseATURI(uri)
	if err != nil {
		return nil, adminreports.ErrSubjectNotIndexed
	}
	var query string
	record := appealRecord{}
	switch parsed.Collection().String() {
	case moderation.LegacyPostCollection, moderation.PostV2Collection:
		query = `SELECT cid, author_did FROM posts WHERE uri = $1`
		record.targetType = adminreports.TargetTypePost
	case moderation.CommentCollection:
		query = `SELECT cid, commenter_did FROM comments WHERE uri = $1`
		record.targetType = adminreports.TargetTypeComment
	default:
		return nil, adminreports.ErrSubjectNotIndexed
	}
	if lock {
		query += ` FOR SHARE`
	}
	err = tx.QueryRowContext(ctx, query, uri).Scan(&record.cid, &record.authorDID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, adminreports.ErrSubjectNotIndexed
	}
	if err != nil {
		return nil, fmt.Errorf("read appeal subject record: %w", err)
	}
	return &record, nil
}

// activeInstanceNSFWLabelTx returns the action ID of the active instance-scope
// nsfw label decision by authorityDID on uri, or "" when there is none. With
// lock, it share-locks the decision row so the label stays active until commit.
func activeInstanceNSFWLabelTx(ctx context.Context, tx *sql.Tx, authorityDID, uri string, lock bool) (string, error) {
	if authorityDID == "" {
		return "", nil
	}
	query := `
		SELECT active_action_id FROM moderation_decisions
		WHERE kind = 'label' AND value = $3 AND active AND authority_did = $1
		  AND scope_kind = 'instance' AND subject_uri = $2`
	if lock {
		query += `
		FOR SHARE`
	}
	var actionID string
	err := tx.QueryRowContext(ctx, query, authorityDID, uri, moderation.LabelNSFW).Scan(&actionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read active instance nsfw label: %w", err)
	}
	return actionID, nil
}

// appealColumns are the admin_reports columns scanAppeal reads, in order.
const appealColumns = `
	id, reporter_did, target_uri, target_type, reason, explanation, status,
	resolved_by, resolution_notes, created_at, resolved_at,
	subject_cid, appealed_action_id, appeal_outcome, resolution_idempotency_key, community_did`

// scanAppeal scans one row of appealColumns.
func scanAppeal(row rowScanner) (*adminreports.Report, error) {
	var report adminreports.Report
	var targetType, reason, status string
	var explanation, resolvedBy, resolutionNotes sql.NullString
	var subjectCID, appealedActionID, appealOutcome, idempotencyKey, communityDID sql.NullString
	var resolvedAt sql.NullTime
	if err := row.Scan(
		&report.ID, &report.ReporterDID, &report.TargetURI, &targetType, &reason, &explanation, &status,
		&resolvedBy, &resolutionNotes, &report.CreatedAt, &resolvedAt,
		&subjectCID, &appealedActionID, &appealOutcome, &idempotencyKey, &communityDID,
	); err != nil {
		return nil, err
	}
	report.TargetType = adminreports.TargetType(targetType)
	report.Reason = adminreports.Reason(reason)
	report.Status = adminreports.Status(status)
	report.Explanation = explanation.String
	report.ResolvedBy = nullStringPointer(resolvedBy)
	report.ResolutionNotes = nullStringPointer(resolutionNotes)
	if resolvedAt.Valid {
		report.ResolvedAt = &resolvedAt.Time
	}
	report.SubjectCID = nullStringPointer(subjectCID)
	report.AppealedActionID = nullStringPointer(appealedActionID)
	report.AppealOutcome = nullStringPointer(appealOutcome)
	report.ResolutionIdempotencyKey = nullStringPointer(idempotencyKey)
	report.CommunityDID = nullStringPointer(communityDID)
	return &report, nil
}

// appealQueueCursor is the position after the last appeal of a page.
type appealQueueCursor struct {
	CreatedAt time.Time `json:"t"`
	ID        int64     `json:"i"`
}

func encodeAppealQueueCursor(appeal *adminreports.Report) (string, error) {
	raw, err := json.Marshal(appealQueueCursor{CreatedAt: appeal.CreatedAt.UTC(), ID: appeal.ID})
	if err != nil {
		return "", fmt.Errorf("encode appeal queue cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeAppealQueueCursor(cursor string) (*appealQueueCursor, error) {
	if cursor == "" {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, fmt.Errorf("%w: malformed cursor", adminreports.ErrInvalidAppeal)
	}
	var decoded appealQueueCursor
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.ID <= 0 || decoded.CreatedAt.IsZero() {
		return nil, fmt.Errorf("%w: malformed cursor", adminreports.ErrInvalidAppeal)
	}
	return &decoded, nil
}

// ListOpenAppeals returns a page of undecided (open or reviewing) instance
// appeals (a community appeal is its community's to decide),
// newest first (created_at, then ID, descending), and the cursor of the next
// page, empty on the last.
// A malformed cursor is adminreports.ErrInvalidAppeal.
func (r *postgresAdminReportRepo) ListOpenAppeals(ctx context.Context, limit int, cursor string) ([]*adminreports.Report, string, error) {
	if limit <= 0 {
		limit = adminreports.DefaultAppealQueueLimit
	}
	after, err := decodeAppealQueueCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	var afterTime sql.NullTime
	var afterID sql.NullInt64
	if after != nil {
		afterTime = sql.NullTime{Time: after.CreatedAt, Valid: true}
		afterID = sql.NullInt64{Int64: after.ID, Valid: true}
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT `+appealColumns+`
		FROM admin_reports
		WHERE reason = 'appeal' AND status IN ('open', 'reviewing') AND community_did IS NULL
		  AND ($2::timestamptz IS NULL OR (created_at, id) < ($2::timestamptz, $3::bigint))
		ORDER BY created_at DESC, id DESC
		LIMIT $1`, limit+1, afterTime, afterID)
	if err != nil {
		return nil, "", fmt.Errorf("list open appeals: %w", err)
	}
	defer func() { _ = rows.Close() }()

	appeals := []*adminreports.Report{}
	for rows.Next() {
		appeal, err := scanAppeal(rows)
		if err != nil {
			return nil, "", fmt.Errorf("scan open appeal: %w", err)
		}
		appeals = append(appeals, appeal)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("iterate open appeals: %w", err)
	}
	if len(appeals) <= limit {
		return appeals, "", nil
	}
	appeals = appeals[:limit]
	next, err := encodeAppealQueueCursor(appeals[limit-1])
	if err != nil {
		return nil, "", err
	}
	return appeals, next, nil
}

// GetAppeal returns the report with the given ID, appeal or not, unless it is
// a community appeal; an unknown ID or a community appeal is
// adminreports.ErrReportNotFound, so the instance admins never decide a
// community's appeal.
func (r *postgresAdminReportRepo) GetAppeal(ctx context.Context, id int64) (*adminreports.Report, error) {
	appeal, err := scanAppeal(r.db.QueryRowContext(ctx, `SELECT `+appealColumns+` FROM admin_reports WHERE id = $1 AND community_did IS NULL`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("appeal %d: %w", id, adminreports.ErrReportNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("read appeal %d: %w", id, err)
	}
	return appeal, nil
}

// DenyOpenAppeal resolves an undecided (open or reviewing) instance appeal as
// denied by adminDID with idempotencyKey at now and, in the same transaction,
// writes the appellant's appealResolved notification; a failed write leaves
// the appeal undecided. False when no undecided instance appeal has the ID.
func (r *postgresAdminReportRepo) DenyOpenAppeal(ctx context.Context, id int64, adminDID, idempotencyKey string, now time.Time) (denied bool, err error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, fmt.Errorf("begin denial of appeal %d: %w", id, err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, rollbackErr)
		}
	}()
	var appellantDID, subjectURI, subjectCID string
	var rootPostURI sql.NullString
	err = tx.QueryRowContext(ctx, `
		UPDATE admin_reports
		SET status = 'resolved', appeal_outcome = 'denied', resolved_by = $2,
		    resolved_at = $3, resolution_idempotency_key = $4
		FROM moderation_actions appealed
		WHERE admin_reports.id = $1 AND admin_reports.status IN ('open', 'reviewing')
		  AND admin_reports.reason = 'appeal' AND admin_reports.community_did IS NULL
		  AND appealed.id = admin_reports.appealed_action_id
		RETURNING admin_reports.reporter_did, admin_reports.target_uri, admin_reports.subject_cid,
		          appealed.subject_root_uri`,
		id, adminDID, now, idempotencyKey).Scan(&appellantDID, &subjectURI, &subjectCID, &rootPostURI)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("deny appeal %d: %w", id, err)
	}
	if err := writeModerationNotificationTx(ctx, tx, r.gates, moderation.ModerationNotification{
		Reason: moderation.NotificationReasonAppealResolved, EventID: strconv.FormatInt(id, 10),
		RecipientDID: appellantDID, SubjectURI: subjectURI, SubjectCID: subjectCID, RootPostURI: rootPostURI.String,
		AppealOutcome: moderation.AppealOutcomeDenied,
	}); err != nil {
		return false, fmt.Errorf("notify denial of appeal %d: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit denial of appeal %d: %w", id, err)
	}
	return true, nil
}
