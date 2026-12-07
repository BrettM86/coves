package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"

	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"
)

// CommunityContentLabelRepository is the Postgres
// moderation.CommunityContentLabelStore.
//
// It follows CommunityCommentRemovalRepository: each entry point commits its
// own write (the record row, or, for the post and comment paths, the
// consumer's index write before the call) and only then reconciles the marks
// it may affect. A record also reconciles once inside its own transaction,
// holding a lock on its subject that the post and comment paths wait for
// before finding marks, so the record's row is visible to them. reconcile
// locks the record row before resolving the subject's community, so
// concurrent reconciles of one mark run one after the other and an
// application cannot happen twice. Each change to the effective decision
// (apply, demote, re-apply, retract) advances the subject's community version
// in the transaction that makes it.
type CommunityContentLabelRepository struct {
	db    *sql.DB
	gates notifications.ModerationOutcomeGates
}

// NewCommunityContentLabelRepository builds the repository. gates are the
// recipient gates of the contentLabeled and community appealResolved
// notifications it writes; zero gates panic.
func NewCommunityContentLabelRepository(db *sql.DB, gates notifications.ModerationOutcomeGates) *CommunityContentLabelRepository {
	if !moderationOutcomeGatesSet(gates) {
		panic("postgres.NewCommunityContentLabelRepository: zero moderation outcome gates")
	}
	return &CommunityContentLabelRepository{db: db, gates: gates}
}

var _ moderation.CommunityContentLabelStore = (*CommunityContentLabelRepository)(nil)

// errContentLabelKeyedFieldsChanged rolls back an update that names another
// subject or value under an existing record key.
var errContentLabelKeyedFieldsChanged = errors.New("content label update changes its subject or value")

func (r *CommunityContentLabelRepository) inTransaction(ctx context.Context, fn func(tx *sql.Tx) error) (err error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, rollbackErr)
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// advanceContentLabelRev is the per-record rev gate (jetstream_record_revs)
// for a contentLabel record: false means an equal or newer event already
// applied, such as a create replayed after its delete.
func advanceContentLabelRev(ctx context.Context, tx *sql.Tx, repositoryDID, recordKey, rev string) (bool, error) {
	if rev == "" {
		return true, nil
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO jetstream_record_revs (record_uri, rev) VALUES ($1, $2)
		ON CONFLICT (record_uri) DO UPDATE SET rev = EXCLUDED.rev, updated_at = NOW()
		WHERE jetstream_record_revs.rev < EXCLUDED.rev
	`, "at://"+repositoryDID+"/"+moderation.ContentLabelCollection+"/"+recordKey, rev)
	if err != nil {
		return false, fmt.Errorf("advance content label record rev: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("check content label record rev advance: %w", err)
	}
	return count > 0, nil
}

// lockContentLabelSubject takes the transaction advisory lock a record holds
// on its subject while it is indexed and first reconciled.
func lockContentLabelSubject(ctx context.Context, tx *sql.Tx, subjectURI string) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('community-content-label-subject:' || $1))`, subjectURI); err != nil {
		return fmt.Errorf("lock community content label subject %s: %w", subjectURI, err)
	}
	return nil
}

