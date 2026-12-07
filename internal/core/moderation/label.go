package moderation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"Coves/internal/core/notifications"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

func validateLabelSubject(subject StrongRef) error {
	uri, err := syntax.ParseATURI(subject.URI)
	if err != nil || !uri.Authority().IsDID() || uri.RecordKey().String() == "" {
		return fmt.Errorf("%w: expected a post or comment record URI with a DID authority", ErrInvalidSubject)
	}
	switch uri.Collection().String() {
	case PostV2Collection, LegacyPostCollection, CommentCollection:
	default:
		return fmt.Errorf("%w: unsupported subject collection", ErrInvalidSubject)
	}
	if _, err := syntax.ParseCID(subject.CID); err != nil {
		return fmt.Errorf("%w: invalid subject CID", ErrInvalidRequest)
	}
	return nil
}

func validateLabelRequest(request LabelContentRequest) error {
	if err := validateLabelSubject(request.Subject); err != nil {
		return err
	}
	if err := validateMutationBaseFields(request.IdempotencyKey, request.ExpectedVersion, request.PrivateNote); err != nil {
		return err
	}
	if !validOpaqueField(request.LabelValue) {
		return fmt.Errorf("%w: labelValue must be 1-128 UTF-8 bytes", ErrInvalidRequest)
	}
	return validateOptionalReason(request.Reason)
}

// labelMutation is one nsfw label request, from an admin or from automatic
// classification, as applyLabel runs it.
type labelMutation struct {
	actorDID       string
	subject        StrongRef
	labelValue     string
	idempotencyKey string
	fingerprint    string
	// expectedVersion is the subject version the caller reviewed; nil skips
	// the version check.
	expectedVersion *string
	// limitLiveKeys enforces Config.MaxLiveIdempotencyKeys for the actor.
	limitLiveKeys bool
	// preChecks run after the subject is locked and its CID matched, before
	// the already-active check.
	preChecks   []AutoLabelPreCheck
	reason      string
	privateNote string
	automatic   *AutomaticAttribution
}

func (s *service) labelContent(ctx context.Context, actorDID string, request LabelContentRequest) (*MutationResult, error) {
	if err := validateLabelRequest(request); err != nil {
		return nil, err
	}
	expectedVersion := request.ExpectedVersion
	return s.applyLabel(ctx, labelMutation{
		actorDID:        actorDID,
		subject:         request.Subject,
		labelValue:      request.LabelValue,
		idempotencyKey:  request.IdempotencyKey,
		fingerprint:     mutationFingerprint(ActionLabel, "", request.Subject.URI, request.Subject.CID, request.ExpectedVersion, request.Reason, request.LabelValue, request.PrivateNote),
		expectedVersion: &expectedVersion,
		limitLiveKeys:   true,
		reason:          request.Reason,
		privateNote:     request.PrivateNote,
	})
}

