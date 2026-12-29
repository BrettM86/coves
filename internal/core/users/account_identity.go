package users

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"Coves/internal/atproto/identity"
)

// ErrAccountIdentity distinguishes a failed observation from a failed write.
var ErrAccountIdentity = errors.New("account identity not accepted")

var (
	ErrIdentityChanged      = errors.New("account identity changed during lookup")
	ErrLifetimeChanged      = errors.New("account erased during lookup")
	ErrVerificationDeadline = fmt.Errorf("handle verification budget exhausted: %w", context.DeadlineExceeded)
)

// AccountSnapshot is the precondition of a single lookup, not evidence.
// Version zero means no accepted identity; Lifetime survives identity removal.
type AccountSnapshot struct {
	DID, Handle       string
	Version, Lifetime int64
	Claim             int64
	HasUser           bool
	Paired            bool
	Erased            bool
}

type snapshotKey struct{}

func LookupSnapshot(ctx context.Context) (AccountSnapshot, bool) {
	v, ok := ctx.Value(snapshotKey{}).(AccountSnapshot)
	return v, ok
}

// CaptureIdentity binds the version before remote work. Nested indexing must
// not give an earlier answer a new precondition.
func (s *userService) CaptureIdentity(ctx context.Context, did string) (context.Context, error) {
	if prior, ok := LookupSnapshot(ctx); ok {
		if prior.DID != did {
			return nil, identity.ErrIdentitySubjectMismatch
		}
		return ctx, nil
	}
	store, ok := s.userRepo.(interface {
		AccountSnapshot(context.Context, string) (AccountSnapshot, error)
	})
	if !ok {
		return ctx, nil
	}
	v, err := store.AccountSnapshot(ctx, did)
	if err != nil {
		return nil, err
	}
	return context.WithValue(ctx, snapshotKey{}, v), nil
}

var errMissingAccountEndpoint = errors.New("account document has no service endpoint")

