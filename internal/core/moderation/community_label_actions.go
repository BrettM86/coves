package moderation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/communities"
	"Coves/internal/core/posts"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

// Fingerprint operations of the community content label actions.
const (
	labelContentOperation        = "label-content"
	retractContentLabelOperation = "retract-content-label"
)

// CommunityLabelContentRequest asks to mark a post or comment with a
// community content label.
type CommunityLabelContentRequest struct {
	ActorDID        string
	SubjectURI      string // post or comment AT-URI
	SubjectCID      string // the CID the moderator reviewed
	LabelValue      string // "nsfw" only
	ExpectedVersion int64
	IdempotencyKey  string
}

// CommunityRetractContentLabelRequest asks to retract a community content
// label from a post or comment.
type CommunityRetractContentLabelRequest struct {
	ActorDID        string
	SubjectURI      string
	LabelValue      string // "nsfw" only
	ExpectedVersion int64
	IdempotencyKey  string
}

// CommunityContentLabelResolver resolves a retraction's community.
type CommunityContentLabelResolver interface {
	// LabelDecisionCommunity returns the community of the subject's
	// community-scope label decision with this value: the active one, else
	// the most recently changed inactive one; "" with nil error when the
	// subject has no such decision row.
	LabelDecisionCommunity(ctx context.Context, subjectURI, value string) (string, error)
	// LegacyPostAuthor returns the indexed author of a legacy post, whose
	// URI authority is its community; "" with nil error when the post is not
	// indexed.
	LegacyPostAuthor(ctx context.Context, postURI string) (string, error)
}

// CommunityLabelSubjectState is the state of a label subject in the community
// the action resolved to (CommunityDID), as read under the action locks.
type CommunityLabelSubjectState struct {
	CommunityDID string
	// ShownCommunityDID is the community the subject is shown in now (a
	// post's own, a comment's through its parent chain, deleted or not); ""
	// when it is not indexed or its chain does not resolve.
	ShownCommunityDID  string
	Comment            bool   // the subject is a comment (selects CommentNotFound over PostNotFound)
	Indexed            bool   // indexed in CommunityDID and not deleted by its author
	AdmissionStatus    string // posts only: community admission status; "" when no admission row
	CID                string // the indexed CID
	RemovedByCommunity bool
	RemovedByInstance  bool
	ActiveMark         bool  // an active community-scope label decision with this value
	Version            int64 // community_subject_versions version (0 when no row)
}

// labelAction is one validated label or retract request, with the community
// it acts in once resolved.
type labelAction struct {
	operation       string
	actorDID        string
	subjectURI      string
	subjectCID      string // label only: the CID the moderator reviewed
	value           string
	comment         bool
	expectedVersion int64
	key             string

	communityDID string
	fingerprint  string
	rkey         string
	recordURI    string
	// subjectAuthorDID is the account whose erasure deletes contentLabel
	// records on the subject (labelSubjectAuthor); "" for a legacy post that
	// is not indexed.
	subjectAuthorDID string
}

func (a labelAction) labelling() bool { return a.operation == labelContentOperation }

func (a labelAction) scope() idempotencyScope {
	return idempotencyScope{actorDID: a.actorDID, communityDID: a.communityDID, key: a.key, fingerprint: a.fingerprint}
}

// LabelContent marks a post or comment with the community's nsfw content
// label: one commit writes the community's contentLabel record about it,
// naming the actor as moderator, and the mark is served before it returns.
// The caller must be a moderator of the community the subject is shown in or
// an instance admin. An active mark is already applied.
func (s *CommunityActionService) LabelContent(ctx context.Context, req CommunityLabelContentRequest) (*CommunityActionResult, error) {
	if req.ActorDID == "" {
		return nil, ErrAuthRequired
	}
	action := labelAction{
		operation: labelContentOperation, actorDID: req.ActorDID, subjectURI: req.SubjectURI,
		subjectCID: req.SubjectCID, value: req.LabelValue, expectedVersion: req.ExpectedVersion, key: req.IdempotencyKey,
	}
	if err := validateLabelAction(&action); err != nil {
		return nil, err
	}
	return s.runLabelAction(ctx, action)
}

