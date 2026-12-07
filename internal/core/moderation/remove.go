package moderation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"Coves/internal/core/imageproxy"
	"Coves/internal/core/notifications"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

const (
	illegalContentReason = "social.coves.moderation.defs#reasonIllegalContent"
	doxingReason         = "social.coves.moderation.defs#reasonDoxing"
)

// removeReasons is every moderation reason a moderator may choose (the
// system-only ReasonSubjectMoved is not one). removeContent and
// restoreContent require one; labelContent and retractContentLabel accept one
// optionally. Restore, label and retract-label reject the illegal-content and
// doxing reasons on top of this set.
var removeReasons = map[string]struct{}{
	"social.coves.moderation.defs#reasonSpam":       {},
	"social.coves.moderation.defs#reasonHarassment": {},
	doxingReason:         {},
	illegalContentReason: {},
	"social.coves.moderation.defs#reasonRuleViolation":       {},
	"social.coves.moderation.defs#reasonModeratorDiscretion": {},
}

func validateRemoveRequest(request RemoveContentRequest) error {
	uri, err := syntax.ParseATURI(request.Subject.URI)
	if err != nil || !uri.Authority().IsDID() || uri.RecordKey().String() == "" {
		return fmt.Errorf("%w: expected a content record URI with a DID authority", ErrInvalidSubject)
	}
	switch uri.Collection().String() {
	case CommentCollection, PostV2Collection, LegacyPostCollection:
	default:
		return fmt.Errorf("%w: unsupported subject collection", ErrInvalidSubject)
	}
	if _, err := syntax.ParseCID(request.Subject.CID); err != nil {
		return fmt.Errorf("%w: invalid subject CID", ErrInvalidRequest)
	}
	return validateMutationFields(request.IdempotencyKey, request.ExpectedVersion, request.Reason, request.PrivateNote)
}