// BeginDiscovery publishes a first lookup before network I/O. Nested callers
// inherit its original fence; only the publisher owns cleanup.
func (s *userService) BeginDiscovery(ctx context.Context, did string) (context.Context, func(), error) {
	before, nested := LookupSnapshot(ctx)
	if nested && before.DID != did {
		return nil, nil, identity.ErrIdentitySubjectMismatch
	}
	store, ok := s.userRepo.(interface {
		ClaimDiscovery(context.Context, string) (AccountSnapshot, error)
		ReleaseDiscovery(context.Context, int64) error
	})
	if !ok {
		lookup, err := s.CaptureIdentity(ctx, did)
		return lookup, func() {}, err
	}
	if nested && (before.Version != 0 || before.Claim != 0) {
		return ctx, func() {}, nil
	}
	v, err := store.ClaimDiscovery(ctx, did)
	if err != nil {
		return nil, nil, err
	}
	return context.WithValue(ctx, snapshotKey{}, v), func() {
		if v.Claim == 0 {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if err := store.ReleaseDiscovery(cleanup, v.Claim); err != nil {
			slog.Warn("account discovery cleanup failed; lease will expire", "error", err)
		}
	}, nil
}

// EndpointFallback selects routing evidence when joint verification cannot
// be accepted. Reads are chronological, regardless of which one checked the
// handle. A subject mismatch invalidates the lookup, not just that read.
// The second result permits retaining unchanged proof, never creating it.
func EndpointFallback(did string, first, latest *identity.DeclaredIdentity, verified *identity.Identity, lookupErr error) (*identity.DeclaredIdentity, bool) {
	if errors.Is(lookupErr, identity.ErrIdentitySubjectMismatch) ||
		(first != nil && first.DID != did) || (latest != nil && latest.DID != did) || (verified != nil && verified.DID != did) {
		return nil, false
	}
	document := latest
	if ValidateAccountDocument(did, latest) != nil {
		if ValidateAccountDocument(did, first) != nil {
			return nil, false
		}
		document = first
	} else if first != nil && first.PDSURL != latest.PDSURL && ValidateAccountDocument(did, first) == nil {
		// Route to the latest service, but a move breaks prior proof even
		// when the second read returns to the stored endpoint.
		return latest, false
	}
	// A changed declaration breaks proof even if one service is incomplete
	// or the second read returns to the previously verified handle.
	if first != nil && latest != nil && !strings.EqualFold(first.DeclaredHandle, latest.DeclaredHandle) {
		return document, false
	}
	if lookupErr != nil || verified == nil {
		return document, true
	}
	handle, err := identity.VerifiedHandle(verified, did)
	return document, err == nil && strings.EqualFold(handle, document.DeclaredHandle)
}

// UnverifiedEndpoint never creates proof. A failed read is not a move.
func UnverifiedEndpoint(did, handle, endpoint string, paired, transient bool, document *identity.DeclaredIdentity) (string, bool) {
	if ValidateAccountDocument(did, document) != nil {
		return "", false
	}
	return document.PDSURL, paired && transient && handle != "" && strings.EqualFold(document.DeclaredHandle, handle) && endpoint == document.PDSURL
}

// RecordEndpoint uses the original lookup context even after a rolled-back
// unique handle conflict. No admission or account effects accompany it.
func (s *userService) RecordEndpoint(ctx context.Context, document *identity.DeclaredIdentity, transient bool) error {
	v, ok := LookupSnapshot(ctx)
	if !ok || ValidateAccountDocument(v.DID, document) != nil {
		return nil
	}
	if v.Version == 0 && ctx.Value(registrationKey{}) != nil {
		return nil
	}
	writer, ok := s.userRepo.(interface {
		RecordEndpoint(context.Context, *identity.DeclaredIdentity, bool) error
	})
	if !ok {
		return errors.New("missing account endpoint writer")
	}
	return writer.RecordEndpoint(ctx, document, transient)
}

// RefreshKnownEndpoint follows moves while reverse verification is deferred.
func (s *userService) RefreshKnownEndpoint(ctx context.Context, did string) error {
	if s.uncachedIdentityResolver == nil {
		return nil
	}
	lookup, err := s.CaptureIdentity(ctx, did)
	if err != nil {
		return err
	}
	before, ok := LookupSnapshot(lookup)
	if !ok || before.Version == 0 || before.Erased {
		return nil
	}
	document, err := s.uncachedIdentityResolver.ResolveDeclaredIdentity(lookup, did)
	if err != nil {
		return err
	}
	return s.RecordEndpoint(lookup, document, true)
}

func (s *userService) recordConflict(ctx context.Context, did, endpoint string, cause error) error {
	if !errors.Is(cause, ErrHandleAlreadyTaken) {
		return cause
	}
	if err := s.RecordEndpoint(ctx, &identity.DeclaredIdentity{DID: did, PDSURL: endpoint}, false); err != nil {
		return err
	}
	return cause
}

// ResolveAccountIdentity checks the document independently of the directory's
// bidirectional verification. Neither answer can substitute for the other.
func ResolveAccountIdentity(ctx context.Context, resolver identity.UncachedResolver, did string, service UserService) (*identity.Identity, error) {
	// Registration alone is not evidence that an unknown DID belongs here.
	var owner endpointOwner
	if before, ok := LookupSnapshot(ctx); ok && before.Version != 0 {
		owner, _ = service.(endpointOwner)
	}
	return resolveAccount(ctx, resolver, did, owner)
}

type endpointOwner interface {
	RecordEndpoint(context.Context, *identity.DeclaredIdentity, bool) error
}

// A failed verification can have consumed the original version. Keep the
// accepted declaration distinct from a failure to read or write a route.
type routedFailure struct {
	err      error
	document *identity.DeclaredIdentity
}

func (e *routedFailure) Error() string { return e.err.Error() }
func (e *routedFailure) Unwrap() error { return e.err }

func resolveAccount(ctx context.Context, resolver identity.UncachedResolver, did string, owner endpointOwner) (*identity.Identity, error) {
	document, err := resolver.ResolveDeclaredIdentity(ctx, did)
	if err != nil {
		return nil, fmt.Errorf("%w: read account document: %w", ErrAccountIdentity, err)
	}
	if err := ValidateAccountDocument(did, document); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAccountIdentity, err)
	}
	// Leave part of a bounded hydration budget for accepting the document
	// if DNS or well-known stalls. Never write after caller cancellation.
	verifyCtx := ctx
	if deadline, ok := ctx.Deadline(); ok && owner != nil {
		var cancel context.CancelFunc
		verifyCtx, cancel = context.WithDeadline(ctx, deadline.Add(-min(time.Until(deadline)/10, 250*time.Millisecond)))
		defer cancel()
	}
	verified, latest, err := identity.VerifyAccount(verifyCtx, resolver, did)
	lookupErr := errors.Join(err, verifyCtx.Err())
	if latest != nil && latest.DID != did {
		err = identity.ErrIdentitySubjectMismatch
	} else if err == nil {
		err = CheckAccountIdentity(did, document, verified)
	} else {
		err = fmt.Errorf("verify account handle: %w", err)
	}
	if verifyCtx.Err() != nil && !errors.Is(err, identity.ErrIdentitySubjectMismatch) {
		err = verifyCtx.Err()
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			err = ErrVerificationDeadline
		}
	}
	if err != nil {
		failure := fmt.Errorf("%w: %w", ErrAccountIdentity, err)
		if owner != nil && !errors.Is(err, identity.ErrIdentitySubjectMismatch) {
			fallback, retain := EndpointFallback(did, document, latest, verified, lookupErr)
			if writeErr := owner.RecordEndpoint(ctx, fallback, retain); writeErr != nil {
				return nil, writeErr
			}
			if fallback != nil {
				// An invalid reverse result can omit the handle. It does not
				// disprove bridge eligibility of the original declaration.
				if fallback.DeclaredHandle == "" && fallback.PDSURL == document.PDSURL {
					fallback = document
				}
				return nil, &routedFailure{failure, fallback}
			}
		}
		return nil, failure
	}
	return verified, nil
}