// RetractContentLabel retracts a community's nsfw content label from a post
// or comment: one commit deletes the community's contentLabel record about
// it. The community is the one whose mark is on the subject, so a mark on a
// removed or deleted subject can be retracted. Any moderator of that
// community or an instance admin may retract any mark; with no mark active
// the retraction is already applied.
func (s *CommunityActionService) RetractContentLabel(ctx context.Context, req CommunityRetractContentLabelRequest) (*CommunityActionResult, error) {
	if req.ActorDID == "" {
		return nil, ErrAuthRequired
	}
	action := labelAction{
		operation: retractContentLabelOperation, actorDID: req.ActorDID, subjectURI: req.SubjectURI,
		value: req.LabelValue, expectedVersion: req.ExpectedVersion, key: req.IdempotencyKey,
	}
	if err := validateLabelAction(&action); err != nil {
		return nil, err
	}
	return s.runLabelAction(ctx, action)
}

// validateLabelAction checks a label or retract request before any read: the
// value is nsfw, the subject a post or comment AT-URI with a DID authority, a
// label names the reviewed CID, and the key and version are well formed. It
// records whether the subject is a comment.
func validateLabelAction(action *labelAction) error {
	if action.value != CommunityContentLabelValueNSFW {
		return fmt.Errorf("%w: a community may only set %q, not %q", ErrUnsupportedLabel, CommunityContentLabelValueNSFW, action.value)
	}
	uri, err := syntax.ParseATURI(action.subjectURI)
	if err != nil || !uri.Authority().IsDID() || !IsSubjectCollection(uri.Collection().String()) || uri.RecordKey().String() == "" {
		return fmt.Errorf("%w: subject must be a post or comment record URI with a DID authority", ErrInvalidRequest)
	}
	action.comment = uri.Collection().String() == CommentCollection
	if action.labelling() && action.subjectCID == "" {
		return fmt.Errorf("%w: cid is required", ErrInvalidRequest)
	}
	return validateKeyAndVersion(action.key, action.expectedVersion)
}