// RecordContentLabel indexes a create or update as held, then reconciles it.
// A record whose key is not the one derived from its subject and value, or
// whose subject is not a post or comment, writes nothing and reports
// Rejected. A record on a subject whose author was erased, and a stale or
// equal-rev event, write nothing and report Discarded; an update whose
// subject or value differs from the stored record's writes nothing and
// reports Rejected. A legacy post's author is its indexed posts.author_did,
// not its URI authority (the community); a record on a legacy post that is
// not indexed writes nothing and reports Discarded, since legacy ingestion is
// retired and the post cannot arrive later.
func (r *CommunityContentLabelRepository) RecordContentLabel(
	ctx context.Context, label moderation.CommunityContentLabel,
) (moderation.CommunityContentLabelOutcome, error) {
	subject, err := syntax.ParseATURI(label.SubjectURI)
	if err != nil {
		return "", fmt.Errorf("content label subject %q is not an AT-URI: %w", label.SubjectURI, err)
	}
	subjectCollection := subject.Collection().String()
	if err := moderation.CheckCommunityContentLabelRecordKey(label.RecordKey, label.SubjectURI, label.Value); err != nil {
		return moderation.CommunityContentLabelRejected, nil
	}
	if !moderation.IsSubjectCollection(subjectCollection) {
		return moderation.CommunityContentLabelRejected, nil
	}

	var outcome moderation.CommunityContentLabelOutcome
	err = r.inTransaction(ctx, func(tx *sql.Tx) error {
		// The subject's author is the DID whose erasure deletes records on it
		// (postgresUserRepo.Delete): the URI authority for a post v2 or a
		// comment, and the indexed author for a legacy post, whose authority
		// is its community. The author is read before the gate: an erasure
		// that commits in between deleted the post or is seen by the gate.
		subjectAuthorDID := subject.Authority().String()
		if subjectCollection == moderation.LegacyPostCollection {
			err := tx.QueryRowContext(ctx, `SELECT author_did FROM posts WHERE uri = $1`,
				label.SubjectURI).Scan(&subjectAuthorDID)
			if errors.Is(err, sql.ErrNoRows) {
				outcome = moderation.CommunityContentLabelDiscarded
				return nil
			}
			if err != nil {
				return fmt.Errorf("read legacy post author for content label subject %s: %w", label.SubjectURI, err)
			}
		}
		// The erasure gate holds the shared erasure lock until commit, so an
		// erasure of the subject's author either committed before this read
		// or waits for this record and then deletes it.
		erased, err := erasureGateTx(ctx, tx, subjectAuthorDID)
		if err != nil {
			return err
		}
		if erased {
			outcome = moderation.CommunityContentLabelDiscarded
			return nil
		}
		advanced, err := advanceContentLabelRev(ctx, tx, label.RepositoryDID, label.RecordKey, label.Rev)
		if err != nil {
			return err
		}
		if !advanced {
			outcome = moderation.CommunityContentLabelDiscarded
			return nil
		}
		// The open labelContent intent this record may complete can name its
		// actor as a resolver (attributeContentLabelAction), so the actor's
		// erasure gate comes before the subject lock and the record row.
		if err := gateContentLabelIntentActors(ctx, tx, "at://"+label.RepositoryDID+"/"+moderation.ContentLabelCollection+"/"+label.RecordKey,
			"('create', 'update')"); err != nil {
			return err
		}
		// The commit of an open labelContent intent completes it with its
		// actor (completeLabelIntentFromEvent) instead of logging the mark
		// without one.
		completed, completedOutcome, err := completeLabelIntentFromEvent(ctx, tx, r.gates, label)
		if err != nil {
			return err
		}
		if completed {
			outcome = completedOutcome
			return nil
		}
		if err := storeContentLabelRecordTx(ctx, tx, label, subjectCollection); err != nil {
			return err
		}
		// The first reconcile runs in the record's transaction, so applying
		// the mark to an already-indexed subject commits, and advances its
		// version, together with the record.
		outcome, err = reconcileContentLabelTx(ctx, tx, r.gates, label.RepositoryDID, label.RecordKey)
		return err
	})
	if errors.Is(err, errContentLabelKeyedFieldsChanged) {
		return moderation.CommunityContentLabelRejected, nil
	}
	if err != nil {
		return "", err
	}
	// Reconciled again after commit: a subject indexed while the record
	// transaction ran is seen here. A stale replay still reconciles, so a
	// crash between a subject's indexing and its reconcile is repaired by
	// redelivery. A reconcile that changes nothing advances nothing.
	reconciled, found, err := r.reconcile(ctx, label.RepositoryDID, label.RecordKey)
	if err != nil {
		return "", err
	}
	// Report the second reconcile only when it found the mark in another state
	// than the first left it (a held mark applied, an applied one demoted).
	if found && outcome != moderation.CommunityContentLabelDiscarded && reconciled != moderation.CommunityContentLabelApplied {
		return reconciled, nil
	}
	if found && outcome == moderation.CommunityContentLabelHeld {
		return reconciled, nil
	}
	return outcome, nil
}