func (s *service) applyLabel(ctx context.Context, mutation labelMutation) (*MutationResult, error) {
	now := time.Now()
	if s.config.Now != nil {
		now = s.config.Now()
	}
	actorDID := mutation.actorDID
	subjectURI := mutation.subject.URI
	var result *MutationResult
	var ruleError error
	err := s.store.InTransaction(ctx, func(ctx context.Context, tx Transaction) error {
		fail := func(err error) error {
			ruleError = err
			return err
		}
		unavailable := func(err error) error { return fmt.Errorf("%w: %w", ErrModerationUnavailable, err) }
		saveIdempotency := func() error {
			return tx.SaveIdempotencyRecord(ctx, IdempotencyRecord{
				ActorDID: actorDID, AuthorityDID: s.config.InstanceDID, Key: mutation.idempotencyKey,
				Fingerprint: mutation.fingerprint, Result: *result, CreatedAt: now, ExpiresAt: now.Add(s.config.IdempotencyRetention),
			})
		}
		if err := tx.LockActor(ctx, actorDID); err != nil {
			return unavailable(err)
		}
		stored, err := tx.LiveIdempotencyRecord(ctx, actorDID, s.config.InstanceDID, mutation.idempotencyKey, now)
		if err != nil {
			return unavailable(err)
		}
		if stored != nil {
			if stored.Fingerprint != mutation.fingerprint {
				return fail(ErrIdempotencyConflict)
			}
			storedResult := stored.Result
			result = &storedResult
			return nil
		}
		if mutation.labelValue != LabelNSFW {
			return fail(ErrUnsupportedLabel)
		}
		if mutation.limitLiveKeys {
			count, err := tx.CountLiveIdempotencyKeys(ctx, actorDID, now)
			if err != nil {
				return unavailable(err)
			}
			if count >= s.config.MaxLiveIdempotencyKeys {
				return fail(fmt.Errorf("%w: live idempotency key limit %d reached", ErrInvalidRequest, s.config.MaxLiveIdempotencyKeys))
			}
		}
		version, err := tx.LockSubject(ctx, subjectURI)
		if err != nil {
			return unavailable(err)
		}
		if mutation.expectedVersion != nil && *mutation.expectedVersion != versionToken(version) {
			return fail(ErrStateConflict)
		}
		subject, err := readIndexedSubject(ctx, tx, subjectURI)
		if errors.Is(err, ErrSubjectNotIndexed) {
			return fail(ErrSubjectNotFound)
		}
		if err != nil {
			return unavailable(err)
		}
		if subject == nil {
			return unavailable(errors.New("indexed subject missing"))
		}
		if subject.AuthorDeleted {
			return fail(ErrSubjectNotFound)
		}
		if subject.CID != mutation.subject.CID {
			return fail(ErrContentChanged)
		}
		labels, err := tx.ActiveLabels(ctx, s.config.InstanceDID, subjectURI)
		if err != nil {
			return unavailable(err)
		}
		active, err := tx.ActiveRemoval(ctx, s.config.InstanceDID, subjectURI)
		if err != nil {
			return unavailable(err)
		}
		current := &StrongRef{URI: subject.URI, CID: subject.CID}
		unchanged := func() error {
			state, err := newSubjectState(subjectURI, version, RecordStatePresent, current, active, labels, s.config.InstanceDID)
			if err != nil {
				return err
			}
			result = &MutationResult{Outcome: OutcomeUnchanged, State: state}
			return saveIdempotency()
		}
		if mutation.automatic != nil {
			// The idempotency record expires; the action does not. A result
			// that already labelled this CID, retracted since or not, labels
			// it no more.
			labelled, err := tx.AutomaticLabelActionExists(ctx, mutation.automatic.ResultID, subject.CID)
			if err != nil {
				return unavailable(err)
			}
			if labelled {
				return unchanged()
			}
		}
		for _, preCheck := range mutation.preChecks {
			proceed, err := preCheck(ctx, tx, mutation.subject)
			if err != nil {
				return unavailable(err)
			}
			if !proceed {
				return unchanged()
			}
		}
		for _, label := range labels {
			if label.LabelValue == LabelNSFW {
				return unchanged()
			}
		}
		action, err := tx.InsertAction(ctx, Action{
			ActorDID: actorDID, AuthorityDID: s.config.InstanceDID,
			ScopeKind: ScopeInstance, SubjectURI: subjectURI,
			SubjectCollection: subject.Collection, SubjectCommunityDID: subject.CommunityDID,
			SubjectRootURI: subject.RootURI,
			ObservedCID:    subject.CID, Action: ActionLabel, LabelValue: LabelNSFW,
			Reason: mutation.reason, PrivateNote: mutation.privateNote,
			Origin: OriginLocal, CreatedAt: now, Automatic: mutation.automatic,
		})
		if err != nil {
			return unavailable(err)
		}
		if action == nil || action.ID == "" {
			return unavailable(errors.New("action insert returned no identifier"))
		}
		if err := tx.SetLabelDecision(ctx, s.config.InstanceDID, subjectURI, LabelNSFW, action.ID, true); err != nil {
			return unavailable(err)
		}
		// The outcome mapping decides who hears of the label (an automatic one
		// tells the author), in the label's transaction: a failed
		// notification write fails the label.
		subjectKind := "post"
		if subject.Collection == CommentCollection {
			subjectKind = "comment"
		}
		if err := tx.NotifyModerationOutcome(ctx, notifications.ModerationChange{
			ActionID: action.ID, Scope: ScopeInstance, SubjectKind: subjectKind,
			SubjectURI: subjectURI, SubjectCID: subject.CID, RootPostURI: subject.RootURI,
			Action: ActionLabel, Automatic: mutation.automatic != nil, LabelValue: LabelNSFW,
			ActorDID: actorDID, AuthorDID: subject.AuthorDID,
		}); err != nil {
			return unavailable(err)
		}
		if err := s.publishLabel(ctx, tx, subjectURI, LabelNSFW, false, action.ID, now); err != nil {
			return unavailable(err)
		}
		if err := tx.SetSubjectVersion(ctx, subjectURI, version+1); err != nil {
			return unavailable(err)
		}
		appliedLabels, err := tx.ActiveLabels(ctx, s.config.InstanceDID, subjectURI)
		if err != nil {
			return unavailable(err)
		}
		state, err := newSubjectState(subjectURI, version+1, RecordStatePresent, current, active, appliedLabels, s.config.InstanceDID)
		if err != nil {
			return err
		}
		result = &MutationResult{Outcome: OutcomeApplied, State: state, Action: action}
		return saveIdempotency()
	})
	if err != nil {
		if ruleError != nil && errors.Is(err, ruleError) {
			return nil, ruleError
		}
		return nil, fmt.Errorf("%w: %w", ErrModerationUnavailable, err)
	}
	return result, nil
}