// labelActionFingerprint is the hex SHA-256 of every input of a label or
// retract request: a retract has no CID.
func labelActionFingerprint(action labelAction) (string, error) {
	payload, err := json.Marshal([6]string{
		action.operation, action.communityDID, action.subjectURI, action.subjectCID, action.value,
		strconv.FormatInt(action.expectedVersion, 10),
	})
	if err != nil {
		return "", fmt.Errorf("encoding the request fingerprint: %w", err)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// contentLabelRecordURI is the AT-URI of a community's contentLabel record.
func contentLabelRecordURI(communityDID, recordKey string) string {
	return "at://" + communityDID + "/" + ContentLabelCollection + "/" + recordKey
}

// runLabelAction resolves the subject's community (the one read before
// authorization), authorizes without locks, then attempts the action under
// the subject author's shared erasure gate, the community's roster lock, the
// actor's lock and the contentLabel record's rev-gate row.
func (s *CommunityActionService) runLabelAction(ctx context.Context, action labelAction) (*CommunityActionResult, error) {
	communityDID, err := s.labelCommunity(ctx, action)
	if err != nil {
		return nil, err
	}
	if _, err := authorizeRole(ctx, s.cfg.Authorizer, communityDID, action.actorDID, communities.RoleModerator); err != nil {
		return nil, err
	}
	if action.subjectAuthorDID, err = s.labelSubjectAuthor(ctx, action.subjectURI); err != nil {
		return nil, err
	}
	if s.cfg.Hooks.AfterAuthorize != nil {
		s.cfg.Hooks.AfterAuthorize(ctx)
	}

	action.communityDID = communityDID
	if action.fingerprint, err = labelActionFingerprint(action); err != nil {
		return nil, err
	}
	action.rkey = CommunityContentLabelRecordKey(action.subjectURI, action.value)
	action.recordURI = contentLabelRecordURI(communityDID, action.rkey)
	// The roster lock serializes the per-community label count with the
	// intent that reserves a label against it.
	lock := newCommunityActionLock(communityDID, []string{action.actorDID}, []string{action.recordURI}, nil)
	// The subject author's erasure gate keeps an erasure from committing
	// between a label's completion and its commit, which would leave a
	// record row on the erased author's subject; intentLock takes it again
	// for a retry or the sweep.
	lock.ErasureGateDIDs = sortedUnique([]string{action.subjectAuthorDID})
	return s.runAttempts(lock, action.recordURI, func(lock CommunityActionLock) (*CommunityActionResult, *restart, error) {
		return s.attemptLabelAction(ctx, action, lock)
	})
}

// labelSubjectAuthor is the account whose erasure deletes contentLabel
// records on the subject (postgresUserRepo.Delete): the URI authority of a
// post v2 or a comment, the indexed author of a legacy post, whose authority
// is its community ("" when it is not indexed).
func (s *CommunityActionService) labelSubjectAuthor(ctx context.Context, subjectURI string) (string, error) {
	uri, err := syntax.ParseATURI(subjectURI)
	if err != nil {
		return "", fmt.Errorf("%w: subject must be a post or comment record URI", ErrInvalidRequest)
	}
	if uri.Collection().String() != LegacyPostCollection {
		return uri.Authority().String(), nil
	}
	authorDID, err := s.cfg.ContentLabels.LegacyPostAuthor(ctx, subjectURI)
	if err != nil {
		return "", fmt.Errorf("%w: resolving the legacy post's author: %w", ErrModerationUnavailable, err)
	}
	return authorDID, nil
}

// labelCommunity is the community a request acts in. A label acts in the
// community the subject is shown in: a post's, or the community of the post a
// comment's parent chain reaches. A retraction acts in the community whose
// label decision is on the subject (active, else the latest inactive one),
// so a removed or deleted subject still resolves; with no decision at all, in
// the community the subject is shown in.
func (s *CommunityActionService) labelCommunity(ctx context.Context, action labelAction) (string, error) {
	if !action.labelling() {
		communityDID, err := s.cfg.ContentLabels.LabelDecisionCommunity(ctx, action.subjectURI, action.value)
		if err != nil {
			return "", fmt.Errorf("%w: resolving the community of the subject's label: %w", ErrModerationUnavailable, err)
		}
		if communityDID != "" {
			return communityDID, nil
		}
	}
	var communityDID string
	var err error
	switch {
	case action.comment:
		if s.cfg.Comments == nil {
			return "", fmt.Errorf("%w: community comment actions are not configured", ErrModerationUnavailable)
		}
		communityDID, err = s.cfg.Comments.CommentCommunity(ctx, action.subjectURI)
	default:
		if s.cfg.Posts == nil {
			return "", fmt.Errorf("%w: community post actions are not configured", ErrModerationUnavailable)
		}
		communityDID, err = s.cfg.Posts.PostCommunity(ctx, action.subjectURI)
	}
	if err != nil {
		if errors.Is(err, ErrPostNotFound) || errors.Is(err, ErrCommentNotFound) {
			return "", err
		}
		return "", fmt.Errorf("%w: resolving the subject's community: %w", ErrModerationUnavailable, err)
	}
	return communityDID, nil
}

// attemptLabelAction runs the label or retract in one action transaction:
// re-authorize, replay, settle open intents on the record, read the subject's
// label state under the locks, check the version, the rules and the label
// limits, then store the intent and write the record (or its deletion) in one
// applyWrites guarded by the head.
func (s *CommunityActionService) attemptLabelAction(ctx context.Context, action labelAction, lock CommunityActionLock) (*CommunityActionResult, *restart, error) {
	tx, err := s.cfg.Store.BeginAction(ctx, lock)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: opening the community action transaction: %w", ErrModerationUnavailable, err)
	}
	defer func() { _ = tx.Rollback() }()

	auth, err := authorizeRole(ctx, s.cfg.Authorizer, action.communityDID, action.actorDID, communities.RoleModerator)
	if err != nil {
		if errors.Is(err, ErrForbidden) {
			result, err := replayOrRefuse(ctx, tx, action.scope(), s.cfg.Now(), err)
			return result, nil, err
		}
		return nil, nil, err
	}

	now := s.cfg.Now()
	if replay, err := storedResult(ctx, tx, action.scope(), now); replay != nil || err != nil {
		return replay, nil, err
	}
	if result, again, done, err := s.reconcileOwnIntent(ctx, tx, action.scope(), lock); done {
		return result, again, err
	}
	other, err := tx.OpenIntentByTarget(ctx, action.recordURI)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: reading the target's open intent: %w", ErrModerationUnavailable, err)
	}
	if other != nil {
		again, err := s.settleOtherIntent(ctx, tx, lock, *other)
		return nil, again, err
	}

	state, err := tx.CommunityLabelSubject(ctx, action.subjectURI, action.value, action.communityDID)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: reading the subject's community label state: %w", ErrModerationUnavailable, err)
	}
	// A label acts where the subject is shown; a retraction acts where its
	// mark resolved, whatever community the subject is shown in now.
	if action.labelling() && state.ShownCommunityDID != "" && state.ShownCommunityDID != action.communityDID {
		return nil, nil, fmt.Errorf("%w: the subject moved to another community while the request was authorized", ErrStateConflict)
	}
	if state.Version != action.expectedVersion {
		return nil, nil, fmt.Errorf("%w: the subject's community version is %d, not %d", ErrStateConflict, state.Version, action.expectedVersion)
	}
	var alreadyApplied bool
	if action.labelling() {
		alreadyApplied, err = CheckCommunityLabel(state, action.subjectCID)
	} else {
		alreadyApplied, err = CheckCommunityRetractLabel(state)
	}
	if err != nil {
		return nil, nil, err
	}
	if alreadyApplied {
		result, err := s.labelAlreadyApplied(ctx, tx, action, state.Version)
		return result, nil, err
	}
	if !auth.InstanceAdmin {
		if err := s.checkLabelLimits(ctx, tx, action.communityDID, action.actorDID, now); err != nil {
			return nil, nil, err
		}
	}

	repo, err := s.cfg.Repos(ctx, action.communityDID)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: opening the community repo: %w", ErrModerationUnavailable, err)
	}
	head, err := repo.GetLatestCommit(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: reading the community repo head: %w", ErrModerationUnavailable, err)
	}
	record, err := readStandRecord(ctx, repo, ContentLabelCollection, action.rkey)
	if err != nil {
		return nil, nil, err
	}
	// The rules found no active mark for a label and an active one for a
	// retraction; a record that says otherwise is one the index has not
	// caught up with.
	if action.labelling() == (record != nil) {
		return nil, nil, fmt.Errorf("%w: the indexed community label is behind the community repo", ErrStateConflict)
	}

	intent, err := s.newLabelIntent(action, auth, state, head, record, now)
	if err != nil {
		return nil, nil, err
	}
	if err := s.cfg.Store.SaveIntent(ctx, intent); err != nil {
		if errors.Is(err, ErrStateConflict) {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("%w: storing the community write intent: %w", ErrModerationUnavailable, err)
	}
	result, err := s.write(ctx, tx, repo, intent, false)
	return result, nil, err
}

