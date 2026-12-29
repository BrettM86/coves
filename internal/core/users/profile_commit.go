package users

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"

	"Coves/internal/atproto/identity"
)

// ProfileProgress distinguishes the ordering bound from a completed snapshot.
// Deleted describes the bound, not current content. LiveAfterDelete permits
// fresh initialization without reopening that revision. Source and generation
// are account-scoped and disappear on erasure; the bound survives.
type ProfileProgress struct {
	Revision, Completed, OriginRevision, Source string
	Deleted, LiveAfterDelete, Populated         bool
	Generation                                  int64
}

// Guarded includes pre-cutover content with no application or ordering history.
// A legacy bound alone is ambiguous, not evidence of a live backfill.
func (p ProfileProgress) Guarded() bool {
	return p.Source == "backfill" || p.Source == "revisionless" ||
		p.Populated && p.Source == "" && p.Revision == "" && p.OriginRevision == ""
}

type ProfileCommit struct {
	Revision         string
	Delete           bool
	WriteEndpoint    string // API save, not evidence of an identity move
	ConfirmedAt      string // PDS endpoint, fenced by LookupSnapshot
	Before           ProfileProgress
	RecordPresent    bool // a delete can advance the bound without clearing guarded fields
	OriginOnly       bool // only the sanitized origin matches the current record
	RejectedDocument *identity.DeclaredIdentity
	RetainPair       bool
}

type ProfileAction uint8

const (
	IgnoreProfile ProfileAction = iota
	ProjectWithoutRevision
	CompleteProfile
	ClearProfile
	RetainLiveProfile
	ReplaceGuardedDeletion
	RecoverOrigin
	ProjectProfileText
)

type ProfileDecision struct {
	Action  ProfileAction
	Confirm bool
}

// Decide runs before discovery and again under the subject lock. A returned
// account needs current evidence even before its first application. Unlike a
// backfill, a confirmed delivery can establish a full bound there, but that
// bound cannot date the observation: later deletes must still confirm.
func (p ProfileProgress) Decide(commit ProfileCommit, account AccountSnapshot) ProfileDecision {
	if commit.WriteEndpoint != "" {
		// Unlike a redrive, this save began after observing the prior state.
		// Only a returned commit revision can replace an unversioned guard.
		if commit.Revision == "" {
			if p.Deleted {
				return ProfileDecision{Action: ReplaceGuardedDeletion, Confirm: true}
			}
			return ProfileDecision{Action: ProjectWithoutRevision, Confirm: true}
		}
		if commit.Revision <= p.Revision || commit.Revision <= p.OriginRevision {
			return ProfileDecision{}
		}
		return ProfileDecision{Action: ProjectProfileText, Confirm: p.Guarded() || account.Lifetime != 0}
	}
	if commit.Revision == "" {
		if !commit.Delete && account.Lifetime == 0 && p.Revision == "" && p.OriginRevision == "" && p.Source == "" && !p.Populated {
			return ProfileDecision{Action: ProjectWithoutRevision}
		}
		return ProfileDecision{}
	}
	equal := commit.Revision == p.Revision
	guarded := p.Guarded()
	// A returned account's unversioned write does not restore the prior lifetime's
	// completion. Equal deliveries still need confirmation and stay guarded.
	restore := account.Lifetime != 0 && (p.Source == "" || guarded) && !commit.Delete
	if commit.Revision < p.Revision || commit.Revision < p.OriginRevision || equal && (p.Deleted || p.Completed == p.Revision && !restore) {
		return ProfileDecision{}
	}
	uncertain := guarded || account.Lifetime != 0
	if commit.Delete {
		confirm := account.HasUser && !account.Erased && uncertain
		if confirm && commit.RecordPresent {
			return ProfileDecision{Action: RetainLiveProfile, Confirm: true}
		}
		return ProfileDecision{Action: ClearProfile, Confirm: confirm}
	}
	if commit.OriginOnly {
		return ProfileDecision{Action: RecoverOrigin, Confirm: true}
	}
	if guarded {
		if p.Deleted {
			return ProfileDecision{Action: ReplaceGuardedDeletion, Confirm: true}
		}
		return ProfileDecision{Action: ProjectWithoutRevision, Confirm: true}
	}
	return ProfileDecision{Action: CompleteProfile, Confirm: uncertain || equal}
}

type profileCommitKey struct{}

func PendingProfile(ctx context.Context) (ProfileCommit, bool) {
	commit, ok := ctx.Value(profileCommitKey{}).(ProfileCommit)
	return commit, ok
}

// WithProfileRejection keeps the endpoint observation on the original fence.
// Accept it alongside the cleared origin, not as an intervening identity write.
func WithProfileRejection(ctx context.Context, document *identity.DeclaredIdentity, retain bool) context.Context {
	commit, ok := PendingProfile(ctx)
	if !ok {
		return ctx
	}
	commit.RejectedDocument, commit.RetainPair = document, retain
	return context.WithValue(ctx, profileCommitKey{}, commit)
}

// PrepareProfile binds the precheck to the original lifetime. A missing
// identity must still publish its own discovery lease before resolution.
func (s *userService) PrepareProfile(ctx context.Context, did string, commit ProfileCommit) (context.Context, ProfileProgress, error) {
	var progress ProfileProgress
	ctx, err := s.CaptureIdentity(ctx, did)
	if err != nil {
		return nil, progress, err
	}
	before, ok := LookupSnapshot(ctx)
	if !ok {
		return nil, progress, ErrIdentityChanged
	}
	// AccountSnapshot reports outstanding claims to identity events. This
	// delivery neither owns nor depends on another discovery's lease.
	before.Claim = 0
	ctx = context.WithValue(ctx, snapshotKey{}, before)
	store, ok := s.userRepo.(interface {
		ProfileProgress(context.Context, string) (ProfileProgress, error)
	})
	if !ok {
		return nil, progress, fmt.Errorf("%T cannot read profile progress", s.userRepo)
	}
	progress, err = store.ProfileProgress(ctx, did)
	commit.Before = progress
	return context.WithValue(ctx, profileCommitKey{}, commit), progress, err
}