// storeContentLabelRecordTx takes the subject's lock and indexes the record
// as held. A rewrite under the same key keeps its state and its decision:
// only the stored record's CID, pinned CID and createdAt change. An update
// naming another subject or value than the stored record is
// errContentLabelKeyedFieldsChanged.
func storeContentLabelRecordTx(ctx context.Context, tx *sql.Tx, label moderation.CommunityContentLabel, subjectCollection string) error {
	if err := lockContentLabelSubject(ctx, tx, label.SubjectURI); err != nil {
		return err
	}
	var priorSubjectURI, priorValue string
	err := tx.QueryRowContext(ctx, `
		SELECT subject_uri, value FROM community_content_label_records
		WHERE repository_did = $1 AND record_key = $2 FOR UPDATE
	`, label.RepositoryDID, label.RecordKey).Scan(&priorSubjectURI, &priorValue)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return fmt.Errorf("read community content label record: %w", err)
	case priorSubjectURI != label.SubjectURI || priorValue != label.Value:
		// The key is derived from the subject and value, so an update
		// naming others is refused, and the rev advance rolls back with it.
		return errContentLabelKeyedFieldsChanged
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO community_content_label_records
		    (repository_did, record_key, record_cid, subject_uri, subject_cid, subject_collection,
		     value, record_created_at, state)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'held')
		ON CONFLICT (repository_did, record_key) DO UPDATE SET
		    record_cid = EXCLUDED.record_cid, subject_cid = EXCLUDED.subject_cid,
		    record_created_at = EXCLUDED.record_created_at, updated_at = NOW()
	`, label.RepositoryDID, label.RecordKey, label.RecordCID, label.SubjectURI, label.SubjectCID,
		subjectCollection, label.Value, label.RecordCreatedAt.UTC()); err != nil {
		return fmt.Errorf("index community content label record: %w", err)
	}
	return nil
}

// DeleteContentLabel discards a held or valueless record, or retracts an
// applied mark. A stale or equal-rev delete, or one naming no stored record,
// writes nothing but the rev gate and reports Discarded.
func (r *CommunityContentLabelRepository) DeleteContentLabel(
	ctx context.Context, repositoryDID, recordKey, rev string,
) (moderation.CommunityContentLabelOutcome, error) {
	var outcome moderation.CommunityContentLabelOutcome
	err := r.inTransaction(ctx, func(tx *sql.Tx) error {
		// The rev gate comes before the record row, the same order as
		// RecordContentLabel, so a concurrent create and delete of one record
		// cannot deadlock. The delete's rev is recorded even when no record is
		// stored, so an older create processed after it is refused as stale.
		advanced, err := advanceContentLabelRev(ctx, tx, repositoryDID, recordKey, rev)
		if err != nil {
			return err
		}
		outcome = moderation.CommunityContentLabelDiscarded
		if !advanced {
			return nil
		}
		// The open retractContentLabel intent this delete may complete grants
		// the mark's appeals as its actor, so the actor's erasure gate comes
		// before the subject lock and the record row.
		if err := gateContentLabelIntentActors(ctx, tx, "at://"+repositoryDID+"/"+moderation.ContentLabelCollection+"/"+recordKey,
			"('delete')"); err != nil {
			return err
		}
		// The commit of an open retractContentLabel intent completes it with
		// its actor (completeRetractIntentFromEvent).
		completed, completedOutcome, err := completeRetractIntentFromEvent(ctx, tx, r.gates, repositoryDID, recordKey, rev)
		if err != nil {
			return err
		}
		if completed {
			outcome = completedOutcome
			return nil
		}
		var record contentLabelRecordState
		err = tx.QueryRowContext(ctx, `
			DELETE FROM community_content_label_records
			WHERE repository_did = $1 AND record_key = $2
			RETURNING subject_uri, subject_cid, subject_collection, value, state, apply_action_id
		`, repositoryDID, recordKey).Scan(&record.subjectURI, &record.subjectCID, &record.subjectCollection,
			&record.value, &record.state, &record.applyActionID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("delete community content label record: %w", err)
		}
		if record.state != "applied" {
			return nil
		}
		outcome = moderation.CommunityContentLabelRetracted
		if _, err := retractCommunityContentLabel(ctx, tx, r.gates, repositoryDID, record, "", nil); err != nil {
			return err
		}
		return advanceCommunitySubjectVersion(ctx, tx, repositoryDID, record.subjectURI)
	})
	return outcome, err
}

// contentLabelAtOrBelowQuery finds marks, held or applied, on $1 and on every
// comment whose parent chain passes through $1: the marks whose subject the
// arrival or re-creation of $1 may have completed or moved.
const contentLabelAtOrBelowQuery = `
	WITH RECURSIVE thread (uri) AS (
	    SELECT $1::text
	    UNION
	    SELECT c.uri FROM comments c JOIN thread ON c.parent_uri = thread.uri
	)
	SELECT r.repository_did, r.record_key FROM community_content_label_records r
	JOIN thread ON thread.uri = r.subject_uri
	WHERE r.value = 'nsfw'`

// ApplyHeldForPost reconciles the marks on the post and on comments shown
// beneath it.
func (r *CommunityContentLabelRepository) ApplyHeldForPost(ctx context.Context, postURI string) error {
	return r.reconcileAtOrBelow(ctx, postURI)
}

// ApplyHeldForComment reconciles the marks on the comment and on comments
// shown beneath it.
func (r *CommunityContentLabelRepository) ApplyHeldForComment(ctx context.Context, commentURI string) error {
	return r.reconcileAtOrBelow(ctx, commentURI)
}

func (r *CommunityContentLabelRepository) reconcileAtOrBelow(ctx context.Context, uri string) error {
	// Wait for a record of uri still being indexed, so its row is visible
	// below and reconciled here against the state this call follows.
	if err := r.inTransaction(ctx, func(tx *sql.Tx) error {
		return lockContentLabelSubject(ctx, tx, uri)
	}); err != nil {
		return err
	}
	keys, err := r.matchingRecords(ctx, uri)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if _, _, err := r.reconcile(ctx, key.repositoryDID, key.recordKey); err != nil {
			return err
		}
	}
	return nil
}

func (r *CommunityContentLabelRepository) matchingRecords(ctx context.Context, uri string) ([]removalKey, error) {
	rows, err := r.db.QueryContext(ctx, contentLabelAtOrBelowQuery, uri)
	if err != nil {
		return nil, fmt.Errorf("find community content label records: %w", err)
	}
	var keys []removalKey
	for rows.Next() {
		var key removalKey
		if err := rows.Scan(&key.repositoryDID, &key.recordKey); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan community content label record: %w", err)
		}
		keys = append(keys, key)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("read community content label records: %w", err)
	}
	return keys, nil
}

// reconcile runs reconcileContentLabelTx in its own transaction. found is
// false when no record is stored under the key.
func (r *CommunityContentLabelRepository) reconcile(
	ctx context.Context, repositoryDID, recordKey string,
) (outcome moderation.CommunityContentLabelOutcome, found bool, err error) {
	err = r.inTransaction(ctx, func(tx *sql.Tx) error {
		var err error
		outcome, err = reconcileContentLabelTx(ctx, tx, r.gates, repositoryDID, recordKey)
		if errors.Is(err, errContentLabelRecordNotFound) {
			return nil
		}
		found = err == nil
		return err
	})
	return outcome, found, err
}

// errContentLabelRecordNotFound reports a reconcile of a key with no record.
var errContentLabelRecordNotFound = errors.New("community content label record not found")

// contentLabelRecordState is the part of a records row a reconcile or a
// retraction reads.
type contentLabelRecordState struct {
	subjectURI, subjectCID, subjectCollection string
	value, state                              string
	applyActionID, movedActionID              sql.NullString
	// recordCreatedAt is the record's createdAt, an inherited application's
	// effect time; read only by a reconcile.
	recordCreatedAt time.Time
}

// contentLabelSubjectCommunity resolves the community a mark's subject is
// shown in: a post's own community, or, for a comment, the community of the
// post its parent chain reaches (threadRootCommunity). It also returns the
// subject's indexed author (posts.author_did, comments.commenter_did), the
// recipient of the mark's notification. resolved is false while the subject,
// or any link of a comment's chain, is unindexed.
func contentLabelSubjectCommunity(ctx context.Context, tx *sql.Tx, record contentLabelRecordState) (rootURI, communityDID, authorDID string, resolved bool, err error) {
	if record.subjectCollection == moderation.CommentCollection {
		rootURI, communityDID, resolved, err = threadRootCommunity(ctx, tx, record.subjectURI)
		if err != nil || !resolved {
			return "", "", "", false, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT commenter_did FROM comments WHERE uri = $1`,
			record.subjectURI).Scan(&authorDID); err != nil {
			return "", "", "", false, fmt.Errorf("read the author of comment %s: %w", record.subjectURI, err)
		}
		return rootURI, communityDID, authorDID, true, nil
	}
	err = tx.QueryRowContext(ctx, `SELECT community_did, author_did FROM posts WHERE uri = $1`,
		record.subjectURI).Scan(&communityDID, &authorDID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", false, nil
	}
	if err != nil {
		return "", "", "", false, fmt.Errorf("read the community of post %s: %w", record.subjectURI, err)
	}
	return "", communityDID, authorDID, true, nil
}