// checkLabelLimits refuses a non-admin label or retraction once the moderator
// or the community has reached its label limit within the window, a budget
// separate from removals and bans.
func (s *CommunityActionService) checkLabelLimits(ctx context.Context, tx CommunityActionTx, communityDID, actorDID string, now time.Time) error {
	limits := s.cfg.LabelLimits
	if limits.PerModerator <= 0 && limits.PerCommunity <= 0 {
		return nil
	}
	byActor, byCommunity, err := tx.RecentCommunityLabels(ctx, communityDID, actorDID, now.Add(-limits.Window))
	if err != nil {
		return fmt.Errorf("%w: counting recent community labels: %w", ErrModerationUnavailable, err)
	}
	return refuseOverLimits(limits, byActor, byCommunity, "content labels")
}

// labelAlreadyApplied answers a label of a subject already marked, or a
// retraction with no mark: the result is stored under the key and nothing is
// written.
func (s *CommunityActionService) labelAlreadyApplied(ctx context.Context, tx CommunityActionTx, action labelAction, version int64) (*CommunityActionResult, error) {
	result := CommunityActionResult{
		CommunityDID:   action.communityDID,
		RecordURI:      action.recordURI,
		Version:        version,
		AlreadyApplied: true,
	}
	record := CommunityIdempotencyRecord{Fingerprint: action.fingerprint, Result: result}
	if err := tx.SaveIdempotencyRecord(ctx, action.actorDID, action.communityDID, action.key, record, s.cfg.IdempotencyTTL); err != nil {
		return nil, fmt.Errorf("%w: storing the idempotency record: %w", ErrModerationUnavailable, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("%w: committing the community action: %w", ErrModerationUnavailable, err)
	}
	return &result, nil
}

// newLabelIntent is the action's intent. Its target is the contentLabel
// record, its subject the post or comment and its subject DID the subject's
// author (labelSubjectAuthor), whose erasure gate a retry or the sweep takes
// (intentLock): a label creates the record,
// naming the subject at its indexed CID, the value, the intent's time and the
// actor as moderator; a retraction deletes the standing record.
func (s *CommunityActionService) newLabelIntent(action labelAction, auth communities.RoleAuthorization, state CommunityLabelSubjectState, head *pds.LatestCommit, record *pds.RecordResponse, now time.Time) (CommunityIntent, error) {
	intentID, err := newCommunityIntentID()
	if err != nil {
		return CommunityIntent{}, fmt.Errorf("%w: %w", ErrModerationUnavailable, err)
	}
	intent := CommunityIntent{
		ID:                   intentID,
		ActorDID:             action.actorDID,
		AdminActing:          auth.InstanceAdmin,
		CommunityDID:         action.communityDID,
		TargetURI:            action.recordURI,
		SubjectURI:           action.subjectURI,
		SubjectDID:           action.subjectAuthorDID,
		GuardCommitCID:       head.CID,
		GuardRev:             head.Rev,
		IdempotencyKey:       action.key,
		Fingerprint:          action.fingerprint,
		State:                CommunityIntentOpen,
		IdempotencyRetention: s.cfg.IdempotencyTTL,
		CreatedAt:            now,
		ExpiresAt:            now.Add(s.cfg.IntentTTL),
	}
	if !action.labelling() {
		intent.Action = ActionRetractLabel
		intent.Op = string(pds.WriteOpDelete)
		intent.ReplacedCID = record.CID
		return intent, nil
	}
	intent.Action = ActionLabel
	intent.Op = string(pds.WriteOpCreate)
	body := map[string]any{
		"$type":     ContentLabelCollection,
		"subject":   map[string]any{"uri": action.subjectURI, "cid": state.CID},
		"val":       action.value,
		"createdAt": postIntentCreatedAt(now),
		"moderator": action.actorDID,
	}
	if intent.Record, err = json.Marshal(body); err != nil {
		return CommunityIntent{}, fmt.Errorf("%w: encoding the intent's contentLabel record: %w", ErrModerationUnavailable, err)
	}
	return intent, nil
}

// CheckCommunityLabel applies the label rules to the subject's state, in
// this precedence: a subject not indexed (or deleted by its author) is
// PostNotFound or CommentNotFound; an active mark is already applied; a
// subject removed by its community (a post's admission "removed" included) or
// by the instance is SubjectRemoved; a post whose admission is not accepted,
// pending or pending_reacceptance (rejected, or no admission row) is
// PostNotFound; a reviewed CID other than the indexed one is ContentChanged.
func CheckCommunityLabel(state CommunityLabelSubjectState, reviewedCID string) (alreadyApplied bool, err error) {
	if !state.Indexed {
		return false, labelSubjectNotFound(state)
	}
	if state.ActiveMark {
		return true, nil
	}
	if state.RemovedByCommunity || state.RemovedByInstance || (!state.Comment && state.AdmissionStatus == string(posts.AdmissionStatusRemoved)) {
		return false, fmt.Errorf("%w: a removed subject cannot be marked", ErrSubjectRemoved)
	}
	if !state.Comment && !markableAdmission(state.AdmissionStatus) {
		return false, fmt.Errorf("%w: the post is not in the community's markable set (admission %q)", ErrPostNotFound, state.AdmissionStatus)
	}
	if reviewedCID != state.CID {
		return false, fmt.Errorf("%w: the subject's indexed CID is %s, not the reviewed %s", ErrContentChanged, state.CID, reviewedCID)
	}
	return false, nil
}

// CheckCommunityRetractLabel applies the retract rules to the subject's
// state: an active mark can be retracted whatever the subject's indexing,
// removal or admission; with none the retraction is already applied.
func CheckCommunityRetractLabel(state CommunityLabelSubjectState) (alreadyApplied bool, err error) {
	return !state.ActiveMark, nil
}

// markableAdmission reports whether a post admission status admits a mark.
func markableAdmission(status string) bool {
	switch posts.AdmissionStatus(status) {
	case posts.AdmissionStatusAccepted, posts.AdmissionStatusPending, posts.AdmissionStatusPendingReacceptance:
		return true
	}
	return false
}

// labelSubjectNotFound is the not-found refusal of the subject's kind.
func labelSubjectNotFound(state CommunityLabelSubjectState) error {
	if state.Comment {
		return fmt.Errorf("%w: the comment is not indexed in a community", ErrCommentNotFound)
	}
	return fmt.Errorf("%w: the post is not indexed in a community", ErrPostNotFound)
}

// contentLabelSwapRetryLimit is how many times a content label intent's write
// is re-issued under a new head after losing its swapCommit to an unrelated
// commit; bounded, as the community record writers' swap retries are, so a
// churning repo ends in StateConflict.
const contentLabelSwapRetryLimit = 2

// isContentLabelIntent reports whether the intent writes a community
// contentLabel record.
func isContentLabelIntent(intent CommunityIntent) bool {
	uri, err := syntax.ParseATURI(intent.TargetURI)
	return err == nil && uri.Collection().String() == ContentLabelCollection
}

// moveContentLabelGuard re-reads the community repo head, then the content
// label intent's record, after its write lost the swapCommit. When the record
// is as the request found it (absent for a label, at the replaced CID for a
// retraction) the commit that moved the head was another writer's: the
// intent's guard moves to the new head, durably before the write it guards,
// and moved is true. A changed record leaves the intent as it is.
func (s *CommunityActionService) moveContentLabelGuard(ctx context.Context, repo posts.CommunityRepo, intent *CommunityIntent) (bool, error) {
	head, err := repo.GetLatestCommit(ctx)
	if err != nil {
		return false, fmt.Errorf("%w: reading the community repo head after a refused write: %w", ErrModerationUnavailable, err)
	}
	_, rkey, err := intentTargetKey(intent.TargetURI)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrModerationUnavailable, err)
	}
	record, err := readStandRecord(ctx, repo, ContentLabelCollection, rkey)
	if err != nil {
		return false, err
	}
	unchanged := record == nil
	if intent.Op == string(pds.WriteOpDelete) {
		unchanged = record != nil && record.CID == intent.ReplacedCID
	}
	if !unchanged {
		return false, nil
	}
	if err := s.cfg.Store.MoveIntentGuard(ctx, intent.ID, head.CID, head.Rev); err != nil {
		return false, fmt.Errorf("%w: moving the community write intent's guard: %w", ErrModerationUnavailable, err)
	}
	intent.GuardCommitCID = head.CID
	intent.GuardRev = head.Rev
	return true, nil
}
