package jetstream

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/users"
)

type profileOwner interface {
	accountOwner
	PrepareProfile(context.Context, string, users.ProfileCommit) (context.Context, users.ProfileProgress, error)
	CheckProfileMismatch(context.Context, string, users.ProfileCommit) error
	ConfirmProfile(context.Context, string, string, map[string]any, func(map[string]any, map[string]any) bool) (context.Context, bool, error)
	PreparePromotion(context.Context, string) (*identity.Identity, *identity.DeclaredIdentity, error)
}

var errRoutedCollision = fmt.Errorf("profile endpoint retained: %w", users.ErrHandleAlreadyTaken)

// A pending first discovery coordinates identity events but does not make
// the DID eligible for endpoint-only persistence on a losing delivery.
func keepProfileRoute(ctx context.Context, owner accountOwner, cause error) error {
	before, ok := users.LookupSnapshot(ctx)
	if !ok || (!before.HasUser && before.Version == 0) {
		return cause
	}
	pending, _ := users.PendingProfile(ctx)
	doc, retain := pending.RejectedDocument, pending.RetainPair
	if proof, verified := users.ProfileVerification(ctx); verified {
		doc = &identity.DeclaredIdentity{DID: proof.DID, DeclaredHandle: proof.Handle, PDSURL: proof.PDSURL}
		retain = !errors.Is(cause, users.ErrHandleAlreadyTaken)
		if !retain {
			cause = fmt.Errorf("%w: %w", ErrUnresolvedReference, errRoutedCollision)
		}
	}
	if doc == nil {
		return cause
	}
	if err := owner.RecordEndpoint(ctx, doc, retain); err != nil {
		return endpointWriteError(err)
	}
	return cause
}

func (c *UserEventConsumer) applyOrderedProfile(ctx context.Context, owner profileOwner, event *JetstreamEvent) error {
	return c.attemptOrderedProfile(ctx, owner, event, nil)
}

// A failed handle check or collision can commit an endpoint observation.
// Start source-only promotion from scratch in the same lifetime, never
// carrying a proof or a getRecord answer across that version change.
func (c *UserEventConsumer) attemptOrderedProfile(parent context.Context, owner profileOwner, event *JetstreamEvent, sourceOnly *users.AccountSnapshot) error {
	did, record := event.Did, event.Commit
	_, asserted := userProfileOriginFromRecord(record.Record)
	commit := users.ProfileCommit{Revision: record.Rev, Delete: record.Operation == "delete"}
	ctx, progress, err := owner.PrepareProfile(parent, did, commit)
	if err != nil {
		return fmt.Errorf("prepare ordered profile: %w", err)
	}
	before, _ := users.LookupSnapshot(ctx)
	if sourceOnly != nil && (before.Erased || !before.HasUser || before.Lifetime != sourceOnly.Lifetime) {
		return users.ErrLifetimeChanged
	}
	decision := progress.Decide(commit, before)
	if decision.Action == users.IgnoreProfile {
		return nil
	}
	if commit.Delete && !decision.Confirm {
		return c.handleProfileDelete(ctx, did)
	}
	var proof *identity.Identity
	var rejection *identity.DeclaredIdentity
	var endpoint string
	if !before.HasUser {
		lookup, release, err := owner.BeginDiscovery(ctx, did)
		if err != nil {
			return fmt.Errorf("publish profile discovery: %w", err)
		}
		defer release()
		ctx = lookup
		proof, err = c.resolveFreshUserProfileIdentity(ctx, did, time.Now().Add(identityResolveTimeout))
		if errors.Is(err, errProfileOriginNotAdmitted) || (!asserted && errors.Is(err, identity.ErrHandleUnverified)) {
			return nil
		}
		if err != nil {
			return err
		}
	} else {
		user, err := c.userService.GetUserByDID(ctx, did)
		if errors.Is(err, users.ErrUserNotFound) {
			return users.ErrLifetimeChanged
		}
		if err != nil {
			return fmt.Errorf("read profile account: %w", err)
		}
		endpoint = user.PDSURL
		if sourceOnly == nil && !commit.Delete && user.IndexSource == users.IndexSourceAuthorHydration {
			if c.identityRefreshFailures.recentlyFailed(did) {
				return c.deferProfileVerification(ctx, did, time.Now().Add(identityResolveTimeout))
			}
			lookup, cancel := context.WithTimeout(ctx, identityResolveTimeout)
			defer cancel()
			var routed *identity.DeclaredIdentity
			proof, routed, err = owner.PreparePromotion(lookup, did)
			if err != nil {
				if !errors.Is(err, users.ErrAccountIdentity) {
					return endpointWriteError(err)
				}
				return c.profileIndexError(ctx, lookup, did, err)
			}
			if proof == nil {
				if asserted && (routed == nil || c.bridgeTrust.TrustsActor(routed.DeclaredHandle, routed.PDSURL)) {
					return fmt.Errorf("%w: unverified profile origin", ErrUnresolvedReference)
				}
				return c.attemptOrderedProfile(parent, owner, event, &before)
			}
		}
	}
	if proof != nil {
		endpoint = proof.PDSURL
		ctx = users.WithProfileVerification(users.RequireAccountIdentity(ctx, proof), proof)
	} else {
		recheckRejection := sourceOnly != nil && asserted && c.bridgeTrust.TrustsPDS(endpoint)
		if decision.Confirm || recheckRejection {
			rejection, err = c.recheckProfileRoute(ctx, owner, before, endpoint, recheckRejection)
			if err != nil {
				return err
			}
		}
	}
	matches := true
	if decision.Confirm {
		ctx, matches, err = owner.ConfirmProfile(ctx, endpoint, record.CID, record.Record, sameProfileOrigin)
	}
	// ConfirmProfile checks negative answers itself. Attach the restart
	// observation afterwards so only one writer consumes it on mismatch.
	if rejection != nil {
		ctx = users.WithProfileRejection(ctx, rejection, true)
	}
	if err != nil {
		return keepProfileRoute(ctx, owner, fmt.Errorf("%w: %w", ErrUnresolvedReference, err))
	}
	if !matches {
		return keepProfileRoute(ctx, owner, nil)
	}
	if commit.Delete {
		return c.handleProfileDelete(ctx, did)
	}
	deadline := time.Now().Add(identityResolveTimeout)
	err = c.handleProfileUpdate(ctx, did, record, endpoint, proof, deadline, sourceOnly != nil)
	if errors.Is(err, errRoutedCollision) && before.HasUser && proof != nil && (!asserted || !c.bridgeTrust.TrustsActor(proof.Handle, proof.PDSURL)) {
		return c.attemptOrderedProfile(parent, owner, event, &before)
	}
	return err
}