// ValidateAccountDocument checks subject and routing evidence, not handle proof.
func ValidateAccountDocument(did string, document *identity.DeclaredIdentity) error {
	if document == nil {
		return errors.New("missing account document")
	}
	if document.DID != did {
		return identity.ErrIdentitySubjectMismatch
	}
	if document.PDSURL == "" {
		return errMissingAccountEndpoint
	}
	endpoint, err := url.Parse(document.PDSURL)
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil ||
		(endpoint.Scheme != "https" && endpoint.Scheme != "http") || strings.ContainsAny(document.PDSURL, "?#") || strings.HasSuffix(endpoint.Host, ":") {
		return errors.New("invalid account service endpoint")
	}
	if port := endpoint.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return errors.New("invalid account service port")
		}
	}
	return nil
}

// CheckAccountIdentity also applies to consumers that must screen the
// declaration against bridge policy before spending time on verification.
func CheckAccountIdentity(did string, document *identity.DeclaredIdentity, verified *identity.Identity) error {
	if err := ValidateAccountDocument(did, document); err != nil {
		return err
	}
	handle, err := identity.VerifiedHandle(verified, did)
	if err != nil {
		return err
	}
	if document.PDSURL != verified.PDSURL || !strings.EqualFold(document.DeclaredHandle, handle) {
		return errors.New("account document changed during verification")
	}
	return nil
}

type profileVerificationKey struct{}

// WithProfileVerification carries a fresh pair for atomic acceptance with
// the profile. Ordered discovery may project a new account in that transaction.
func WithProfileVerification(ctx context.Context, proof *identity.Identity) context.Context {
	return context.WithValue(ctx, profileVerificationKey{}, *proof)
}

func ProfileVerification(ctx context.Context) (identity.Identity, bool) {
	proof, ok := ctx.Value(profileVerificationKey{}).(identity.Identity)
	return proof, ok
}

type requiredAccountIdentity struct{}

type registrationKey struct{}

// RequireRegistrationIdentity keeps failed creation rechecks and collisions
// from indexing a previously unknown registrant. Profile discovery is separate.
func RequireRegistrationIdentity(ctx context.Context, expected *identity.Identity) context.Context {
	return context.WithValue(RequireAccountIdentity(ctx, expected), registrationKey{}, true)
}

// RequireAccountIdentity binds a domain or bridge admission to its subject
// and pair. It can only reject a subsequent observation, never authorize one.
func RequireAccountIdentity(ctx context.Context, expected *identity.Identity) context.Context {
	return context.WithValue(ctx, requiredAccountIdentity{}, *expected)
}

// RequiresAccountIdentity distinguishes admission from ordinary indexing,
// where reusing another writer's winning observation is sufficient.
func RequiresAccountIdentity(ctx context.Context) bool {
	_, required := ctx.Value(requiredAccountIdentity{}).(identity.Identity)
	return required
}

// MatchesAdmission checks the fresh pair used for domain or origin admission
// against the account observation, not just the projected PDS hostname.
func MatchesAdmission(ctx context.Context, did, handle, endpoint string) bool {
	expected, ok := ctx.Value(requiredAccountIdentity{}).(identity.Identity)
	return ok && expected.DID == did && expected.PDSURL == endpoint && strings.EqualFold(expected.Handle, handle)
}

func (s *userService) accountIdentity(ctx context.Context, did string) (*identity.Identity, error) {
	current, err := resolveAccount(ctx, s.uncachedIdentityResolver, did, s)
	if err != nil {
		return nil, err
	}
	if RequiresAccountIdentity(ctx) && !MatchesAdmission(ctx, did, current.Handle, current.PDSURL) {
		if before, ok := LookupSnapshot(ctx); ok && before.Version != 0 {
			doc := &identity.DeclaredIdentity{DID: did, DeclaredHandle: current.Handle, PDSURL: current.PDSURL}
			if err := s.RecordEndpoint(ctx, doc, true); err != nil {
				return nil, err
			}
		}
		return nil, fmt.Errorf("%w: account identity changed after admission", ErrAccountIdentity)
	}
	_, handle, err := s.normalizeHandleUpdate(did, current.Handle)
	if err != nil {
		if writeErr := s.RecordEndpoint(ctx, &identity.DeclaredIdentity{DID: did, PDSURL: current.PDSURL}, false); writeErr != nil {
			return nil, writeErr
		}
		return nil, fmt.Errorf("%w: %w", ErrAccountIdentity, err)
	}
	return &identity.Identity{DID: did, Handle: handle, PDSURL: current.PDSURL}, nil
}
