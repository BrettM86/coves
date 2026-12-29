package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	indigoIdentity "github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// DeclaredIdentity is what a DID document asserts about itself, read without
// any handle resolution. DeclaredHandle is NOT verified: the document's owner
// writes it, so it is only good for deciding whether verifying it is worth a
// network call. It is empty when the document declares no valid handle.
type DeclaredIdentity struct {
	DID            string
	DeclaredHandle string
	PDSURL         string
}

// UncachedResolver is the resolver NewUncachedResolver returns: a Resolver that
// never caches, plus a DID document read with no handle I/O.
type UncachedResolver interface {
	Resolver

	// ResolveDeclaredIdentity fetches did's document through the same PLC
	// directory and SSRF-guarded client as Resolve, and makes no DNS or
	// well-known request for the handle it declares. A caller that would reject
	// the identity on its document alone can do so before Resolve spends time
	// on a handle domain the identity's owner controls.
	ResolveDeclaredIdentity(ctx context.Context, did string) (*DeclaredIdentity, error)
}

// NewUncachedResolver resolves identities without a cache so identity-event
// refresh does not trust an answer cached before the event arrived.
func NewUncachedResolver(config Config) UncachedResolver {
	requireWellKnownHostsGate(config)
	if config.PLCURL == "" {
		config.PLCURL = "https://plc.directory"
	}
	if config.httpClient == nil {
		config.httpClient = resolverHTTPClient(config.allowPrivateHosts)
	}
	return newBaseResolverWithWellKnownHosts(config.PLCURL, config.httpClient, config.wellKnownHosts, config.didWebHosts)
}

// ResolveDeclaredIdentity implements UncachedResolver. Errors are classified
// like Resolve's: ErrInvalidIdentifier, ErrNotFound, or ErrResolutionFailed.
func (r *baseResolver) ResolveDeclaredIdentity(ctx context.Context, didStr string) (*DeclaredIdentity, error) {
	did, err := syntax.ParseDID(didStr)
	if err != nil {
		return nil, &ErrInvalidIdentifier{
			Identifier: didStr,
			Reason:     fmt.Sprintf("invalid DID format: %v", err),
		}
	}
	doc, err := r.directory.ResolveDID(ctx, did)
	if err != nil {
		if errors.Is(err, indigoIdentity.ErrDIDNotFound) {
			return nil, &ErrNotFound{Identifier: didStr, Reason: err.Error()}
		}
		// Indigo rejects a mismatched document before returning it and
		// exposes no sentinel. Keep this distinct from a directory outage.
		if err.Error() == "document ID did not match DID" {
			err = ErrIdentitySubjectMismatch
		}
		return nil, &ErrResolutionFailed{Identifier: didStr, Reason: err.Error(), Err: err}
	}
	ident := indigoIdentity.ParseIdentity(doc)
	declared := &DeclaredIdentity{DID: ident.DID.String(), PDSURL: ident.PDSEndpoint()}
	if handle, handleErr := ident.DeclaredHandle(); handleErr == nil {
		declared.DeclaredHandle = handle.String()
	}
	return declared, nil
}

// VerifyAccount keeps a failed reverse lookup distinct from a negative
// answer. Indigo's LookupDID turns both into handle.invalid. Use the same
// configured directory for both legs, without changing ordinary cache reads.
// Return the document separately: a reverse lookup failure cannot turn a
// declaration into a verified handle or erase a newly observed move.
func VerifyAccount(ctx context.Context, resolver Resolver, did string) (*Identity, *DeclaredIdentity, error) {
	r, ok := resolver.(*baseResolver)
	if !ok {
		answer, err := resolver.Resolve(ctx, did)
		if answer == nil {
			return nil, nil, err
		}
		handle, _ := VerifiedHandle(answer, did)
		return answer, &DeclaredIdentity{DID: answer.DID, DeclaredHandle: handle, PDSURL: answer.PDSURL}, err
	}
	doc, err := r.ResolveDeclaredIdentity(ctx, did)
	if err != nil {
		return nil, nil, err
	}
	answer := &Identity{DID: doc.DID, PDSURL: doc.PDSURL, Handle: InvalidHandle, ResolvedAt: time.Now().UTC(), Method: MethodHTTPS}
	if doc.DID != did || doc.DeclaredHandle == "" {
		return answer, doc, nil
	}
	handle := syntax.Handle(doc.DeclaredHandle).Normalize()
	subject, err := r.directory.ResolveHandle(ctx, handle)
	switch {
	case errors.Is(err, indigoIdentity.ErrHandleNotFound), errors.Is(err, indigoIdentity.ErrInvalidHandle), errors.Is(err, indigoIdentity.ErrHandleReservedTLD):
		return answer, doc, nil
	case err != nil:
		// The document still settles host eligibility even when its handle
		// lookup failed. Never expose a verified handle on this path.
		return answer, doc, &ErrResolutionFailed{Identifier: did, Reason: err.Error(), Err: err}
	case subject.String() == did:
		answer.Handle = handle.String()
	}
	return answer, doc, nil
}