// reconcileContentLabelTx locks one record row, then resolves its subject's
// community under that lock and brings the mark in line with it:
//
//   - a value other than nsfw: stored, never applied.
//   - held, and the subject resolves to the record's repo: apply it (a
//     re-application after a demotion is a system action) and notify the
//     subject's author (notifyContentLabelAppliedTx).
//   - applied, and the subject resolves to another community (a comment
//     re-created under that community's post): demote it to held with a
//     system retract-label, so it re-applies if the comment comes back.
//   - otherwise leave it: held stays held, applied with the subject
//     unresolved stays applied.
//
// gates gate the recipient of an application's notification.
func reconcileContentLabelTx(
	ctx context.Context, tx *sql.Tx, gates notifications.ModerationOutcomeGates, repositoryDID, recordKey string,
) (moderation.CommunityContentLabelOutcome, error) {
	outcome, _, err := reconcileContentLabelAs(ctx, tx, gates, repositoryDID, recordKey, nil)
	return outcome, err
}

// reconcileContentLabelAs is reconcileContentLabelTx with the actor an
// application names (nil for an actorless, inherited one), returning the ID
// of the label action that applied the mark: the one it logged, or, for a
// mark already applied, the one that applied it ("" when the mark is not
// applied).
func reconcileContentLabelAs(
	ctx context.Context, tx *sql.Tx, gates notifications.ModerationOutcomeGates, repositoryDID, recordKey string, actor *contentLabelActor,
) (moderation.CommunityContentLabelOutcome, string, error) {
	var record contentLabelRecordState
	err := tx.QueryRowContext(ctx, `
		SELECT subject_uri, subject_cid, subject_collection, value, state, apply_action_id, moved_action_id,
		       record_created_at
		FROM community_content_label_records
		WHERE repository_did = $1 AND record_key = $2 FOR UPDATE
	`, repositoryDID, recordKey).Scan(&record.subjectURI, &record.subjectCID, &record.subjectCollection,
		&record.value, &record.state, &record.applyActionID, &record.movedActionID, &record.recordCreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", errContentLabelRecordNotFound
	}
	if err != nil {
		return "", "", fmt.Errorf("lock community content label record: %w", err)
	}
	if record.value != moderation.CommunityContentLabelValueNSFW {
		return moderation.CommunityContentLabelStoredWithoutDecision, "", nil
	}
	rootURI, communityDID, authorDID, resolved, err := contentLabelSubjectCommunity(ctx, tx, record)
	if err != nil {
		return "", "", err
	}
	switch {
	case record.state == "applied" && resolved && communityDID != repositoryDID:
		return moderation.CommunityContentLabelDemoted, "", demoteContentLabel(ctx, tx, gates, repositoryDID, recordKey, record)
	case record.state == "applied":
		return moderation.CommunityContentLabelApplied, record.applyActionID.String, nil
	case !resolved || communityDID != repositoryDID:
		return moderation.CommunityContentLabelHeld, "", nil
	}
	outcome := moderation.CommunityContentLabelApplied
	reason := ""
	if record.movedActionID.Valid {
		outcome = moderation.CommunityContentLabelReapplied
		reason = moderation.ReasonSubjectMoved
	}
	actionID, err := applyContentLabel(ctx, tx, repositoryDID, recordKey, record, rootURI, reason, actor)
	if err != nil {
		return "", "", err
	}
	return outcome, actionID, notifyContentLabelAppliedTx(ctx, tx, gates, repositoryDID, recordKey, record, rootURI, authorDID, actionID, actor)
}

