package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

// The Postgres side of the community content label procedures
// (labelContent and retractContentLabel): the subject's label state read
// under the action's locks, the label budget, the retraction's community
// resolved from the label decision, and the local effect of a completed label
// intent, which goes through chunk 01's content label records
// (community_content_label_repo.go) so the procedures and the firehose keep
// one mark lifecycle.

// CommunityLabelSubject reads the subject's community label state for value
// in communityDID, the community the action resolved to, in the action
// transaction. ShownCommunityDID is the community the subject is shown in (a
// post's own, a comment's through its parent chain, deleted or not), "" when
// that does not resolve. Indexed is whether the subject is shown in
// communityDID and not deleted by its author; ActiveMark whether
// communityDID's label decision with value is active; the removal flags
// whether communityDID or the instance has an active removal of it (or, for a
// post shown there, its admission is removed); Version is the subject's
// version in communityDID.
func (t *communityActionTransaction) CommunityLabelSubject(ctx context.Context, subjectURI, value, communityDID string) (moderation.CommunityLabelSubjectState, error) {
	uri, err := syntax.ParseATURI(subjectURI)
	if err != nil {
		return moderation.CommunityLabelSubjectState{}, fmt.Errorf("label subject %q is not an AT-URI: %w", subjectURI, err)
	}
	state := moderation.CommunityLabelSubjectState{
		CommunityDID: communityDID,
		Comment:      uri.Collection().String() == moderation.CommentCollection,
	}
	var live bool
	if state.Comment {
		err = t.tx.QueryRowContext(ctx, `SELECT cid, deleted_at IS NULL FROM comments WHERE uri = $1`,
			subjectURI).Scan(&state.CID, &live)
		if err == nil {
			_, shownCommunity, resolved, chainErr := threadRootCommunity(ctx, t.tx, subjectURI)
			if chainErr != nil {
				return moderation.CommunityLabelSubjectState{}, chainErr
			}
			if resolved {
				state.ShownCommunityDID = shownCommunity
			}
		}
	} else {
		var admission string
		err = t.tx.QueryRowContext(ctx, `
			SELECT p.cid, p.deleted_at IS NULL, p.community_did, COALESCE(a.status, '')
			FROM posts p
			LEFT JOIN community_post_admissions a ON a.community_did = p.community_did AND a.post_uri = p.uri
			WHERE p.uri = $1
		`, subjectURI).Scan(&state.CID, &live, &state.ShownCommunityDID, &admission)
		state.AdmissionStatus = admission
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return moderation.CommunityLabelSubjectState{}, fmt.Errorf("read label subject %s: %w", subjectURI, err)
	}

	state.Indexed = live && state.ShownCommunityDID == communityDID
	if !state.Indexed {
		state.AdmissionStatus = ""
	}
	err = t.tx.QueryRowContext(ctx, `
		SELECT
		    EXISTS (SELECT 1 FROM moderation_decisions
		            WHERE subject_uri = $1 AND scope_kind = 'community' AND scope_community_did = $2
		              AND kind = 'label' AND value = $3 AND active),
		    EXISTS (SELECT 1 FROM moderation_decisions
		            WHERE subject_uri = $1 AND scope_kind = 'community' AND scope_community_did = $2
		              AND kind = 'removal' AND active),
		    EXISTS (SELECT 1 FROM moderation_decisions
		            WHERE subject_uri = $1 AND scope_kind = 'instance' AND kind = 'removal' AND active),
		    COALESCE((SELECT version FROM community_subject_versions WHERE community_did = $2 AND subject = $1), 0)
	`, subjectURI, communityDID, value).Scan(&state.ActiveMark, &state.RemovedByCommunity,
		&state.RemovedByInstance, &state.Version)
	if err != nil {
		return moderation.CommunityLabelSubjectState{}, fmt.Errorf("read the community label state of %s in %s: %w",
			subjectURI, communityDID, err)
	}
	return state, nil
}

// contentLabelTargetURIPattern matches the target URI of a content label
// intent in any community.
const contentLabelTargetURIPattern = "at://%/" + moderation.ContentLabelCollection + "/%"