// Backoff delays handle verification, not routing for a known account.
// A pending discovery claim alone must not start a lookup or create a row.
func (c *UserEventConsumer) deferProfileVerification(ctx context.Context, did string, deadline time.Time) error {
	deferred := deferRedrive(fmt.Errorf("%w: profile handle verification debounced for %s", ErrUnresolvedReference, did))
	before, ok := users.LookupSnapshot(ctx)
	if !ok || (before.Version == 0 && !before.HasUser) {
		return deferred
	}
	owner, ok := c.userService.(accountOwner)
	if !ok || c.uncachedIdentityResolver == nil {
		return errors.New("profile endpoint resolution is not configured")
	}
	lookup, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	doc, err := c.uncachedIdentityResolver.ResolveDeclaredIdentity(lookup, did)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		err = users.ValidateAccountDocument(did, doc)
	}
	if err != nil {
		return classifyFreshProfileResolveError(did, "read profile identity document", err)
	}
	if err := owner.RecordEndpoint(ctx, doc, true); err != nil {
		return endpointWriteError(err)
	}
	return deferred
}

// A stored route alone cannot authorize a getRecord answer. On a source-only
// restart also check that the bridge declaration still permits clearing origin.
func (c *UserEventConsumer) recheckProfileRoute(ctx context.Context, owner accountOwner, before users.AccountSnapshot, endpoint string, recheckRejection bool) (*identity.DeclaredIdentity, error) {
	if c.uncachedIdentityResolver == nil {
		return nil, fmt.Errorf("%w: cannot recheck profile declaration", ErrUnresolvedReference)
	}
	lookup, cancel := context.WithTimeout(ctx, identityResolveTimeout)
	defer cancel()
	doc, err := c.uncachedIdentityResolver.ResolveDeclaredIdentity(lookup, before.DID)
	if err == nil {
		err = users.ValidateAccountDocument(before.DID, doc)
	}
	if err != nil {
		return nil, classifyFreshProfileResolveError(before.DID, "recheck profile declaration", err)
	}
	conflict := before.Paired && !strings.EqualFold(before.Handle, doc.DeclaredHandle)
	if doc.PDSURL != endpoint || (conflict && !recheckRejection) {
		err = users.ErrIdentityChanged
	} else if recheckRejection && c.bridgeTrust.TrustsActor(doc.DeclaredHandle, endpoint) {
		err = fmt.Errorf("%w: profile requires bridge verification", ErrUnresolvedReference)
	}
	if doc.PDSURL == endpoint && !conflict {
		return nil, err
	}
	if err != nil {
		if writeErr := owner.RecordEndpoint(ctx, doc, true); writeErr != nil {
			return nil, endpointWriteError(writeErr)
		}
		return nil, err
	}
	return doc, nil
}

func sameProfileOrigin(delivered, current map[string]any) bool {
	raw, _ := userProfileOriginFromRecord(delivered)
	origin := sanitizeUserProfileOrigin(raw)
	now, _ := userProfileOriginFromRecord(current)
	return origin.Origin != "" && origin == sanitizeUserProfileOrigin(now)
}