// notifyContentLabelAppliedTx writes the contentLabeled notification of the
// label action actionID that just applied the community's mark on record's
// subject, through notifyModerationOutcomeTx, to the subject's indexed
// author authorDID. The mark is current and not held at application; a
// re-application after a demotion is a subject move and notifies nobody. An
// actorless application is inherited, judged fresh by the record's stored
// createdAt; one naming actor names the actor as moderator.
//
// A local mark held at its completion is applied later by a reconcile with
// no actor. When the moderator who completed it (contentLabelCompletingActorTx)
// is the subject's author, nobody is notified: a self-mark writes no row.
// Otherwise the row stays actorless and names only the community.
func notifyContentLabelAppliedTx(
	ctx context.Context, tx *sql.Tx, gates notifications.ModerationOutcomeGates, repositoryDID, recordKey string,
	record contentLabelRecordState, rootURI, authorDID, actionID string, actor *contentLabelActor,
) error {
	if actor == nil {
		completingActorDID, err := contentLabelCompletingActorTx(ctx, tx, repositoryDID, recordKey)
		if err != nil {
			return fmt.Errorf("notify community label action %s: %w", actionID, err)
		}
		if completingActorDID != "" && completingActorDID == authorDID {
			return nil
		}
	}
	subjectKind := "post"
	if record.subjectCollection == moderation.CommentCollection {
		subjectKind = "comment"
	}
	change := notifications.ModerationChange{
		ActionID: actionID, Scope: moderation.ScopeCommunity, SubjectKind: subjectKind,
		SubjectURI: record.subjectURI, SubjectCID: record.subjectCID, RootPostURI: rootURI,
		Action: moderation.ActionLabel, LabelValue: record.value, AuthorDID: authorDID, CommunityDID: repositoryDID,
		Current: true, SubjectMoved: record.movedActionID.Valid,
		Inherited: actor == nil, EffectTime: record.recordCreatedAt,
	}
	if actor != nil {
		change.ActorDID = actor.actorDID
	}
	if err := notifyModerationOutcomeTx(ctx, tx, gates, change); err != nil {
		return fmt.Errorf("notify community label action %s: %w", actionID, err)
	}
	return nil
}