// RecentCommunityLabels counts, in the community since since, the local, not
// admin-acting label and retract-label actions plus the open, not
// admin-acting content label intents (created in the window, whatever their
// expiry, until they settle): by actorDID, and by anyone. Removals, bans and
// inherited actions (records written outside Coves, and the system demote
// and re-apply of a moved comment's mark) do not count.
func (t *communityActionTransaction) RecentCommunityLabels(ctx context.Context, communityDID, actorDID string, since time.Time) (int, int, error) {
	var byActor, byCommunity int
	err := t.tx.QueryRowContext(ctx, `
		WITH labels AS (
			SELECT actor_did FROM moderation_actions
			WHERE scope_kind = 'community' AND scope_community_did = $1
			  AND action IN ('label', 'retract-label')
			  AND origin = 'local' AND NOT admin_acting
			  AND created_at > $3
			UNION ALL
			SELECT actor_did FROM community_write_intents
			WHERE community_did = $1 AND state = 'open' AND NOT admin_acting
			  AND action IN ('label', 'retract-label') AND target_uri LIKE $4
			  AND created_at > $3
		)
		SELECT COUNT(*) FILTER (WHERE actor_did = $2), COUNT(*) FROM labels
	`, communityDID, actorDID, since.UTC(), contentLabelTargetURIPattern).Scan(&byActor, &byCommunity)
	if err != nil {
		return 0, 0, fmt.Errorf("count recent community labels in %s: %w", communityDID, err)
	}
	return byActor, byCommunity, nil
}

// communityContentLabelResolver resolves a retraction's community from the
// subject's community-scope label decision.
type communityContentLabelResolver struct {
	db *sql.DB
}

// NewCommunityContentLabelResolver builds the resolver over db.
func NewCommunityContentLabelResolver(db *sql.DB) moderation.CommunityContentLabelResolver {
	return &communityContentLabelResolver{db: db}
}

// LabelDecisionCommunity returns the community of the subject's
// community-scope label decision with value: the active one, else the one
// whose label is the latest (action IDs are monotonic); "" when there is none.
func (r *communityContentLabelResolver) LabelDecisionCommunity(ctx context.Context, subjectURI, value string) (string, error) {
	var communityDID string
	err := r.db.QueryRowContext(ctx, `
		SELECT scope_community_did FROM moderation_decisions
		WHERE subject_uri = $1 AND scope_kind = 'community' AND kind = 'label' AND value = $2
		ORDER BY active DESC, active_action_id DESC
		LIMIT 1
	`, subjectURI, value).Scan(&communityDID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the community label decision on %s: %w", subjectURI, err)
	}
	return communityDID, nil
}

// LegacyPostAuthor returns the legacy post's indexed author, "" when it is
// not indexed.
func (r *communityContentLabelResolver) LegacyPostAuthor(ctx context.Context, postURI string) (string, error) {
	var authorDID string
	err := r.db.QueryRowContext(ctx, `SELECT author_did FROM posts WHERE uri = $1`, postURI).Scan(&authorDID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the author of legacy post %s: %w", postURI, err)
	}
	return authorDID, nil
}

// isContentLabelIntent reports whether the intent writes a community
// contentLabel record.
func isContentLabelIntent(intent moderation.CommunityIntent) bool {
	uri, err := syntax.ParseATURI(intent.TargetURI)
	return err == nil && uri.Collection().String() == moderation.ContentLabelCollection
}

// contentLabelIntentRecord is the part of a label intent's contentLabel
// record body the index keeps.
type contentLabelIntentRecord struct {
	Subject struct {
		URI string `json:"uri"`
		CID string `json:"cid"`
	} `json:"subject"`
	Val       string `json:"val"`
	CreatedAt string `json:"createdAt"`
}