// IndexProfileWrite finishes a pre-put observation without acquiring a new
// snapshot. Origin admission and clearing belong to the feed, not the editor.
func (s *userService) IndexProfileWrite(ctx context.Context, did, endpoint, revision, recordCID string, record map[string]any, input UpdateProfileInput) error {
	account, observed := LookupSnapshot(ctx)
	commit, pending := PendingProfile(ctx)
	if !observed || !pending || account.DID != did || account.Erased || !account.HasUser || endpoint == "" {
		return ErrIdentityChanged
	}
	if !validProfileCID(recordCID) || record["$type"] != ProfileCollection {
		return fmt.Errorf("invalid saved profile identity")
	}
	if _, err := syntax.ParseTID(revision); revision != "" && err != nil {
		return fmt.Errorf("invalid saved profile revision: %w", err)
	}
	commit.WriteEndpoint, commit.Revision = endpoint, revision
	decision := commit.Before.Decide(commit, account)
	if decision.Action == IgnoreProfile {
		return ErrProfileAlreadyApplied
	}
	ctx = context.WithValue(ctx, profileCommitKey{}, commit)
	if decision.Confirm {
		// Newly uploaded blobs contain typed refs and integer sizes. Compare
		// the JSON sent to putRecord in the same representation as getRecord.
		data, err := json.Marshal(record)
		if err != nil {
			return fmt.Errorf("encode saved profile: %w", err)
		}
		var saved map[string]any
		if err := json.Unmarshal(data, &saved); err != nil {
			return fmt.Errorf("decode saved profile: %w", err)
		}
		confirmed, matches, err := s.ConfirmProfile(ctx, endpoint, recordCID, saved, nil)
		if err != nil {
			return err
		}
		if !matches {
			return ErrIdentityChanged
		}
		ctx = confirmed
	}
	_, err := s.UpdateProfile(ctx, did, input)
	return err
}

func validProfileCID(value string) bool {
	id, err := cid.Decode(value)
	if err != nil {
		return false
	}
	prefix := id.Prefix()
	return prefix.Codec == cid.DagCBOR && prefix.MhType == multihash.SHA2_256 && prefix.MhLength == sha256.Size
}

// ConfirmProfile verifies the event itself, not a replacement fetched on its
// behalf. getRecord supplies no revision. A different current record can
// corroborate only the delivered origin, still subject to bridge admission.
func (s *userService) ConfirmProfile(ctx context.Context, endpoint, eventCID string, record map[string]any, sameOrigin func(map[string]any, map[string]any) bool) (context.Context, bool, error) {
	before, ok := LookupSnapshot(ctx)
	commit, pending := PendingProfile(ctx)
	if !ok || !pending || (!commit.Delete && eventCID == "") || s.profileBackfillClient == nil {
		return ctx, false, nil
	}
	lookup, cancel := context.WithTimeout(ctx, profileBackfillTimeout)
	defer cancel()
	current, err := getCurrentProfile(lookup, s.profileBackfillClient, endpoint, before.DID)
	if err != nil {
		return ctx, false, fmt.Errorf("confirm current profile: %w", err)
	}
	if current != nil && (!validProfileCID(current.CID) || current.URI != "at://"+before.DID+"/"+ProfileCollection+"/self" || current.Value["$type"] != ProfileCollection) {
		return ctx, false, fmt.Errorf("invalid current profile record identity")
	}
	commit.ConfirmedAt = endpoint
	if commit.Delete {
		commit.RecordPresent = current != nil
	} else if sameOrigin != nil && current != nil && current.CID != eventCID && validProfileCID(eventCID) && record["$type"] == ProfileCollection && sameOrigin(record, current.Value) {
		commit.OriginOnly = true
	} else if current == nil || current.CID != eventCID || !reflect.DeepEqual(current.Value, record) {
		// A negative answer also decides delivery. Validate it under the
		// same locks as a match, without claiming or projecting anything.
		return ctx, false, s.CheckProfileMismatch(ctx, before.DID, commit)
	}
	return context.WithValue(ctx, profileCommitKey{}, commit), true, nil
}

func (s *userService) CheckProfileMismatch(ctx context.Context, did string, commit ProfileCommit) error {
	store, ok := s.userRepo.(interface {
		CheckProfileMismatch(context.Context, string, ProfileCommit) error
	})
	if !ok {
		return fmt.Errorf("%T cannot check profile confirmation", s.userRepo)
	}
	return store.CheckProfileMismatch(ctx, did, commit)
}

// PreparePromotion separates the account observation from the source change.
// Only the transaction that wins the profile may promote a hydrated author.
func (s *userService) PreparePromotion(ctx context.Context, did string) (*identity.Identity, *identity.DeclaredIdentity, error) {
	if s.uncachedIdentityResolver == nil {
		return nil, nil, nil
	}
	proof, err := s.accountIdentity(ctx, did)
	var routed *routedFailure
	if ctx.Err() == nil && errors.As(err, &routed) && errors.Is(err, identity.ErrHandleUnverified) {
		return nil, routed.document, nil
	}
	return proof, nil, err
}