func (s *service) removeContent(ctx context.Context, actorDID string, request RemoveContentRequest) (*MutationResult, error) {
	if err := validateRemoveRequest(request); err != nil {
		return nil, err
	}
	now := time.Now()
	if s.config.Now != nil {
		now = s.config.Now()
	}
	fingerprint := mutationFingerprint(ActionRemove, "", request.Subject.URI, request.Subject.CID, request.ExpectedVersion, request.Reason, "", request.PrivateNote)
	var result *MutationResult
	var newlyBlocked []MediaBlock
	var purgeBlobs []imageproxy.BlockedBlob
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
		version, err := tx.LockSubject(ctx, request.Subject.URI)
		if err != nil {
			return unavailable(err)
		}
		if request.ExpectedVersion != versionToken(version) {
			return fail(ErrStateConflict)
		}
		subject, err := readIndexedSubject(ctx, tx, request.Subject.URI)
		if errors.Is(err, ErrSubjectNotIndexed) {
			return fail(ErrSubjectNotFound)
		}
		if err != nil {
			return unavailable(err)
		}
		if subject == nil {
			return unavailable(errors.New("indexed subject missing"))
		}
		if !subject.AuthorDeleted && subject.CID != request.Subject.CID {
			return fail(ErrContentChanged)
		}
		active, err := tx.ActiveRemoval(ctx, s.config.InstanceDID, request.Subject.URI)
		if err != nil {
			return unavailable(err)
		}
		activeLabels, err := tx.ActiveLabels(ctx, s.config.InstanceDID, request.Subject.URI)
		if err != nil {
			return unavailable(err)
		}
		recordState := RecordStatePresent
		var current *StrongRef
		if subject.AuthorDeleted {
			recordState = RecordStateDeleted
		} else {
			current = &StrongRef{URI: subject.URI, CID: subject.CID}
		}
		if active != nil {
			state, err := newSubjectState(request.Subject.URI, version, recordState, current, active, activeLabels, s.config.InstanceDID)
			if err != nil {
				return err
			}
			result = &MutationResult{Outcome: OutcomeUnchanged, State: state}
		} else {
			action, err := tx.InsertAction(ctx, Action{
				ActorDID: actorDID, AuthorityDID: s.config.InstanceDID,
				ScopeKind: ScopeInstance, SubjectURI: request.Subject.URI,
				SubjectCollection: subject.Collection, SubjectCommunityDID: subject.CommunityDID,
				SubjectRootURI: subject.RootURI,
				ObservedCID:    subject.CID, Action: ActionRemove, Reason: request.Reason,
				PrivateNote: request.PrivateNote, Origin: OriginLocal, CreatedAt: now,
			})
			if err != nil {
				return unavailable(err)
			}
			if action == nil || action.ID == "" {
				return unavailable(errors.New("action insert returned no identifier"))
			}
			// A doxing or illegal-content removal drops the text earlier
			// removals of the subject kept, for admins too.
			if request.Reason == doxingReason || request.Reason == illegalContentReason {
				if err := tx.DeleteSubjectContentSnapshots(ctx, request.Subject.URI); err != nil {
					return unavailable(err)
				}
			}
			// Illegal content is never kept, not even for admins. A comment
			// its author deleted has already lost its text.
			authorDeletedComment := subject.AuthorDeleted && subject.Collection == CommentCollection
			if request.Reason != illegalContentReason && !authorDeletedComment {
				if err := tx.InsertContentSnapshot(ctx, action.ID, subject.AuthorDID, ContentSnapshot{
					Title: subject.Title, Text: subject.Text, LinkURL: subject.LinkURL, CapturedCID: action.ObservedCID,
				}); err != nil {
					return unavailable(err)
				}
			}
			if err := tx.SetRemovalDecision(ctx, s.config.InstanceDID, request.Subject.URI, action.ID, true); err != nil {
				return unavailable(err)
			}
			// The author hears of the removal in its transaction: a failed
			// notification write fails the removal.
			if err := tx.NotifyModerationOutcome(ctx, instanceContentRemovalChange(action, subject.AuthorDID, action.Reason)); err != nil {
				return unavailable(err)
			}
			if err := s.publishLabel(ctx, tx, request.Subject.URI, takedownLabelValue, false, action.ID, now); err != nil {
				return unavailable(err)
			}
			if err := tx.SetSubjectVersion(ctx, request.Subject.URI, version+1); err != nil {
				return unavailable(err)
			}
			// An empty owner DID on a media block means every owner, so a
			// subject that lost its owner is refused rather than blocking its
			// images for everyone.
			if subject.OwnerDID == "" && len(subject.BlobCIDs) > 0 {
				return unavailable(errors.New("indexed subject has images but no owner DID"))
			}
			newlyBlocked = imageMediaBlocks(subject, action)
			if len(newlyBlocked) > 0 {
				if err := tx.InsertMediaBlocks(ctx, newlyBlocked); err != nil {
					return unavailable(err)
				}
				if s.config.CDNPurgeTargets != nil {
					purgeBlobs = ownerCDNPurgeBlobs(newlyBlocked)
					if len(purgeBlobs) > 0 {
						if err := tx.RecordCDNPurgeTargets(ctx, purgeBlobs); err != nil {
							return unavailable(err)
						}
					}
					// Activating an every-owner block purges every owner
					// already recorded for its CID once more; owners not yet
					// recorded are added by the post-commit purge or the sweep.
					if cids := everyOwnerBlockCIDs(newlyBlocked); len(cids) > 0 {
						repended, err := tx.RependCDNPurgeTargets(ctx, cids)
						if err != nil {
							return unavailable(err)
						}
						purgeBlobs = appendMissingCDNPurgeBlobs(purgeBlobs, repended)
					}
				}
			}
			recordWrite, err = requireCommunityRecordRemoval(ctx, tx, subject, action)
			if err != nil {
				return unavailable(err)
			}
			state, err := newSubjectState(request.Subject.URI, version+1, recordState, current, action, activeLabels, s.config.InstanceDID)
			if err != nil {
				return err
			}
			result = &MutationResult{Outcome: OutcomeApplied, State: state, Action: action}
		}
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
	purgeMediaBlocks(ctx, s.config.Purger, newlyBlocked)
	if s.config.CDNPurgeTargets != nil && len(purgeBlobs) > 0 {
		s.config.CDNPurgeTargets.PurgeAfterCommit(ctx, purgeBlobs)
	}
	if s.config.CommunityRecordWrites != nil && recordWrite != nil {
		s.config.CommunityRecordWrites.WriteAfterCommit(ctx, *recordWrite)
	}
	return result, nil
}

// instanceContentRemovalChange is the moderation change of an instance
// removal or restore action on a post or comment, for the subject's indexed
// author (empty when unknown). removalReason is the public reason token of
// the removal (for a restore, the lifted removal's), which the notification
// carries as both its code and its reason. The admin's private note is never
// part of the change.
func instanceContentRemovalChange(action *Action, authorDID, removalReason string) notifications.ModerationChange {
	subjectKind := "post"
	if action.SubjectCollection == CommentCollection {
		subjectKind = "comment"
	}
	return notifications.ModerationChange{
		ActionID: action.ID, Scope: ScopeInstance, SubjectKind: subjectKind,
		SubjectURI: action.SubjectURI, SubjectCID: action.ObservedCID, RootPostURI: action.SubjectRootURI,
		Action: action.Action, ActorDID: action.ActorDID, AuthorDID: authorDID,
		CommunityDID: action.SubjectCommunityDID,
		RemovalScope: notifications.RemovalScopeInstance, RemovalCode: removalReason, RemovalReason: removalReason,
	}
}