// decodeContentLabelIntent is the contentLabel record a label intent writes,
// as chunk 01's records index takes it, at recordCID.
func decodeContentLabelIntent(intent moderation.CommunityIntent, recordCID string) (moderation.CommunityContentLabel, error) {
	var body contentLabelIntentRecord
	if err := json.Unmarshal(intent.Record, &body); err != nil {
		return moderation.CommunityContentLabel{}, fmt.Errorf("decode content label intent %s's record: %w", intent.ID, err)
	}
	if body.Subject.URI != intent.SubjectURI || body.Subject.CID == "" {
		return moderation.CommunityContentLabel{}, fmt.Errorf("content label intent %s's record names another subject", intent.ID)
	}
	createdAt, err := time.Parse(time.RFC3339, body.CreatedAt)
	if err != nil {
		return moderation.CommunityContentLabel{}, fmt.Errorf("content label intent %s's record has invalid createdAt %q: %w",
			intent.ID, body.CreatedAt, err)
	}
	return moderation.CommunityContentLabel{
		RepositoryDID: intent.CommunityDID, RecordKey: intentRecordKey(intent.TargetURI), RecordCID: recordCID,
		SubjectURI: body.Subject.URI, SubjectCID: body.Subject.CID, Value: body.Val, RecordCreatedAt: createdAt.UTC(),
	}, nil
}

// completeLabelIntent applies a content label intent's local effect in the
// action transaction through chunk 01's record lifecycle. The record's rev
// gate is stamped at commit.GateRev, so the commit's firehose copy is no new
// change. A label (create) indexes the record and reconciles it with the
// intent's actor, so its application is the one local label action; a
// retraction (delete) drops the record and retracts an applied mark with the
// actor. When the record was already indexed as the intent left it (an
// unmatched firehose copy of the commit came first), that copy's inherited
// action is attributed to the actor instead of logging a second. A label on
// a subject whose author was erased indexes nothing and logs nothing. Each change
// to the decision advances the subject's version once; then the intent
// completes and its idempotency record is saved.
func (t *communityActionTransaction) completeLabelIntent(ctx context.Context, intent moderation.CommunityIntent, commit moderation.CommunityCommit, idempotencyTTL time.Duration) (moderation.CommunityActionResult, error) {
	result, _, err := completeLabelIntentTx(ctx, t.tx, t.gates, intent, commit, idempotencyTTL)
	return result, err
}

// completeLabelIntentTx is completeLabelIntent, also reporting the record
// outcome, for the firehose paths that complete an intent. gates gate the
// recipients of the notifications the label or retraction writes.
func completeLabelIntentTx(ctx context.Context, tx *sql.Tx, gates notifications.ModerationOutcomeGates, intent moderation.CommunityIntent, commit moderation.CommunityCommit, idempotencyTTL time.Duration) (moderation.CommunityActionResult, moderation.CommunityContentLabelOutcome, error) {
	if commit.GateRev == "" {
		return moderation.CommunityActionResult{}, "", fmt.Errorf("complete community content label intent %s: no gate rev", intent.ID)
	}
	// A label on a subject whose author was erased indexes nothing: erasure
	// deletes the contentLabel records on the author's subjects, and a row
	// written after it would outlive it. The intent's subject DID is that
	// author, whose shared erasure gate every caller already holds, taken
	// first (the action's lock, intentLock, or RecordContentLabel), so this
	// read waits on nothing. A retraction only ends a mark, so it still
	// retracts the decision the erasure left active.
	erased := false
	if intent.Op != "delete" && intent.SubjectDID != "" {
		var err error
		if erased, err = erasureGateTx(ctx, tx, intent.SubjectDID); err != nil {
			return moderation.CommunityActionResult{}, "", err
		}
	}
	current, err := stampIntentRecordGate(ctx, tx, intent.TargetURI, commit.GateRev)
	if err != nil {
		return moderation.CommunityActionResult{}, "", err
	}
	if err := lockContentLabelSubject(ctx, tx, intent.SubjectURI); err != nil {
		return moderation.CommunityActionResult{}, "", err
	}
	actor := &contentLabelActor{actorDID: intent.ActorDID, adminActing: intent.AdminActing, createdAt: commit.CompletedAt}
	recordKey := intentRecordKey(intent.TargetURI)
	outcome := moderation.CommunityContentLabelDiscarded
	var actionID string
	switch {
	case erased:
	case intent.Op == "delete":
		outcome, actionID, err = retractLocalContentLabel(ctx, tx, gates, intent, recordKey, current, actor)
	default:
		outcome, actionID, err = applyLocalContentLabel(ctx, tx, gates, intent, commit, current, actor)
	}
	if err != nil {
		return moderation.CommunityActionResult{}, "", err
	}
	version, err := communityPostVersion(ctx, tx, intent.CommunityDID, intent.SubjectURI)
	if err != nil {
		return moderation.CommunityActionResult{}, "", err
	}
	result, err := saveCompletedIntentTx(ctx, tx, intent, commit, moderation.CommunityActionResult{
		CommunityDID: intent.CommunityDID,
		RecordURI:    intent.TargetURI,
		ActionID:     actionID,
		Version:      version,
	}, commit.CompletedAt, idempotencyTTL)
	return result, outcome, err
}