// contentLabelCompletingActorTx is the actor of the completed local label
// intent that wrote the record stored under (repositoryDID, recordKey): an
// intent on the record's URI whose body's CID (recordBodyCID) is the stored
// record's CID. "" when no completed intent wrote it (a record written
// outside Coves, or one whose intent is still open).
func contentLabelCompletingActorTx(ctx context.Context, tx *sql.Tx, repositoryDID, recordKey string) (string, error) {
	var recordCID string
	if err := tx.QueryRowContext(ctx, `
		SELECT record_cid FROM community_content_label_records
		WHERE repository_did = $1 AND record_key = $2
	`, repositoryDID, recordKey).Scan(&recordCID); err != nil {
		return "", fmt.Errorf("read community content label record %s/%s: %w", repositoryDID, recordKey, err)
	}
	uri := "at://" + repositoryDID + "/" + moderation.ContentLabelCollection + "/" + recordKey
	rows, err := tx.QueryContext(ctx, `
		SELECT actor_did, record FROM community_write_intents
		WHERE target_uri = $1 AND state = 'completed' AND op IN ('create', 'update')
		  AND record IS NOT NULL AND (record_cid IS NULL OR record_cid = $2)
		ORDER BY finished_at DESC, id DESC
	`, uri, recordCID)
	if err != nil {
		return "", fmt.Errorf("read the completed content label intents on %s: %w", uri, err)
	}
	completingActorDID := ""
	for rows.Next() {
		var actorDID string
		var record []byte
		if err := rows.Scan(&actorDID, &record); err != nil {
			_ = rows.Close()
			return "", fmt.Errorf("scan a completed content label intent on %s: %w", uri, err)
		}
		writtenCID, err := recordBodyCID(record)
		if err != nil {
			_ = rows.Close()
			return "", fmt.Errorf("the CID of a completed content label intent's record on %s: %w", uri, err)
		}
		if writtenCID == recordCID {
			completingActorDID = actorDID
			break
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return "", fmt.Errorf("read the completed content label intents on %s: %w", uri, err)
	}
	return completingActorDID, nil
}

// contentLabelActor is who a local label or retraction names: the intent's
// actor, whether an instance admin acted for the community, and the service
// clock at completion, the time the label limits' window counts.
type contentLabelActor struct {
	actorDID    string
	adminActing bool
	createdAt   time.Time
}

// insertCommunityContentLabelAction logs one community label or
// retract-label of record's subject and value: actorless and inherited when
// actor is nil, else local, naming the actor.
func insertCommunityContentLabelAction(
	ctx context.Context, tx *sql.Tx, communityDID string, record contentLabelRecordState,
	action, rootURI, observedCID, reason, reversesID string, actor *contentLabelActor,
) (*moderation.Action, error) {
	logged := moderation.Action{
		AuthorityDID: communityDID, ScopeKind: moderation.ScopeCommunity, ScopeCommunityDID: communityDID,
		SubjectURI: record.subjectURI, SubjectCollection: record.subjectCollection,
		SubjectCommunityDID: communityDID, SubjectRootURI: rootURI, ObservedCID: observedCID,
		Action: action, LabelValue: record.value, Reason: reason, ReversesActionID: reversesID,
		Origin: moderation.OriginInherited, CreatedAt: time.Now(),
	}
	if actor != nil {
		logged.ActorDID, logged.Origin, logged.CreatedAt = actor.actorDID, moderation.OriginLocal, actor.createdAt
	}
	inserted, err := (&moderationTransaction{tx: tx}).InsertAction(ctx, logged)
	if err != nil {
		return nil, fmt.Errorf("log community %s: %w", action, err)
	}
	if actor != nil && actor.adminActing {
		if _, err := tx.ExecContext(ctx, `UPDATE moderation_actions SET admin_acting = TRUE WHERE id = $1`, inserted.ID); err != nil {
			return nil, fmt.Errorf("mark community %s %s admin acting: %w", action, inserted.ID, err)
		}
	}
	return inserted, nil
}

// applyContentLabel logs the label (naming actor, or none when nil),
// activates the community-scope label decision, marks the record applied,
// advances the subject's version and returns the label action's ID.
func applyContentLabel(
	ctx context.Context, tx *sql.Tx, repositoryDID, recordKey string, record contentLabelRecordState, rootURI, reason string,
	actor *contentLabelActor,
) (string, error) {
	action, err := insertCommunityContentLabelAction(ctx, tx, repositoryDID, record,
		moderation.ActionLabel, rootURI, record.subjectCID, reason, record.movedActionID.String, actor)
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO moderation_decisions
		    (authority_did, scope_kind, scope_community_did, subject_uri, kind, value, active_action_id, active)
		VALUES ($1, 'community', $1, $2, 'label', $3, $4, TRUE)
		ON CONFLICT ON CONSTRAINT moderation_decisions_key DO UPDATE SET
		    active_action_id = EXCLUDED.active_action_id, active = TRUE
	`, repositoryDID, record.subjectURI, record.value, action.ID); err != nil {
		return "", fmt.Errorf("activate community label decision: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE community_content_label_records
		SET state = 'applied', apply_action_id = $3, moved_action_id = NULL, updated_at = NOW()
		WHERE repository_did = $1 AND record_key = $2
	`, repositoryDID, recordKey, action.ID); err != nil {
		return "", fmt.Errorf("mark community content label applied: %w", err)
	}
	return action.ID, advanceCommunitySubjectVersion(ctx, tx, repositoryDID, record.subjectURI)
}

