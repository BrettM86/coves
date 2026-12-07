package moderation

import (
	"context"
	"errors"
	"fmt"
	"time"
)

func validateRestoreRequest(request RestoreContentRequest) error {
	if !validOpaqueField(request.ActionID) {
		return fmt.Errorf("%w: actionId must be 1-128 UTF-8 bytes", ErrInvalidRequest)
	}
	if err := validateMutationFields(request.IdempotencyKey, request.ExpectedVersion, request.Reason, request.PrivateNote); err != nil {
		return err
	}
	// A hidden reason would drop the restore from the subject's public history
	// while its reverses reference still pointed at a public removal of that subject.
	if request.Reason == illegalContentReason || request.Reason == doxingReason {
		return fmt.Errorf("%w: a restore cannot use the illegal-content or doxing reason", ErrUnsupportedReason)
	}
	if request.ReviewedSubject != nil && !validContentStrongRef(*request.ReviewedSubject) {
		return fmt.Errorf("%w: reviewedSubject must be a content strongRef", ErrInvalidRequest)
	}
	return nil
}

func (s *service) restoreContent(ctx context.Context, actorDID string, request RestoreContentRequest) (*MutationResult, error) {
	if err := validateRestoreRequest(request); err != nil {
		return nil, err
	}
	now := time.Now()
	if s.config.Now != nil {
		now = s.config.Now()
	}
	var reviewedURI, reviewedCID string
	if request.ReviewedSubject != nil {
		reviewedURI = request.ReviewedSubject.URI
		reviewedCID = request.ReviewedSubject.CID
	}
	fingerprint := mutationFingerprint(ActionRestore, request.ActionID, reviewedURI, reviewedCID, request.ExpectedVersion, request.Reason, "", request.PrivateNote)
	var result *MutationResult
	var recordWrite *CommunityRecordSubject
	var ruleError error
	err := s.store.InTransaction(ctx, func(ctx context.Context, tx Transaction) error {
		fail := func(err error) error {
			ruleError = err
			return err
		}
		unavailable := func(err error) error { return fmt.Errorf("%w: %w", ErrModerationUnavailable, err) }
		if err := tx.LockActor(ctx, actorDID); err != nil {
			return unavailable(err)
		}
		stored, err := tx.LiveIdempotencyRecord(ctx, actorDID, s.config.InstanceDID, request.IdempotencyKey, now)
		if err != nil {
			return unavailable(err)
		}
		if stored != nil {
			if stored.Fingerprint != fingerprint {
				return fail(ErrIdempotencyConflict)
			}
			storedResult := stored.Result
			result = &storedResult
			return nil
		}
		count, err := tx.CountLiveIdempotencyKeys(ctx, actorDID, now)
		if err != nil {
			return unavailable(err)
		}
		if count >= s.config.MaxLiveIdempotencyKeys {
			return fail(fmt.Errorf("%w: live idempotency key limit %d reached", ErrInvalidRequest, s.config.MaxLiveIdempotencyKeys))
		}
		removal, err := tx.GetAction(ctx, request.ActionID)
		if errors.Is(err, ErrDecisionNotFound) {
			return fail(ErrDecisionNotFound)
		}
		if err != nil {
			return unavailable(err)
		}
		if removal == nil {
			return unavailable(errors.New("action lookup returned no action"))
		}
		if removal.Action != ActionRemove || removal.AuthorityDID != s.config.InstanceDID || removal.ScopeKind != ScopeInstance {
			return fail(ErrInvalidDecision)
		}
		// An account ban or community removal has a bare at://<did> subject;
		// unbanAccount and restoreCommunity are the operations that reverse them.
		if _, isDIDSubject := accountSubjectDID(removal.SubjectURI); isDIDSubject {
			return fail(fmt.Errorf("%w: actionId names an account ban or community removal; unbanAccount or restoreCommunity reverses it", ErrInvalidRequest))
		}
		version, err := tx.LockSubject(ctx, removal.SubjectURI)
		if err != nil {
			return unavailable(err)
		}
		active, err := tx.ActiveRemoval(ctx, s.config.InstanceDID, removal.SubjectURI)
		if err != nil {
			return unavailable(err)
		}
		if active == nil || active.ID != removal.ID {
			return fail(ErrInvalidDecision)
		}
		if request.ExpectedVersion != versionToken(version) {
			return fail(ErrStateConflict)
		}
		if request.ReviewedSubject != nil && reviewedURI != removal.SubjectURI {
			return fail(fmt.Errorf("%w: reviewedSubject URI differs from removal subject", ErrInvalidRequest))
		}
		subject, err := readIndexedSubject(ctx, tx, removal.SubjectURI)
		if err != nil && !errors.Is(err, ErrSubjectNotIndexed) {
			return unavailable(err)
		}
		subjectIndexed := err == nil
		recordState := RecordStateUnavailable
		var current *StrongRef
		var observedCID, authorDID string
		if err == nil {
			if subject == nil {
				return unavailable(errors.New("indexed subject lookup returned no subject"))
			}
			observedCID = subject.CID
			authorDID = subject.AuthorDID
			if subject.AuthorDeleted {
				recordState = RecordStateDeleted
			} else {
				recordState = RecordStatePresent
				current = &StrongRef{URI: subject.URI, CID: subject.CID}
				if request.ReviewedSubject == nil {
					return fail(fmt.Errorf("%w: reviewedSubject is required for present content", ErrInvalidRequest))
				}
				if reviewedCID != subject.CID {
					return fail(ErrContentChanged)
				}
			}
		}
		action, err := tx.InsertAction(ctx, Action{
			ActorDID: actorDID, AuthorityDID: s.config.InstanceDID,
			ScopeKind: ScopeInstance, SubjectURI: removal.SubjectURI,
			SubjectCollection: removal.SubjectCollection, SubjectCommunityDID: removal.SubjectCommunityDID,
			SubjectRootURI: removal.SubjectRootURI,
			ObservedCID:    observedCID, Action: ActionRestore, Reason: request.Reason,
			PrivateNote: request.PrivateNote, ReversesActionID: removal.ID,
			ReversedActionReason: removal.Reason,
			Origin:               OriginLocal, CreatedAt: now,
		})
		if err != nil {
			return unavailable(err)
		}
		if action == nil || action.ID == "" {
			return unavailable(errors.New("action insert returned no identifier"))
		}
		if err := tx.SetRemovalDecision(ctx, s.config.InstanceDID, removal.SubjectURI, removal.ID, false); err != nil {
			return unavailable(err)
		}
		// The author hears of the restore, with the lifted removal's public
		// reason, in its transaction: a failed notification write fails the
		// restore. A subject with no indexed CID is named by the version the
		// removal observed.
		change := instanceContentRemovalChange(action, authorDID, removal.Reason)
		if change.SubjectCID == "" {
			change.SubjectCID = removal.ObservedCID
		}
		if err := tx.NotifyModerationOutcome(ctx, change); err != nil {
			return unavailable(err)
		}
		// A subject whose indexed row is gone is restricted: its reversal is
		// not published.
		if subjectIndexed {
			if err := s.publishLabel(ctx, tx, removal.SubjectURI, takedownLabelValue, true, action.ID, now); err != nil {
				return unavailable(err)
			}
		}
		if err := tx.SetSubjectVersion(ctx, removal.SubjectURI, version+1); err != nil {
			return unavailable(err)
		}
		if err := tx.DeactivateMediaBlocks(ctx, removal.ID); err != nil {
			return unavailable(err)
		}
		activeLabels, err := tx.ActiveLabels(ctx, s.config.InstanceDID, removal.SubjectURI)
		if err != nil {
			return unavailable(err)
		}
		recordWrite, err = requestCommunityRecordRestore(ctx, tx, removal, current)
		if err != nil {
			return unavailable(err)
		}
		state, err := newSubjectState(removal.SubjectURI, version+1, recordState, current, nil, activeLabels, s.config.InstanceDID)
		if err != nil {
			return err
		}
		result = &MutationResult{Outcome: OutcomeApplied, State: state, Action: action}
		return tx.SaveIdempotencyRecord(ctx, IdempotencyRecord{
			ActorDID: actorDID, AuthorityDID: s.config.InstanceDID, Key: request.IdempotencyKey,
			Fingerprint: fingerprint, Result: *result, CreatedAt: now, ExpiresAt: now.Add(s.config.IdempotencyRetention),
		})
	})
	if err != nil {
		if ruleError != nil && errors.Is(err, ruleError) {
			return nil, ruleError
		}
		return nil, fmt.Errorf("%w: %w", ErrModerationUnavailable, err)
	}
	if s.config.CommunityRecordWrites != nil && recordWrite != nil {
		s.config.CommunityRecordWrites.WriteAfterCommit(ctx, *recordWrite)
	}
	return result, nil
}