// applyLocalContentLabel indexes the record a label intent wrote and
// reconciles it with the intent's actor, returning the label action: the one
// that applied it now, or the inherited one an unmatched firehose copy logged
// first, attributed to the actor. A record whose gate already holds a later
// change, or whose mark stays held (its subject no longer resolves to the
// community), logs the actor's label without changing the index.
func applyLocalContentLabel(ctx context.Context, tx *sql.Tx, gates notifications.ModerationOutcomeGates, intent moderation.CommunityIntent, commit moderation.CommunityCommit, current bool, actor *contentLabelActor) (moderation.CommunityContentLabelOutcome, string, error) {
	recordCID := commit.RecordCID
	if recordCID == "" {
		var err error
		if recordCID, err = recordBodyCID(intent.Record); err != nil {
			return "", "", fmt.Errorf("the CID of community content label intent %s's record: %w", intent.ID, err)
		}
	}
	label, err := decodeContentLabelIntent(intent, recordCID)
	if err != nil {
		return "", "", err
	}
	subject, err := syntax.ParseATURI(label.SubjectURI)
	if err != nil {
		return "", "", fmt.Errorf("content label intent %s's subject: %w", intent.ID, err)
	}
	record := contentLabelRecordState{
		subjectURI: label.SubjectURI, subjectCID: label.SubjectCID,
		subjectCollection: subject.Collection().String(), value: label.Value,
	}
	if !current {
		return attributeOrInsertContentLabelAction(ctx, tx, intent, record, moderation.ActionLabel, actor)
	}
	if err := storeContentLabelRecordTx(ctx, tx, label, record.subjectCollection); err != nil {
		return "", "", err
	}
	var priorState string
	var priorApplyID sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT state, apply_action_id FROM community_content_label_records
		WHERE repository_did = $1 AND record_key = $2
	`, label.RepositoryDID, label.RecordKey).Scan(&priorState, &priorApplyID); err != nil {
		return "", "", fmt.Errorf("read community content label record: %w", err)
	}
	if priorState == "applied" {
		// The firehose indexed the commit first without matching the intent:
		// its label is this intent's.
		if err := attributeContentLabelAction(ctx, tx, priorApplyID.String, actor); err != nil {
			return "", "", err
		}
		return moderation.CommunityContentLabelApplied, priorApplyID.String, nil
	}
	outcome, actionID, err := reconcileContentLabelAs(ctx, tx, gates, label.RepositoryDID, label.RecordKey, actor)
	if err != nil {
		return "", "", err
	}
	if actionID != "" {
		return outcome, actionID, nil
	}
	inserted, err := insertCommunityContentLabelAction(ctx, tx, intent.CommunityDID, record,
		moderation.ActionLabel, "", record.subjectCID, "", "", actor)
	if err != nil {
		return "", "", err
	}
	return outcome, inserted.ID, nil
}

// retractLocalContentLabel drops the record a retract intent deleted and
// retracts its applied mark with the intent's actor, returning the
// retract-label. When the index no longer holds the record but the
// community's label decision on the subject is still active (the subject's
// author was erased), the actor retracts that decision. When the index no
// longer holds the record otherwise, or the gate already holds a later
// change, the inherited retract-label an unmatched
// firehose delete logged since the intent was created is attributed to the
// actor; with none, the actor's retract-label is logged.
func retractLocalContentLabel(ctx context.Context, tx *sql.Tx, gates notifications.ModerationOutcomeGates, intent moderation.CommunityIntent, recordKey string, current bool, actor *contentLabelActor) (moderation.CommunityContentLabelOutcome, string, error) {
	subject, err := syntax.ParseATURI(intent.SubjectURI)
	if err != nil {
		return "", "", fmt.Errorf("content label intent %s's subject: %w", intent.ID, err)
	}
	record := contentLabelRecordState{
		subjectURI: intent.SubjectURI, subjectCollection: subject.Collection().String(),
		value: moderation.CommunityContentLabelValueNSFW,
	}
	indexed := false
	if current {
		err := tx.QueryRowContext(ctx, `
			DELETE FROM community_content_label_records
			WHERE repository_did = $1 AND record_key = $2
			RETURNING subject_uri, subject_cid, subject_collection, value, state, apply_action_id
		`, intent.CommunityDID, recordKey).Scan(&record.subjectURI, &record.subjectCID, &record.subjectCollection,
			&record.value, &record.state, &record.applyActionID)
		indexed = err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", "", fmt.Errorf("delete community content label record: %w", err)
		}
	}
	if current && !indexed {
		// Erasure of the subject's author deletes the record row but keeps
		// the decision: the actor retracts that decision.
		err := tx.QueryRowContext(ctx, `
			SELECT active_action_id FROM moderation_decisions
			WHERE authority_did = $1 AND scope_kind = 'community' AND scope_community_did = $1
			  AND subject_uri = $2 AND kind = 'label' AND value = $3 AND active
			FOR UPDATE
		`, intent.CommunityDID, intent.SubjectURI, record.value).Scan(&record.applyActionID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", "", fmt.Errorf("read the active community label decision on %s: %w", intent.SubjectURI, err)
		}
		if err == nil {
			retractID, err := retractCommunityContentLabel(ctx, tx, gates, intent.CommunityDID, record, "", actor)
			if err != nil {
				return "", "", err
			}
			return moderation.CommunityContentLabelRetracted, retractID,
				advanceCommunitySubjectVersion(ctx, tx, intent.CommunityDID, intent.SubjectURI)
		}
	}
	if !indexed {
		return attributeOrInsertContentLabelAction(ctx, tx, intent, record, moderation.ActionRetractLabel, actor)
	}
	if record.state != "applied" {
		inserted, err := insertCommunityContentLabelAction(ctx, tx, intent.CommunityDID, record,
			moderation.ActionRetractLabel, "", "", "", "", actor)
		if err != nil {
			return "", "", err
		}
		return moderation.CommunityContentLabelDiscarded, inserted.ID, nil
	}
	retractID, err := retractCommunityContentLabel(ctx, tx, gates, intent.CommunityDID, record, "", actor)
	if err != nil {
		return "", "", err
	}
	return moderation.CommunityContentLabelRetracted, retractID,
		advanceCommunitySubjectVersion(ctx, tx, intent.CommunityDID, intent.SubjectURI)
}

// attributeOrInsertContentLabelAction attributes to actor the latest
// actorless inherited community action (label or retract-label) of the
// intent's subject and value in its community logged since the intent was
// created, the firehose's record of the commit, and returns it; with none, it
// logs the actor's action without changing the index.
func attributeOrInsertContentLabelAction(ctx context.Context, tx *sql.Tx, intent moderation.CommunityIntent, record contentLabelRecordState, action string, actor *contentLabelActor) (moderation.CommunityContentLabelOutcome, string, error) {
	outcome := moderation.CommunityContentLabelApplied
	if action == moderation.ActionRetractLabel {
		outcome = moderation.CommunityContentLabelRetracted
	}
	var actionID string
	err := tx.QueryRowContext(ctx, `
		SELECT id FROM moderation_actions
		WHERE scope_kind = 'community' AND scope_community_did = $1 AND subject_uri = $2
		  AND action = $3 AND label_value = $4 AND origin = $5 AND actor_did = ''
		  AND reason IS DISTINCT FROM $6 AND created_at >= $7
		ORDER BY created_at DESC, id DESC
		LIMIT 1
	`, intent.CommunityDID, intent.SubjectURI, action, record.value, moderation.OriginInherited,
		moderation.ReasonSubjectMoved, intent.CreatedAt.UTC()).Scan(&actionID)
	if errors.Is(err, sql.ErrNoRows) {
		inserted, err := insertCommunityContentLabelAction(ctx, tx, intent.CommunityDID, record, action, "",
			record.subjectCID, "", "", actor)
		if err != nil {
			return "", "", err
		}
		return outcome, inserted.ID, nil
	}
	if err != nil {
		return "", "", fmt.Errorf("read the subject's inherited community %s: %w", action, err)
	}
	return outcome, actionID, attributeContentLabelAction(ctx, tx, actionID, actor)
}

// attributeContentLabelAction names actor on an actorless inherited label or
// retract-label, making it local, and as the resolver of the community
// appeals that retract-label granted with no resolver; an action that
// already names an actor is left alone. The notifications the action wrote
// are attributed with it (attributeContentLabelNotificationsTx). An actor whose account was erased
// (the intent completed after it) is not named as a resolver: erasure clears
// admin_reports.resolved_by. The actor's shared erasure gate is already held,
// taken before the subject lock and the record row (lockCommunityAction for
// a local completion and the sweep; gateContentLabelIntentActors for a
// firehose copy), so taking it here waits on nothing.
func attributeContentLabelAction(ctx context.Context, tx *sql.Tx, actionID string, actor *contentLabelActor) error {
	result, err := tx.ExecContext(ctx, `
		UPDATE moderation_actions SET actor_did = $2, admin_acting = $3, origin = $4
		WHERE id = $1 AND origin = $5 AND actor_did = ''
	`, actionID, actor.actorDID, actor.adminActing, moderation.OriginLocal, moderation.OriginInherited)
	if err != nil {
		return fmt.Errorf("attribute community content label action %s: %w", actionID, err)
	}
	attributed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count attributed community content label action %s: %w", actionID, err)
	}
	if attributed == 0 {
		return nil
	}
	if err := attributeContentLabelNotificationsTx(ctx, tx, actionID, actor.actorDID); err != nil {
		return err
	}
	erased, err := erasureGateTx(ctx, tx, actor.actorDID)
	if err != nil {
		return fmt.Errorf("attribute community appeals granted by action %s: %w", actionID, err)
	}
	if erased {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE admin_reports SET resolved_by = $2
		WHERE granted_by_action_id = $1 AND reason = 'appeal' AND community_did IS NOT NULL
		  AND resolved_by IS NULL
	`, actionID, actor.actorDID); err != nil {
		return fmt.Errorf("attribute community appeals granted by action %s: %w", actionID, err)
	}
	return nil
}