// retractCommunityContentLabel logs a retract-label of the record's applied
// label with reason (naming actor, or none when nil), ends the decision that
// label made active, grants the undecided community appeals of that label
// (grantOpenCommunityAppealsTx, which notifies each appellant through gates)
// and returns the retract-label's ID. A
// decision another action has since taken over is left alone.
//
// Every path that ends a community mark passes through here, so no appeal is
// left open on an ended mark. The decision UPDATE row-locks the decision
// before the grant runs: an appeal creation holding it FOR SHARE
// (activeCommunityNSFWMarkTx) commits first and its appeal is then visible to
// the grant, and a creation arriving after this lock waits and then finds the
// mark inactive.
func retractCommunityContentLabel(
	ctx context.Context, tx *sql.Tx, gates notifications.ModerationOutcomeGates, repositoryDID string, record contentLabelRecordState, reason string,
	actor *contentLabelActor,
) (string, error) {
	applied, err := (&moderationTransaction{tx: tx}).GetAction(ctx, record.applyActionID.String)
	if err != nil {
		return "", fmt.Errorf("read applied community label: %w", err)
	}
	retraction, err := insertCommunityContentLabelAction(ctx, tx, repositoryDID, record,
		moderation.ActionRetractLabel, applied.SubjectRootURI, "", reason, record.applyActionID.String, actor)
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE moderation_decisions SET active = FALSE
		WHERE authority_did = $1 AND scope_kind = 'community' AND scope_community_did = $1
		  AND subject_uri = $2 AND kind = 'label' AND value = $3 AND active_action_id = $4 AND active
	`, repositoryDID, record.subjectURI, record.value, record.applyActionID.String); err != nil {
		return "", fmt.Errorf("deactivate community label decision: %w", err)
	}
	if err := grantOpenCommunityAppealsTx(ctx, tx, gates, record.applyActionID.String, retraction.ID,
		retractionActorDID(actor), retraction.CreatedAt); err != nil {
		return "", err
	}
	return retraction.ID, nil
}

// retractionActorDID is the DID a retraction names as its actor, or nil for
// an actorless one.
func retractionActorDID(actor *contentLabelActor) *string {
	if actor == nil {
		return nil
	}
	return &actor.actorDID
}

// grantOpenCommunityAppealsTx resolves the undecided (open or reviewing)
// community appeals of the label action labelActionID as granted at now by
// retractActionID, naming resolverDID as resolver (NULL for an actorless
// retraction). Each appellant gets one appealResolved notification (granted)
// in the same transaction, through gates, with community label scope, the
// appeal's community and, when the retraction has an actor, that actor as
// moderator. A re-application logs a new label action, so an appeal resolved
// here is never reopened.
//
// A retraction can complete after its actor's account was erased (the PDS
// response was lost and the sweep or the firehose copy completes it), so the
// resolver's shared erasure gate is taken and an erased resolver is written
// as NULL. Every caller already holds that gate, taken before the subject
// lock and the record row (lockCommunityAction for a local retraction and
// the sweep; gateContentLabelIntentActors for a firehose copy), so this
// re-acquires a lock the transaction holds and waits on nothing.
func grantOpenCommunityAppealsTx(
	ctx context.Context, tx *sql.Tx, gates notifications.ModerationOutcomeGates, labelActionID, retractActionID string,
	resolverDID *string, now time.Time,
) error {
	if resolverDID != nil {
		erased, err := erasureGateTx(ctx, tx, *resolverDID)
		if err != nil {
			return fmt.Errorf("grant community appeals of label action %s: %w", labelActionID, err)
		}
		if erased {
			resolverDID = nil
		}
	}
	rows, err := tx.QueryContext(ctx, `
		UPDATE admin_reports
		SET status = 'resolved', appeal_outcome = 'granted', resolved_by = $3,
		    resolved_at = $4, granted_by_action_id = $2
		WHERE reason = 'appeal' AND community_did IS NOT NULL
		  AND status IN ('open', 'reviewing') AND appealed_action_id = $1
		RETURNING id, reporter_did, target_uri, subject_cid,
		          (SELECT subject_root_uri FROM moderation_actions WHERE id = admin_reports.appealed_action_id),
		          community_did
	`, labelActionID, retractActionID, resolverDID, now)
	if err != nil {
		return fmt.Errorf("grant community appeals of label action %s: %w", labelActionID, err)
	}
	grants, err := scanCommunityAppealResolutions(rows)
	if err != nil {
		return fmt.Errorf("grant community appeals of label action %s: %w", labelActionID, err)
	}
	moderatorDID := ""
	if resolverDID != nil {
		moderatorDID = *resolverDID
	}
	for _, grant := range grants {
		if err := notifyCommunityAppealResolvedTx(ctx, tx, gates, grant, moderation.AppealOutcomeGranted, moderatorDID); err != nil {
			return err
		}
	}
	return nil
}

// communityAppealResolution is a community appeal just resolved: its ID,
// appellant, subject and community.
type communityAppealResolution struct {
	id                                     int64
	appellantDID, subjectURI, communityDID string
	subjectCID, rootPostURI                sql.NullString
}

// scanCommunityAppealResolutions reads the resolved appeals rows returns
// (id, reporter_did, target_uri, subject_cid, subject_root_uri,
// community_did) and closes rows.
func scanCommunityAppealResolutions(rows *sql.Rows) ([]communityAppealResolution, error) {
	var resolutions []communityAppealResolution
	for rows.Next() {
		var resolution communityAppealResolution
		if err := rows.Scan(&resolution.id, &resolution.appellantDID, &resolution.subjectURI, &resolution.subjectCID,
			&resolution.rootPostURI, &resolution.communityDID); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan resolved community appeal: %w", err)
		}
		resolutions = append(resolutions, resolution)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("read resolved community appeals: %w", err)
	}
	return resolutions, nil
}

// notifyCommunityAppealResolvedTx writes the appellant's appealResolved
// notification of the community appeal resolution with outcome, through
// writeModerationNotificationTx: community label scope, the appeal's
// community and moderatorDID ("" for an actorless grant) as moderator. A
// moderator who resolves their own appeal is not notified of it; an actorless
// grant always notifies.
func notifyCommunityAppealResolvedTx(
	ctx context.Context, tx *sql.Tx, gates notifications.ModerationOutcomeGates, resolution communityAppealResolution,
	outcome, moderatorDID string,
) error {
	if moderatorDID != "" && moderatorDID == resolution.appellantDID {
		return nil
	}
	if err := writeModerationNotificationTx(ctx, tx, gates, moderation.ModerationNotification{
		Reason: moderation.NotificationReasonAppealResolved, EventID: strconv.FormatInt(resolution.id, 10),
		RecipientDID: resolution.appellantDID, SubjectURI: resolution.subjectURI,
		SubjectCID: resolution.subjectCID.String, RootPostURI: resolution.rootPostURI.String, AppealOutcome: outcome,
		Detail: notifications.ModerationDetail{
			ModeratorDID: moderatorDID, CommunityDID: resolution.communityDID, LabelScope: notifications.LabelScopeCommunity,
		},
	}); err != nil {
		return fmt.Errorf("notify resolution of community appeal %d: %w", resolution.id, err)
	}
	return nil
}

// demoteContentLabel retracts an applied mark whose comment moved to another
// community's thread and returns it to held. The retract-label is a system
// action: no actor, reason reasonSubjectMoved.
func demoteContentLabel(
	ctx context.Context, tx *sql.Tx, gates notifications.ModerationOutcomeGates, repositoryDID, recordKey string, record contentLabelRecordState,
) error {
	retractID, err := retractCommunityContentLabel(ctx, tx, gates, repositoryDID, record, moderation.ReasonSubjectMoved, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE community_content_label_records
		SET state = 'held', apply_action_id = NULL, moved_action_id = $3, updated_at = NOW()
		WHERE repository_did = $1 AND record_key = $2
	`, repositoryDID, recordKey, retractID); err != nil {
		return fmt.Errorf("mark community content label held: %w", err)
	}
	return advanceCommunitySubjectVersion(ctx, tx, repositoryDID, record.subjectURI)
}