// attributeContentLabelNotificationsTx attributes to actorDID the actorless
// notifications of the community label action actionID, in the
// attribution's transaction, after the precedent of
// attributeRestoreNotificationTx: the label's contentLabeled row and the
// appealResolved rows of the appeals the action granted are deleted when the
// actor is their recipient (a self-mark, or a grant of the actor's own
// appeal, notifies nobody); otherwise those rows name the actor as moderator,
// unless the actor's account is erased (moderatorNameableTx). An action that
// wrote no row changes nothing.
func attributeContentLabelNotificationsTx(ctx context.Context, tx *sql.Tx, actionID, actorDID string) error {
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM notifications
		WHERE recipient_did = $3 AND moderation_detail->>'labelScope' = $4
		  AND ((reason = $1 AND event_id = $2)
		    OR (reason = $5 AND event_id IN (
		        SELECT id::text FROM admin_reports
		        WHERE granted_by_action_id = $2 AND reason = 'appeal' AND community_did IS NOT NULL)))
	`, string(notifications.ReasonContentLabeled), actionID, actorDID, string(notifications.LabelScopeCommunity),
		string(notifications.ReasonAppealResolved)); err != nil {
		return fmt.Errorf("delete the actor's own notifications of action %s: %w", actionID, err)
	}
	named, err := moderatorNameableTx(ctx, tx, actorDID)
	if err != nil || !named {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE notifications
		SET moderation_detail = jsonb_set(moderation_detail, '{moderatorDid}', to_jsonb($4::text))
		WHERE moderation_detail->>'labelScope' = $5
		  AND ((reason = $1 AND event_id = $3)
		    OR (reason = $2 AND event_id IN (
		        SELECT id::text FROM admin_reports
		        WHERE granted_by_action_id = $3 AND reason = 'appeal' AND community_did IS NOT NULL)))
	`, string(notifications.ReasonContentLabeled), string(notifications.ReasonAppealResolved), actionID, actorDID,
		string(notifications.LabelScopeCommunity)); err != nil {
		return fmt.Errorf("name the moderator of the notifications of action %s: %w", actionID, err)
	}
	return nil
}

// openContentLabelIntent is the open content label intent with op among ops
// on the record at uri whose guard rev is before rev, locked, or nil.
func openContentLabelIntent(ctx context.Context, tx *sql.Tx, uri, ops, rev string) (*moderation.CommunityIntent, error) {
	intent, err := scanCommunityIntent(tx.QueryRowContext(ctx, `
		SELECT `+communityIntentColumns+`
		FROM community_write_intents
		WHERE target_uri = $1 AND state = 'open' AND op IN `+ops+` AND guard_rev < $2
		ORDER BY created_at, id
		LIMIT 1
		FOR UPDATE
	`, uri, rev))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the open content label intent on %s: %w", uri, err)
	}
	return &intent, nil
}

// gateContentLabelIntentActors takes, in ascending DID order, the shared
// erasure gates of the actors of the open content label intents with op
// among ops on the record at uri, so a firehose copy that completes one of
// them holds its actor's gate before the subject lock and the record row, the
// order a local completion and the sweep take them in (lockCommunityAction).
// The caller holds the record's rev-gate row, which every writer of an intent
// on it holds too, so no intent opens or settles on it while the caller runs
// and the plain read is the set its completion can pick from.
func gateContentLabelIntentActors(ctx context.Context, tx *sql.Tx, uri, ops string) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT actor_did FROM community_write_intents
		WHERE target_uri = $1 AND state = 'open' AND op IN `+ops+` AND actor_did <> ''
	`, uri)
	if err != nil {
		return fmt.Errorf("read the actors of the open content label intents on %s: %w", uri, err)
	}
	var actors []string
	for rows.Next() {
		var actor string
		if err := rows.Scan(&actor); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan an open content label intent actor on %s: %w", uri, err)
		}
		actors = append(actors, actor)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("read the actors of the open content label intents on %s: %w", uri, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close the open content label intent actors on %s: %w", uri, err)
	}
	if _, err := gateRoleSubjects(ctx, tx, actors...); err != nil {
		return err
	}
	return nil
}

// completeLabelIntentFromEvent completes the open label intent whose commit
// the firehose record is, with its actor at the record's rev, and reports
// whether one did. An intent is the record's when its guard rev is before the
// record's rev and its body's CID (recordBodyCID, the deterministic DAG-CBOR
// CID the PDS gives the record) is the record's CID, so another record under
// the same key, even one written in the same second, does not match. The
// caller has advanced the record's rev gate to the record's rev.
func completeLabelIntentFromEvent(ctx context.Context, tx *sql.Tx, gates notifications.ModerationOutcomeGates, label moderation.CommunityContentLabel) (bool, moderation.CommunityContentLabelOutcome, error) {
	if label.Rev == "" {
		return false, "", nil
	}
	uri := "at://" + label.RepositoryDID + "/" + moderation.ContentLabelCollection + "/" + label.RecordKey
	intent, err := openContentLabelIntent(ctx, tx, uri, "('create', 'update')", label.Rev)
	if err != nil || intent == nil {
		return false, "", err
	}
	writtenCID, err := recordBodyCID(intent.Record)
	if err != nil {
		return false, "", fmt.Errorf("the CID of community content label intent %s's record: %w", intent.ID, err)
	}
	if writtenCID != label.RecordCID {
		return false, "", nil
	}
	commit := moderation.CommunityCommit{Rev: label.Rev, GateRev: label.Rev, RecordCID: label.RecordCID, CompletedAt: time.Now()}
	_, outcome, err := completeLabelIntentTx(ctx, tx, gates, *intent, commit, intent.IdempotencyRetention)
	if err != nil {
		return false, "", err
	}
	return true, outcome, nil
}

// completeRetractIntentFromEvent completes the open retract intent on the
// record whose commit a firehose delete at rev is, with its actor, and
// reports whether one did: its guard rev is before rev and the record it
// deletes (its ReplacedCID) is the one the index holds, or the index holds
// no record and the community's decision on the intent's subject is still
// active (the subject's author was erased). The caller has advanced the
// record's rev gate to rev.
func completeRetractIntentFromEvent(ctx context.Context, tx *sql.Tx, gates notifications.ModerationOutcomeGates, repositoryDID, recordKey, rev string) (bool, moderation.CommunityContentLabelOutcome, error) {
	if rev == "" {
		return false, "", nil
	}
	uri := "at://" + repositoryDID + "/" + moderation.ContentLabelCollection + "/" + recordKey
	intent, err := openContentLabelIntent(ctx, tx, uri, "('delete')", rev)
	if err != nil || intent == nil {
		return false, "", err
	}
	var indexedCID string
	err = tx.QueryRowContext(ctx, `
		SELECT record_cid FROM community_content_label_records WHERE repository_did = $1 AND record_key = $2
	`, repositoryDID, recordKey).Scan(&indexedCID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// Erasure of the subject's author deletes the record row but keeps
		// the community's decision active. This delete is the intent's commit
		// of that record: completing it here, at the delete's rev, retracts
		// the stranded decision with the intent's actor. Left to the retry
		// or the sweep, which settle behind the gate this delete advanced, it
		// would complete without retracting. A later mark under the same key
		// would hold a record row, so the decision is the one the intent
		// retracts.
		stranded, err := activeCommunityContentLabelDecision(ctx, tx, intent.CommunityDID, intent.SubjectURI)
		if err != nil || !stranded {
			return false, "", err
		}
	case err != nil:
		return false, "", fmt.Errorf("read the indexed content label %s: %w", uri, err)
	case indexedCID != intent.ReplacedCID:
		return false, "", nil
	}
	commit := moderation.CommunityCommit{Rev: rev, GateRev: rev, CompletedAt: time.Now()}
	_, outcome, err := completeLabelIntentTx(ctx, tx, gates, *intent, commit, intent.IdempotencyRetention)
	if err != nil {
		return false, "", err
	}
	return true, outcome, nil
}

// activeCommunityContentLabelDecision reports whether the community's nsfw
// label decision on subjectURI is active.
func activeCommunityContentLabelDecision(ctx context.Context, tx *sql.Tx, communityDID, subjectURI string) (bool, error) {
	var active bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
		    SELECT 1 FROM moderation_decisions
		    WHERE authority_did = $1 AND scope_kind = 'community' AND scope_community_did = $1
		      AND subject_uri = $2 AND kind = 'label' AND value = $3 AND active
		)
	`, communityDID, subjectURI, moderation.CommunityContentLabelValueNSFW).Scan(&active); err != nil {
		return false, fmt.Errorf("read the active community label decision on %s: %w", subjectURI, err)
	}
	return active, nil
}
