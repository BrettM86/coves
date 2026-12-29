package users

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"Coves/internal/atproto/identity"
	covesoauth "Coves/internal/atproto/oauth"
	"Coves/internal/core/accountbans"
	"Coves/internal/core/accountstatus"
	"Coves/internal/core/blobs"
	"Coves/internal/validation"

	indigoidentity "github.com/bluesky-social/indigo/atproto/identity"
)

// atProto handle validation regex (per official atProto spec: https://atproto.com/specs/handle)
// - Must have at least one dot (domain-like structure)
// - Each segment max 63 chars, total max 253 chars
// - Segments: alphanumeric start/end, hyphens allowed in middle
// - TLD (final segment) must start with letter (not digit)
// - Case-insensitive, normalized to lowercase
var handleRegex = regexp.MustCompile(`^([a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)+[a-zA-Z]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

// Disallowed TLDs per atProto spec
var disallowedTLDs = map[string]bool{
	".alt":       true,
	".arpa":      true,
	".example":   true,
	".internal":  true,
	".invalid":   true,
	".local":     true,
	".localhost": true,
	".onion":     true,
	// .test is allowed for development
}

const (
	minPasswordLength = 8 // Reasonable minimum, though PDS may enforce stricter rules
	maxHandleLength   = 253
)

// pdsAdminCallTimeout bounds outbound calls to the PDS admin API. Generous
// enough for cold disk reads on the PDS, tight enough that a hung admin call
// can't pin a sign-up caller for the request's full lifetime.
const pdsAdminCallTimeout = 10 * time.Second

// profileBackfillTimeout bounds the detached profile-backfill fetch+store. The
// backfill goroutine is decoupled from the caller's request context, so this
// is its only deadline.
const profileBackfillTimeout = 10 * time.Second

type userService struct {
	userRepo                 UserRepository
	erasureFollowUp          ErasureFollowUp      // Optional; runs after a committed erasure.
	accountBans              accountbans.Reader   // Optional; when set, banned accounts' profiles read as suspended to others.
	accountStatuses          accountstatus.Reader // Optional; when set, PDS-restricted accounts' profiles read as suspended to others.
	identityResolver         identity.Resolver
	uncachedIdentityResolver identity.UncachedResolver
	sessionHandles           SessionHandleUpdater
	defaultPDS               string // Default PDS URL for this Coves instance (used when creating new local users via registration API)

	// instanceDomain is this instance's handle domain (e.g. coves.social), used
	// to reserve the "c-" community namespace against local registrations.
	// Empty disables the check. See validateLocalHandleNamespace.
	instanceDomain string

	// communityNameTaken reports whether a community on this instance holds a
	// name. Optional; when set, hosted sign-up refuses that name. See
	// WithCommunityNameCheck.
	communityNameTaken CommunityNameChecker

	// signupTickets checks and claims sign-up tickets for the create-account
	// call. nil → CreateHostedAccount returns ErrSignupDisabled (503).
	signupTickets SignupTickets

	// pdsAdminPassword authenticates against the PDS admin API for minting
	// single-use invite codes. Paired with the literal admin username "admin"
	// (PDS convention). Empty → CreateHostedAccount returns ErrSignupDisabled.
	pdsAdminPassword string

	// pdsAdminClient is reused across calls so HTTP/1.1 keep-alive and TLS
	// session resumption actually kick in.
	pdsAdminClient *http.Client

	// profileBackfillClient, when non-nil, enables profile backfill on IndexUser:
	// a user indexed with no profile data gets their social.coves.actor.profile
	// record fetched directly from their PDS. This reconciles profile firehose
	// events that were missed (a profile is written once at rkey "self", so a
	// missed create event is never re-emitted). nil → backfill disabled.
	profileBackfillClient *http.Client

	// oauthDirectory is the OAuth client's identity directory, purged of a new
	// account's handle so its cached not-found does not fail the first sign-in.
	// nil → nothing to purge.
	oauthDirectory indigoidentity.Directory
}

// NewProfileBackfillClient builds the client the detached profile backfill
// fetches through, and is the dev gate for this call site.
//
// # WHAT IT IS GUARDING
//
// backfillProfile fetches `pdsURL` — taken from the indexed user's record, so
// chosen by whoever that user's PDS says it is — from a goroutine detached from
// the request that started it. Nothing waits on it and nothing retries it, so
// today a refusal, a timeout and a hang are all equally invisible. That is the
// second half of what makes this site worth closing: an SSRF nobody can see is
// also a control nobody can tell is working.
//
// # THE BOOLEAN IS THE GATE
//
// It takes an allow-private boolean rather than returning options, because
// WithProfileBackfill takes a whole client and there is nothing to append to.
// The contract is the same as PrivateHostOptions everywhere else: FALSE MUST
// PRODUCE A GUARDED CLIENT, and `.env.ci:140` sets IS_DEV_ENV=true so `make ci`
// never evaluates that branch anywhere else. This function is where it is
// tested.
//
// # THE DEV GATE IS THE ONLY THING A CALLER MAY SAY
//
// It takes the gate and nothing else, so "production cannot open the guard" is a
// fact about the signature rather than a description of current call sites. It
// used to take `opts ...covesoauth.Option` as a test seam — an EXPORTED type,
// and covesoauth.WithPrivateAddressesAllowed() is an exported option, so any
// package in the tree could open the guard here with nothing for the audit to
// grep. The seam is real and still needed (a guard test that builds its own
// client proves only that internal/atproto/oauth works), so it moved down to
// newProfileBackfillClient, which is unexported and reachable only from this
// package's own tests. That mirrors jetstream's newWellKnownClient, blobs'
// newBlobUploadClient and the aggregator's registerHTTPClient.
//
// # THE TIMEOUT IS THIS SITE'S OWN, AND IT IS THE SECOND OF TWO
//
// profileBackfillTimeout is re-applied over the shared client's 15s ceiling.
// backfillProfile detaches from its caller with context.WithoutCancel and then
// re-bounds with context.WithTimeout on the SAME constant, so the two agree by
// construction and the fetch is bounded even if this line is lost. Keep them
// equal: a client ceiling above the context deadline makes this field dead, and
// one below it silently shortens every backfill.
//
// # SO IS THE BYTE CEILING, AND IT IS THIRTY-TWO TIMES SMALLER THAN THE DEFAULT
//
// maxProfileResponseBytes is 1 MiB against oauth.DefaultMaxResponseBytes's
// 32 MiB, and oauth.DefaultMaxResponseBytes documents by name that a caller
// holding its own limit has to state it. FetchProfileRecord's io.LimitReader is
// only half of that limit: it bounds what io.ReadAll ALLOCATES and has no say
// over a response that ANNOUNCES its length, which the transport refuses before
// a byte of body is read. Inheriting the shared default left this site — a fetch
// against whatever host the indexed user's PDS names, from a goroutine nothing
// waits on — running a ceiling thirty-two times looser than the one written
// beside the read.
//
// EXACTLY THE LIMIT, NOT ONE ABOVE IT, and the difference from
// imageproxy/fetcher.go and posts' newGuardedRematerializeBlobClient is in what
// those two sites read. Both probe one byte PAST their own cap so that an
// oversized body is DETECTED rather than truncated, and a transport cap set to
// exactly their cap clips the probing byte. FetchProfileRecord reads
// maxProfileResponseBytes and stops, so there is no probe to make room for and a
// cap one byte higher would be a number describing nothing.
func NewProfileBackfillClient(allowPrivateHosts bool) *http.Client {
	return newProfileBackfillClient(allowPrivateHosts)
}

// newProfileBackfillClient is NewProfileBackfillClient with the test seam
// attached, unexported so that the seam cannot be reached from outside this
// package. See NewProfileBackfillClient for everything the numbers below mean.
func newProfileBackfillClient(allowPrivateHosts bool, opts ...covesoauth.Option) *http.Client {
	// The site's own cap goes in BEFORE opts, so the test seam keeps its ability
	// to override — and after PrivateAddressOptions, which is one-way and cannot
	// be affected by either.
	client := covesoauth.NewSSRFSafeHTTPClient(append(
		covesoauth.PrivateAddressOptions(allowPrivateHosts),
		append([]covesoauth.Option{
			covesoauth.WithMaxResponseBytes(maxProfileResponseBytes),
		}, opts...)...,
	)...)
	client.Timeout = profileBackfillTimeout
	return client
}

// UserServiceOption configures optional behavior on the user service.
type UserServiceOption func(*userService)

type SessionHandleUpdater interface {
	UpdateHandleByDID(ctx context.Context, did, newHandle string) (int64, error)
}

func WithSessionHandleUpdater(updater SessionHandleUpdater) UserServiceOption {
	return func(s *userService) { s.sessionHandles = updater }
}

// WithUncachedIdentityResolver makes the service resolve account writes by DID
// rather than accepting a pre-resolved identity from the caller.
func WithUncachedIdentityResolver(resolver identity.UncachedResolver) UserServiceOption {
	return func(s *userService) { s.uncachedIdentityResolver = resolver }
}

// WithProfileBackfill enables best-effort profile backfill while a user is
// indexed (see profileBackfillClient) — by either door, since IndexUser and
// IndexAuthenticatedUser share the tail that runs it. Pass nil to use
// NewProfileBackfillClient's GUARDED client. The fetch+store runs in a detached
// goroutine so it never blocks those callers (the OAuth callback, signup, the
// Jetstream consumers); failures are logged only — run cmd/backfill-profiles to
// reconcile users whose backfill fetch failed.
//
// # THE NIL FALLBACK GOES THROUGH THE GATE, NOT AROUND IT
//
// A nil client falls back to NewProfileBackfillClient(false) rather than a bare
// http.Client so the default is always SSRF-guarded. The dev hatch is
// deliberately unreachable from here: callers that want it pass
// NewProfileBackfillClient(true) explicitly (as cmd/server does from cfg.IsDevEnv).
func WithProfileBackfill(client *http.Client) UserServiceOption {
	return func(s *userService) {
		if client == nil {
			client = NewProfileBackfillClient(false)
		}
		s.profileBackfillClient = client
	}
}

// ErasureFollowUp runs after an account erasure commits.
type ErasureFollowUp interface {
	AfterErasure(ctx context.Context, did string)
}

// WithErasureFollowUp sets the follow-up DeleteAccount calls after a
// successful erasure.
func WithErasureFollowUp(f ErasureFollowUp) UserServiceOption {
	return func(s *userService) {
		s.erasureFollowUp = f
	}
}

// WithInstanceDomain supplies this instance's handle domain (e.g. coves.social)
// so local registrations can be held out of the reserved community namespace.
// Empty (the default) disables the reservation check.
func WithInstanceDomain(domain string) UserServiceOption {
	return func(s *userService) {
		s.instanceDomain = strings.ToLower(strings.TrimSpace(domain))
	}
}

// CommunityNameChecker reports whether a community on this instance already
// holds name (the label in front of the instance domain).
type CommunityNameChecker func(ctx context.Context, name string) (bool, error)

// WithCommunityNameCheck makes sign-up (both create-account paths) refuse a
// name a community on this instance holds. Communities and users share the
// instance's handle namespace: a new community's bare handle is already
// refused by the PDS, but a legacy community holds c-{name}, so without this
// check a user could take the bare {name} handle that community's name points
// at. An existing user can still switch to such a name with the PDS's
// updateHandle until the legacy communities are renamed to bare handles.
func WithCommunityNameCheck(check CommunityNameChecker) UserServiceOption {
	return func(s *userService) {
		s.communityNameTaken = check
	}
}

// communityHandlePrefix mirrors the communities package's reserved prefix.
// Duplicated rather than imported to keep users from depending on communities;
// the two must stay in sync.
const communityHandlePrefix = "c-"

// validateLocalHandleNamespace rejects handles that squat the community
// namespace on THIS instance. Legacy community actors hold
// c-{name}.{instanceDomain}, and clients strip one leading "c-" to get the name
// they display, so a user holding c-gardening.coves.social would hold the
// handle the AppView treats as the legacy "gardening" community's identity.
// New communities get bare handles, which the PDS keeps unique on its own.
//
// Scoped deliberately to our own domain: a remote user legitimately named
// c-foo.example.com is in someone else's namespace and must still index fine.
func (s *userService) validateLocalHandleNamespace(handle string) error {
	if s.instanceDomain == "" {
		return nil
	}
	handle = strings.ToLower(strings.TrimSpace(handle))
	if !strings.HasSuffix(handle, "."+s.instanceDomain) {
		return nil
	}
	firstLabel, _, _ := strings.Cut(handle, ".")
	if strings.HasPrefix(firstLabel, communityHandlePrefix) {
		return &InvalidHandleError{
			Handle: handle,
			Reason: `handles starting with "c-" are reserved for communities on this instance`,
		}
	}
	return nil
}

// NewUserService creates a new user service.
// signupTickets and pdsAdminPassword may be nil/empty when the create-account
// call is not enabled; in that case CreateHostedAccount returns
// ErrSignupDisabled — surfaced as 503 so misconfiguration is observable.
func NewUserService(
	userRepo UserRepository,
	identityResolver identity.Resolver,
	defaultPDS string,
	signupTickets SignupTickets,
	pdsAdminPassword string,
	opts ...UserServiceOption,
) UserService {
	s := &userService{
		userRepo:         userRepo,
		identityResolver: identityResolver,
		defaultPDS:       defaultPDS,
		signupTickets:    signupTickets,
		pdsAdminPassword: pdsAdminPassword,
		pdsAdminClient:   &http.Client{Timeout: pdsAdminCallTimeout}, // coves:allow-bare-client: pdsAdminClient talks to the AppView's own PDS from operator config
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// CreateUser creates a new user in the AppView database
// This method is idempotent: if a user with the same DID already exists, it returns the existing user
func (s *userService) CreateUser(ctx context.Context, req CreateUserRequest) (*User, error) {
	return s.createUser(ctx, req, IndexSourceAccount)
}

// createUser is CreateUser with the row's IndexSource. An account source
// upgrades an existing author-hydration row to an account row; nothing
// downgrades one.
func (s *userService) createUser(ctx context.Context, req CreateUserRequest, source IndexSource) (*User, error) {
	if s.uncachedIdentityResolver != nil {
		var err error
		var release func()
		ctx, release, err = s.BeginDiscovery(ctx, req.DID)
		if err != nil {
			return nil, err
		}
		defer release()
		current, err := s.accountIdentity(ctx, req.DID)
		if err != nil {
			return nil, err
		}
		req.Handle, req.PDSURL = current.Handle, current.PDSURL
	}
	if err := s.validateCreateRequest(req); err != nil {
		return nil, err
	}

	// Normalize handle
	req.Handle = strings.TrimSpace(strings.ToLower(req.Handle))
	req.DID = strings.TrimSpace(req.DID)
	req.PDSURL = strings.TrimSpace(req.PDSURL)

	user := &User{
		DID:         req.DID,
		Handle:      req.Handle,
		PDSURL:      req.PDSURL,
		IndexSource: source,
	}

	before, _ := LookupSnapshot(ctx)
	if before.Handle != "" {
		if err := s.purgeFormerHandle(ctx, before.Handle, user.Handle); err != nil {
			return nil, err
		}
	}
	createdUser, err := s.userRepo.Create(ctx, user)
	if errors.Is(err, ErrHandleAlreadyTaken) && s.uncachedIdentityResolver != nil {
		return nil, s.recordConflict(ctx, req.DID, req.PDSURL, err)
	}
	if err != nil {
		// If user with this DID already exists, fetch and return it (idempotent behavior)
		if errors.Is(err, ErrUserAlreadyExists) {
			existingUser, getErr := s.userRepo.GetByDID(ctx, req.DID)
			if getErr != nil {
				return nil, fmt.Errorf("user exists but failed to fetch: %w", getErr)
			}
			if s.uncachedIdentityResolver != nil && (existingUser.Handle != req.Handle || existingUser.PDSURL != req.PDSURL) {
				if err := s.purgeFormerHandle(ctx, existingUser.Handle, req.Handle); err != nil {
					return nil, err
				}
				updated, err := s.UpdateVerifiedIdentity(ctx, req.DID, req.Handle, req.PDSURL)
				if err == nil {
					s.syncRenamedSessions(ctx, existingUser.Handle, updated)
				}
				return updated, err
			}
			return existingUser, nil
		}
		// For other errors (validation, handle conflict, etc.), return the error
		return nil, err
	}

	if before.Handle != "" {
		s.syncRenamedSessions(ctx, before.Handle, createdUser)
	}
	return createdUser, nil
}

func (s *userService) purgeFormerHandle(ctx context.Context, oldHandle, handle string) error {
	if oldHandle != handle && s.identityResolver != nil {
		if err := s.identityResolver.Purge(ctx, oldHandle); err != nil {
			return fmt.Errorf("purge former account handle: %w", err)
		}
	}
	return nil
}

func (s *userService) syncRenamedSessions(ctx context.Context, oldHandle string, current *User) {
	if s.sessionHandles != nil && oldHandle != current.Handle {
		if _, err := s.sessionHandles.UpdateHandleByDID(ctx, current.DID, current.Handle); err != nil {
			slog.Warn("failed to sync renamed account sessions", "did", current.DID, "error", err)
		}
	}
}

// PromoteHydratedAuthor accepts the account signal separately from the pair.
// An incomplete document or unverified handle permits only a source change.
// A lookup outage must instead leave the profile eligible for redrive.
func (s *userService) PromoteHydratedAuthor(ctx context.Context, did string) (*User, error) {
	ctx, err := s.CaptureIdentity(ctx, did)
	if err != nil {
		return nil, err
	}
	erased, err := s.IsAccountDeleted(ctx, did)
	if err != nil || erased {
		return nil, err
	}
	prior, err := s.userRepo.GetByDID(ctx, did)
	if err != nil {
		return nil, err
	}
	var current *identity.Identity
	if s.uncachedIdentityResolver != nil {
		current, err = s.accountIdentity(ctx, did)
		switch {
		case err == nil:
			if err := s.purgeFormerHandle(ctx, prior.Handle, current.Handle); err != nil {
				return nil, err
			}
		case ctx.Err() == nil && (errors.Is(err, errMissingAccountEndpoint) || errors.Is(err, identity.ErrHandleUnverified)):
			current = nil
		default:
			return nil, err
		}
	}
	if err := s.writeAuthorPromotion(ctx, did, current); err != nil {
		return nil, err
	}
	updated, err := s.userRepo.GetByDID(ctx, did)
	if err != nil {
		return nil, err
	}
	s.syncRenamedSessions(ctx, prior.Handle, updated)
	return updated, nil
}

// Both a profile and an authenticated login prove account activity. Without
// an accepted pair (including a rolled-back collision), update only the source
// of an existing hydrated row. Never insert or reuse caller-supplied evidence.
func (s *userService) writeAuthorPromotion(ctx context.Context, did string, current *identity.Identity) error {
	writer, ok := s.userRepo.(interface {
		PromoteHydratedAuthor(context.Context, string, string, string) error
	})
	if !ok {
		return fmt.Errorf("%T cannot promote a hydrated author", s.userRepo)
	}
	if current != nil {
		err := writer.PromoteHydratedAuthor(ctx, did, current.Handle, current.PDSURL)
		err = s.recordConflict(ctx, did, current.PDSURL, err)
		if !errors.Is(err, ErrHandleAlreadyTaken) {
			return err
		}
	}
	return writer.PromoteHydratedAuthor(ctx, did, "", "")
}

// GetUserByDID retrieves a user by their DID
func (s *userService) GetUserByDID(ctx context.Context, did string) (*User, error) {
	if strings.TrimSpace(did) == "" {
		return nil, fmt.Errorf("DID is required")
	}

	return s.userRepo.GetByDID(ctx, did)
}

// GetUserByHandle retrieves a user by their handle
func (s *userService) GetUserByHandle(ctx context.Context, handle string) (*User, error) {
	handle = strings.TrimSpace(strings.ToLower(handle))
	if handle == "" {
		return nil, fmt.Errorf("handle is required")
	}

	return s.userRepo.GetByHandle(ctx, handle)
}

// UpdateHandle updates the handle for a user with the given DID
func (s *userService) UpdateHandle(ctx context.Context, did, newHandle string) (*User, error) {
	did, newHandle, err := s.normalizeHandleUpdate(did, newHandle)
	if err != nil {
		return nil, err
	}
	return s.userRepo.UpdateHandle(ctx, did, newHandle)
}

// UpdateVerifiedIdentity writes a verified handle and PDS URL for the user with
// the given DID in one update. The handle gets UpdateHandle's normalization and
// validation; pdsURL is the verified resolution's PDS URL, written as given.
func (s *userService) UpdateVerifiedIdentity(ctx context.Context, did, handle, pdsURL string) (*User, error) {
	did, handle, err := s.normalizeHandleUpdate(did, handle)
	if err != nil {
		return nil, err
	}
	return s.userRepo.UpdateVerifiedIdentity(ctx, did, handle, pdsURL)
}

// normalizeHandleUpdate trims the DID, lowercases and trims the handle, and
// validates the handle's format and local namespace.
func (s *userService) normalizeHandleUpdate(did, handle string) (string, string, error) {
	did = strings.TrimSpace(did)
	handle = strings.TrimSpace(strings.ToLower(handle))

	if did == "" {
		return "", "", fmt.Errorf("DID is required")
	}
	if handle == "" {
		return "", "", fmt.Errorf("handle is required")
	}
	if err := validateHandle(handle); err != nil {
		return "", "", err
	}
	if err := s.validateLocalHandleNamespace(handle); err != nil {
		return "", "", err
	}
	return did, handle, nil
}

// maxOriginUsernameBytes is the longest origin_username ingest stores (the
// 256-byte cap in internal/atproto/jetstream/user_profile_origin.go), so a
// longer name can never match a stored pair.
const maxOriginUsernameBytes = 256

// ResolveActorIdentifierToDID resolves the `actor` parameter of the actor
// queries to a DID. It accepts three forms:
//
//	did:plc:abc123        -> returned unchanged, no lookup
//	alice.bsky.social     -> ResolveHandleToDID (local index, then the resolver)
//	[@]Alice_B@lemmy.world -> the stored (origin_username, origin) pair
//
// The name@host form is answered from the database alone. The pair is written
// only by the trusted bridge, so an address with no stored pair is
// ErrUserNotFound rather than a WebFinger, bridge or PLC lookup. The name is
// split at the LAST @ (a fediverse username may itself contain one) and keeps
// its case: the repository matches it exactly first and only then
// case-insensitively. The host is normalised like every stored origin.
func (s *userService) ResolveActorIdentifierToDID(ctx context.Context, identifier string) (string, error) {
	identifier = strings.TrimSpace(identifier)
	if strings.HasPrefix(identifier, "did:") {
		return identifier, nil
	}
	if !strings.Contains(identifier, "@") {
		return s.ResolveHandleToDID(ctx, identifier)
	}

	scoped := strings.TrimPrefix(identifier, "@")
	separator := strings.LastIndex(scoped, "@")
	if separator < 0 {
		return "", &InvalidHandleError{Handle: identifier, Reason: "expected name@host"}
	}
	username := strings.TrimSpace(scoped[:separator])
	if username == "" {
		return "", &InvalidHandleError{Handle: identifier, Reason: "name before @ cannot be empty"}
	}
	if len(username) > maxOriginUsernameBytes {
		return "", &InvalidHandleError{Handle: identifier, Reason: "name before @ is too long"}
	}
	if !utf8.ValidString(username) || strings.IndexFunc(username, unicode.IsControl) >= 0 {
		return "", &InvalidHandleError{Handle: identifier, Reason: "name before @ must be valid UTF-8 without control characters"}
	}
	origin, err := validation.NormalizeDomain(strings.TrimSpace(scoped[separator+1:]))
	if err != nil {
		return "", &InvalidHandleError{Handle: identifier, Reason: "host after @ must be a valid domain"}
	}

	did, err := s.userRepo.GetDIDByOriginUsername(ctx, username, origin)
	if err != nil {
		return "", fmt.Errorf("resolving actor %s@%s: %w", username, origin, err)
	}
	return did, nil
}

// ResolveHandleToDID resolves a handle to a DID
// This is critical for login: users enter their handle, we resolve to DID
// First checks local database for indexed users (fast path), then falls back
// to external DNS TXT record lookup and HTTPS .well-known/atproto-did resolution
func (s *userService) ResolveHandleToDID(ctx context.Context, handle string) (string, error) {
	handle = strings.TrimSpace(strings.ToLower(handle))
	if handle == "" {
		return "", fmt.Errorf("handle is required")
	}

	// Fast path: check local database first for users we've already indexed
	// This avoids external network calls for known users
	user, err := s.userRepo.GetByHandle(ctx, handle)
	if err == nil && user != nil {
		return user.DID, nil
	}
	// Log database errors (but not "not found" which is expected for unindexed users)
	if err != nil && !errors.Is(err, ErrUserNotFound) {
		log.Printf("Warning: database error during handle lookup for %s (falling back to external resolution): %v", handle, err)
	}
	// If not found locally or error, fall through to external resolution

	// Slow path: use identity resolver for external DNS/HTTPS resolution
	did, _, err := s.identityResolver.ResolveHandle(ctx, handle)
	if err != nil {
		// Translate the resolver's typed errors into this package's vocabulary so
		// callers can tell "no such handle" from "resolution broke". Without this
		// the two are indistinguishable at the API boundary and a nonexistent
		// handle — the single most common failure of a public profile lookup —
		// reads as a server fault.
		var notFound *identity.ErrNotFound
		var invalidIdentifier *identity.ErrInvalidIdentifier
		switch {
		case errors.As(err, &notFound):
			return "", fmt.Errorf("%w: %w", ErrUserNotFound, err)
		case errors.As(err, &invalidIdentifier):
			return "", &InvalidHandleError{Handle: handle, Reason: invalidIdentifier.Reason}
		}
		return "", fmt.Errorf("failed to resolve handle %s: %w", handle, err)
	}

	return did, nil
}

// RegisterAccount creates a new account on the PDS via XRPC
// This is what a UI signup button would call - it handles the PDS account creation
func (s *userService) RegisterAccount(ctx context.Context, req RegisterAccountRequest) (*RegisterAccountResponse, error) {
	if err := s.validateRegisterRequest(req); err != nil {
		return nil, err
	}
	if err := s.refuseCommunityName(ctx, req.Handle); err != nil {
		return nil, err
	}

	// Call PDS com.atproto.server.createAccount XRPC endpoint
	pdsURL := strings.TrimSuffix(s.defaultPDS, "/")
	endpoint := fmt.Sprintf("%s/xrpc/com.atproto.server.createAccount", pdsURL)

	payload := map[string]string{
		"handle":   req.Handle,
		"email":    req.Email,
		"password": req.Password,
	}
	if req.InviteCode != "" {
		payload["inviteCode"] = req.InviteCode
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	// Set timeout to prevent hanging on slow/unavailable PDS
	client := &http.Client{ // coves:allow-bare-client: endpoint is built from s.defaultPDS, operator config, never a caller-supplied host
		Timeout: 10 * time.Second,
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to call PDS: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Printf("Failed to close response body: %v", closeErr)
		}
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, accountRefusalError(resp.StatusCode, body, req.Handle, req.Email, req.Password)
	}

	var pdsResp RegisterAccountResponse
	if err := json.Unmarshal(body, &pdsResp); err != nil {
		return nil, fmt.Errorf("failed to parse PDS response: %w", err)
	}

	// Set the PDS URL in the response (PDS doesn't return this)
	pdsResp.PDSURL = s.defaultPDS

	// Index the new user in local database so they're immediately available for profile lookups
	// This is idempotent - safe to call even if user somehow already exists
	//
	// The GATED IndexUser is right here, despite this being a path the account
	// itself is on: the PDS has just minted this DID, so it is new and cannot
	// carry an erasure marker. Reinstating would be a no-op with a name that
	// claims otherwise, and IndexAuthenticatedUser is meant to stay findable as
	// the marker's one exit.
	if indexErr := s.IndexUser(ctx, pdsResp.DID, pdsResp.Handle, s.defaultPDS); indexErr != nil {
		// Log but don't fail - the account was created successfully on PDS
		// They'll be indexed on first OAuth login if this fails
		log.Printf("Warning: failed to index new user after signup (DID: %s): %v", pdsResp.DID, indexErr)
	}

	return &pdsResp, nil
}

// mintInviteCode calls the PDS admin createInviteCode XRPC. The literal
// admin username "admin" matches the PDS convention; the password comes from
// PDS_ADMIN_PASSWORD. useCount: 1 enforces single-use at the PDS — the invite
// is consumed by the first signup that presents it, and any replay is rejected
// by the PDS as already-used.
func (s *userService) mintInviteCode(ctx context.Context) (string, error) {
	pdsURL := strings.TrimSuffix(s.defaultPDS, "/")
	endpoint := fmt.Sprintf("%s/xrpc/com.atproto.server.createInviteCode", pdsURL)

	body, err := json.Marshal(map[string]int{"useCount": 1})
	if err != nil {
		// In practice unreachable — fixed-shape struct — but wrap with the same
		// sentinel so any "couldn't talk to PDS" path is uniformly observable.
		// Double-%w preserves both the sentinel and the underlying cause for
		// errors.Is/As — collapsing the cause with %v would hide transport
		// errors from callers that switch on them.
		return "", fmt.Errorf("%w: failed to marshal invite request: %w", ErrPDSAdminUnavailable, err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBuffer(body))
	if err != nil {
		return "", fmt.Errorf("%w: failed to create invite request: %w", ErrPDSAdminUnavailable, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	// Stdlib idiom: matches the PDS basic-auth convention (username literal "admin").
	httpReq.SetBasicAuth("admin", s.pdsAdminPassword)

	resp, err := s.pdsAdminClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("%w: failed to call PDS admin API: %w", ErrPDSAdminUnavailable, err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			slog.Warn("mintInviteCode: failed to close response body", slog.String("error", closeErr.Error()))
		}
	}()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("%w: failed to read PDS admin response: %w", ErrPDSAdminUnavailable, err)
	}

	if resp.StatusCode != http.StatusOK {
		return "", NewInviteMintError(resp.StatusCode, string(respBody))
	}

	var parsed struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("%w: failed to parse invite response: %w", ErrPDSAdminUnavailable, err)
	}
	if parsed.Code == "" {
		return "", NewInviteMintError(resp.StatusCode, "empty code in response")
	}
	return parsed.Code, nil
}

// IsAccountDeleted reports whether a DID names an account this AppView was
// asked to erase (migration 036).
//
// It exists on the service because the callers that must consult the marker are
// handlers, and a handler holds a UserService and nothing below it. The
// repository answers through the optional ErasureMarkerStore interface, so the
// assertion below is how the question reaches it — and a repository that cannot
// be asked is an error rather than a "no", because this method answers the
// unauthenticated registration endpoint. See ErasureMarkerStore for why
// IndexUser resolves the same ambiguity the other way.
func (s *userService) IsAccountDeleted(ctx context.Context, did string) (bool, error) {
	lookup, ok := s.userRepo.(ErasureMarkerStore)
	if !ok {
		return false, fmt.Errorf("cannot check the erasure marker for %s: %T does not implement ErasureMarkerStore", did, s.userRepo)
	}

	erased, err := lookup.IsAccountDeleted(ctx, did)
	if err != nil {
		// Wrapped, not swallowed: the caller decides what an unreadable marker
		// means for its own request, and it can only do that if it is told.
		return false, fmt.Errorf("checking the erasure marker for %s: %w", did, err)
	}
	return erased, nil
}

// IndexAuthenticatedUser indexes a user whose own PDS has just attested them,
// clearing any erasure marker on the way in.
//
// It is a separate method from IndexUser rather than a flag on it because the
// two callers know different things. A firehose event says some repo emitted a
// record naming a DID, which a bridge or a replay produces without the
// account's involvement; an OAuth callback says the account is here. Only the
// second is grounds for undoing an erasure, so only the second reaches this
// method. See ErasureMarkerStore for why a repository that cannot answer stops
// the call instead of indexing anyway.
//
// # THE MARKER GOES FIRST
//
// Reinstating before indexing means a failure in between leaves an un-erased
// account with no row — which the next login or firehose event repairs by
// itself. The other order leaves a row the ingestion gate still refuses, and
// nothing repairs that. Of the two ways to fail halfway, only one is
// self-healing.
//
// The reinstatement is unconditional rather than guarded by a marker lookup:
// ReinstateAccount is idempotent, and asking first would be a second round trip
// and a race for an answer that changes nothing about what to do next.
//
// # ONLY THE REINSTATEMENT FAILURE CARRIES ErrReinstateFailed
//
// Its caller treats indexing as best-effort, which is right for a users row
// that failed to write: the next login or firehose event writes it. A marker
// that failed to clear has no such repair — this is its only exit — so the
// account would get a working session and publish into a gate that drops
// everything. The sentinel is how the caller tells those apart; putting it on
// the indexing failure too would have logins refused over something that heals
// itself.
func (s *userService) IndexAuthenticatedUser(ctx context.Context, did, handle, pdsURL string) error {
	store, ok := s.userRepo.(ErasureMarkerStore)
	if !ok {
		return fmt.Errorf("%w: %T cannot reinstate %s", ErrReinstateFailed, s.userRepo, did)
	}

	reinstated, err := store.ReinstateAccount(ctx, did)
	if err != nil {
		return fmt.Errorf("%w for %s before indexing: %w", ErrReinstateFailed, did, err)
	}
	if reinstated {
		// The audit counterpart of DeleteAccount's log line: a deletion this
		// AppView promised to keep has just been reversed, and this is the only
		// place that record can be made. DID only — the handle and PDS belong to
		// the login, not to the erasure.
		slog.Info("erasure marker cleared: account reinstated after authenticated login",
			slog.String("did", did))
	}

	if s.uncachedIdentityResolver != nil {
		var release func()
		ctx, release, err = s.BeginDiscovery(ctx, did)
		if err != nil {
			return err
		}
		defer release()
	}
	err = s.indexUserRecord(ctx, did, handle, pdsURL, IndexSourceAccount)
	if errors.Is(err, ErrAccountIdentity) || errors.Is(err, ErrHandleAlreadyTaken) {
		// Login succeeded independently of the observation. Report its failure
		// even when we can still promote the existing row after reinstatement.
		return errors.Join(err, s.writeAuthorPromotion(ctx, did, nil))
	}
	return err
}

// IndexHydratedAuthor indexes a DID seen only as the author of a record, under
// IndexUser's erasure gate. The row it writes is an author-hydration row, which
// is not account activity: the authored record counts on its own. A DID already
// indexed as an account keeps its account row.
func (s *userService) IndexHydratedAuthor(ctx context.Context, did, handle, pdsURL string) error {
	return s.indexGatedUser(ctx, did, handle, pdsURL, IndexSourceAuthorHydration)
}

// IndexUser creates or updates a user in the local database.
// This is idempotent and safe to call multiple times for the same user.
// If the user exists, their handle is updated if it changed.
// When profile backfill is enabled (WithProfileBackfill) and the indexed user has no
// profile data, their profile record is fetched from their PDS asynchronously and
// best-effort — this heals users whose profile firehose event was never delivered
// without ever blocking or failing the IndexUser call itself.
func (s *userService) IndexUser(ctx context.Context, did, handle, pdsURL string) error {
	return s.indexGatedUser(ctx, did, handle, pdsURL, IndexSourceAccount)
}

// indexGatedUser is IndexUser and IndexHydratedAuthor: the erasure gate, then
// the users row with the given IndexSource.
func (s *userService) indexGatedUser(ctx context.Context, did, handle, pdsURL string, source IndexSource) error {
	// THE ERASURE GATE, and IndexUser is where it belongs because this is the
	// FIREHOSE's door into the users table. A DID appearing in a profile or
	// identity event means only that some repo somewhere emitted a record — a
	// bridge, a replay, an overlapping feed — and any of those can arrive months
	// after the account was erased. Letting it through would make the erasure
	// undone by exactly the replays the marker exists to defend against, and
	// undone silently: the users row reappears and the next replayed post
	// indexes normally.
	//
	// This is not the marker's exit. IndexAuthenticatedUser is, and the
	// difference between them is the whole design: that method is reached from
	// the OAuth callback, where the account itself has authenticated, and this
	// one is reached from the firehose, where nobody has.
	//
	// A LOOKUP FAILURE REFUSES. "I could not read the marker table" and "there
	// is no marker" must never be the same answer, because the second one
	// indexes.
	if lookup, ok := s.userRepo.(ErasureMarkerStore); ok {
		erased, err := lookup.IsAccountDeleted(ctx, did)
		if err != nil {
			return fmt.Errorf("checking the erasure marker for %s before indexing: %w", did, err)
		}
		if erased {
			if RequiresAccountIdentity(ctx) {
				return ErrLifetimeChanged
			}
			// Nil, not an error. Every caller is a firehose consumer, and the
			// connector dead-letters what a handler returns — so refusing with
			// an error would turn each erased account into a permanent stream of
			// redriving profile events. This is not a failure; it is an event
			// with nothing to do.
			log.Printf("INFO: not indexing %s from the firehose: the account was erased (migration 036 marker)", did)
			return nil
		}
	}

	return s.indexUserRecord(ctx, did, handle, pdsURL, source)
}

// indexUserRecord writes the users row with the given IndexSource, and is
// everything the indexing methods do once each has finished deciding whether
// it may.
//
// It is shared rather than copied because the decision is the only difference
// between them: IndexUser refuses an erased DID, IndexAuthenticatedUser
// un-erases it, and from here on the two must stay identical. A second copy of
// this would be a second chance for one door into the users table to acquire a
// behaviour the other lacks.
func (s *userService) indexUserRecord(ctx context.Context, did, handle, pdsURL string, source IndexSource) error {
	// Try to create the user (idempotent - createUser returns existing user if DID exists)
	user, err := s.createUser(ctx, CreateUserRequest{
		DID:    did,
		Handle: handle,
		PDSURL: pdsURL,
	}, source)
	if errors.Is(err, ErrLifetimeChanged) && !RequiresAccountIdentity(ctx) {
		return nil
	}
	if err != nil {
		// A conflict cannot authorize a retry with the caller's handle.
		if s.uncachedIdentityResolver != nil || !errors.Is(err, ErrHandleAlreadyTaken) {
			return err
		}
		// User exists but handle changed - update it
		user, err = s.UpdateHandle(ctx, did, handle)
		if err != nil {
			return fmt.Errorf("failed to update handle for existing user: %w", err)
		}
	}

	// Best-effort and asynchronous: never fails or blocks indexing (a dead or
	// slow PDS must not stall a login callback or firehose event, and must not
	// dead-letter the post/comment event that triggered this index).
	s.maybeBackfillProfile(ctx, user)

	return nil
}

// maybeBackfillProfile reconciles a missing profile for a freshly indexed user. A
// profile record fires exactly one firehose event (rkey "self" is written once); if
// that event was missed — e.g. relay throttling — nothing ever replays it, so the
// AppView must reconcile by reading the record directly from the user's own PDS.
// Only users with a completely empty profile are touched: for anyone else the
// firehose is the source of truth and a fetch could race a newer update.
//
// The emptiness check runs synchronously (the common no-op paths spawn nothing);
// when a fetch is actually needed, the fetch+store runs in a detached goroutine —
// decoupled from the caller's context via context.WithoutCancel with its own
// profileBackfillTimeout deadline — so a slow or dead PDS never blocks whoever
// asked for the index (the OAuth callback, signup, the Jetstream consumers) and
// the fetch is not killed when the triggering request context ends.
func (s *userService) maybeBackfillProfile(ctx context.Context, user *User) {
	if s.profileBackfillClient == nil || user == nil {
		return
	}
	if user.DisplayName != "" || user.Description != "" || user.AvatarCID != "" || user.BannerCID != "" {
		return // profile already indexed — firehose keeps it current
	}

	go s.backfillProfile(context.WithoutCancel(ctx), user.DID, user.PDSURL)
}

// backfillProfile is the detached best-effort fetch+store behind
// maybeBackfillProfile. Failures are logged only — for firehose-discovered users
// there is no automatic retry; run cmd/backfill-profiles to reconcile.
func (s *userService) backfillProfile(ctx context.Context, did, pdsURL string) {
	ctx, cancel := context.WithTimeout(ctx, profileBackfillTimeout)
	defer cancel()

	input, err := InitializeProfile(ctx, s.profileBackfillClient, s.userRepo, did, pdsURL, false)
	if err != nil {
		slog.Warn("profile backfill: failed to initialize profile (run cmd/backfill-profiles to reconcile)",
			slog.String("did", did),
			slog.String("pds_url", pdsURL),
			slog.String("error", err.Error()))
		return
	}
	if input == nil {
		return
	}

	slog.Info("profile backfill: hydrated profile from PDS",
		slog.String("did", did),
		slog.String("pds_url", pdsURL))
}

// GetProfile retrieves a user's profile with aggregated statistics as a
// signed-out viewer sees it: a restricted account reads as suspended. See
// GetProfileForViewer.
func (s *userService) GetProfile(ctx context.Context, did string) (*ProfileViewDetailed, error) {
	return s.GetProfileForViewer(ctx, did, "")
}

// GetProfileForViewer retrieves a user's full profile with aggregated
// statistics as viewerDID ("" when signed out) sees it.
// Returns a ProfileViewDetailed matching the social.coves.actor.defs#profileViewDetailed lexicon.
// Avatar and Banner CIDs are transformed to URLs using the user's PDS URL.
//
// While the account has an instance account ban in force, every other viewer
// gets the suspended profile (suspendedProfile) and the account itself gets
// its full profile plus the ban notice. A PDS-confirmed takendown or suspended
// account status reads the same way to others, with no notice to the account.
func (s *userService) GetProfileForViewer(ctx context.Context, did, viewerDID string) (*ProfileViewDetailed, error) {
	did = strings.TrimSpace(did)
	if did == "" {
		return nil, fmt.Errorf("DID is required")
	}

	// Get the user first
	user, err := s.userRepo.GetByDID(ctx, did)
	if err != nil {
		return nil, fmt.Errorf("failed to get user: %w", err)
	}

	// Get aggregated stats
	stats, err := s.userRepo.GetProfileStats(ctx, did)
	if err != nil {
		return nil, fmt.Errorf("failed to get profile stats: %w", err)
	}

	profile := &ProfileViewDetailed{
		DID:            user.DID,
		Handle:         user.Handle,
		CreatedAt:      user.CreatedAt,
		Stats:          stats,
		DisplayName:    user.DisplayName,
		Description:    user.Description,
		Origin:         user.Origin,
		OriginUsername: user.OriginUsername,
		OriginURL:      user.OriginURL,
		OriginSoftware: user.OriginSoftware,
		Aggregator:     user.Aggregator,
	}

	// Transform avatar/banner CIDs to URLs using image proxy config.
	// The 'avatar' preset is the full-size rendering used by the profile detail
	// view; feeds and comment threads use 'avatar_small'. Dimensions live in
	// internal/core/imageproxy's preset registry, not here — they have already
	// changed once since this comment was written.
	config := blobs.GetImageURLConfig()
	profile.Avatar = blobs.HydrateImageURL(config, user.PDSURL, user.DID, user.AvatarCID, "avatar")
	profile.Banner = blobs.HydrateImageURL(config, user.PDSURL, user.DID, user.BannerCID, "banner")

	ban, err := s.accountBanInForce(ctx, user.DID)
	if err != nil {
		return nil, err
	}
	statusRestricted, err := s.accountStatusRestricted(ctx, user.DID)
	if err != nil {
		return nil, err
	}
	if ban == nil && !statusRestricted {
		return profile, nil
	}
	if viewerDID == user.DID {
		// Only an admin ban carries a notice; a PDS takedown or suspension
		// has no reason to show and refuses no Coves write.
		if ban != nil {
			profile.BanNotice = &AccountBanNotice{Reason: ban.Reason, ExpiresAt: ban.ExpiresAt}
		}
		return profile, nil
	}
	return suspendedProfile(profile), nil
}

// UpdateProfile updates a user's profile fields (display name, description, avatar, banner).
// Nil values in the input mean "don't change this field" - only non-nil values are updated.
// Empty string values will clear the field in the database.
// Display name and description beyond the lexicon's grapheme or byte caps are
// truncated at a grapheme boundary.
// Returns the updated user with all fields populated.
// Returns ErrUserNotFound if the user does not exist.
func (s *userService) UpdateProfile(ctx context.Context, did string, input UpdateProfileInput) (*User, error) {
	did = strings.TrimSpace(did)
	if did == "" {
		return nil, fmt.Errorf("DID is required")
	}

	// Firehose records are untrusted: anything past the lexicon caps is cut to
	// fit rather than failing the users CHECK on every re-index.
	if input.DisplayName != nil {
		displayName := truncateGraphemes(*input.DisplayName, maxDisplayNameGraphemes, maxDisplayNameBytes)
		input.DisplayName = &displayName
	}
	if input.Description != nil {
		description := truncateGraphemes(*input.Description, maxDescriptionGraphemes, maxDescriptionBytes)
		input.Description = &description
	}

	proof, fresh := ProfileVerification(ctx)
	if !fresh {
		return s.userRepo.UpdateProfile(ctx, did, input)
	}
	before, ok := LookupSnapshot(ctx)
	if !ok || before.DID != did || proof.DID != did {
		return nil, ErrIdentityChanged
	}
	_, handle, err := s.normalizeHandleUpdate(did, proof.Handle)
	if err != nil {
		return nil, err
	}
	if before.Handle != "" {
		if err := s.purgeFormerHandle(ctx, before.Handle, handle); err != nil {
			return nil, err
		}
	}
	proof.Handle = handle
	updated, err := s.userRepo.UpdateProfile(WithProfileVerification(ctx, &proof), did, input)
	if err != nil {
		// Ordered delivery owns the fallback, including whether discovery
		// was in scope and whether to restart after a collision.
		if _, ordered := PendingProfile(ctx); ordered {
			return nil, err
		}
		return nil, s.recordConflict(ctx, did, proof.PDSURL, err)
	}
	s.syncRenamedSessions(ctx, before.Handle, updated)
	return updated, nil
}

func (s *userService) validateCreateRequest(req CreateUserRequest) error {
	if strings.TrimSpace(req.DID) == "" {
		return fmt.Errorf("DID is required")
	}

	if strings.TrimSpace(req.Handle) == "" {
		return fmt.Errorf("handle is required")
	}

	if strings.TrimSpace(req.PDSURL) == "" {
		return fmt.Errorf("PDS URL is required")
	}

	// DID format validation
	if !strings.HasPrefix(req.DID, "did:") {
		return fmt.Errorf("invalid DID format: must start with 'did:'")
	}

	// Validate handle format
	if err := validateHandle(req.Handle); err != nil {
		return err
	}

	return nil
}

func (s *userService) validateRegisterRequest(req RegisterAccountRequest) error {
	if strings.TrimSpace(req.Handle) == "" {
		return fmt.Errorf("handle is required")
	}

	if strings.TrimSpace(req.Email) == "" {
		return &InvalidEmailError{Email: req.Email}
	}

	// Basic email validation
	if !strings.Contains(req.Email, "@") || !strings.Contains(req.Email, ".") {
		return &InvalidEmailError{Email: req.Email}
	}

	// Password validation
	if strings.TrimSpace(req.Password) == "" {
		return &WeakPasswordError{Reason: "password is required"}
	}

	if len(req.Password) < minPasswordLength {
		return &WeakPasswordError{Reason: fmt.Sprintf("password must be at least %d characters", minPasswordLength)}
	}

	// Validate handle format
	if err := validateHandle(req.Handle); err != nil {
		return err
	}
	// Registration creates an actor on THIS instance, so it must not squat the
	// community namespace. Deliberately not applied to user indexing, which
	// ingests remote actors whose namespaces are not ours to police.
	if err := s.validateLocalHandleNamespace(req.Handle); err != nil {
		return err
	}

	return nil
}

// validateHandle validates handle per atProto spec: https://atproto.com/specs/handle
func validateHandle(handle string) error {
	// Normalize to lowercase (handles are case-insensitive)
	handle = strings.TrimSpace(strings.ToLower(handle))

	if handle == "" {
		return &InvalidHandleError{Handle: handle, Reason: "handle cannot be empty"}
	}

	// Check length
	if len(handle) > maxHandleLength {
		return &InvalidHandleError{Handle: handle, Reason: fmt.Sprintf("handle exceeds maximum length of %d characters", maxHandleLength)}
	}

	// Check regex pattern
	if !handleRegex.MatchString(handle) {
		return &InvalidHandleError{Handle: handle, Reason: "handle must be domain-like (e.g., user.bsky.social), with segments of alphanumeric/hyphens separated by dots"}
	}

	// Check for disallowed TLDs
	for tld := range disallowedTLDs {
		if strings.HasSuffix(handle, tld) {
			return &InvalidHandleError{Handle: handle, Reason: fmt.Sprintf("TLD %s is not allowed", tld)}
		}
	}

	return nil
}

// DeleteAccount removes a user and all associated data from the Coves AppView.
// This ONLY deletes AppView indexed data, NOT the user's atProto identity on their PDS.
// The user's identity remains intact for use with other atProto apps.
func (s *userService) DeleteAccount(ctx context.Context, did string) error {
	did = strings.TrimSpace(did)
	if did == "" {
		return &InvalidDIDError{DID: did, Reason: "DID is required"}
	}

	// Validate DID format
	if !strings.HasPrefix(did, "did:") {
		return &InvalidDIDError{DID: did, Reason: "must start with 'did:'"}
	}

	// Get user handle for audit log (before deletion)
	// We fetch the user first to include handle in the audit log
	user, err := s.userRepo.GetByDID(ctx, did)
	if err != nil {
		if !errors.Is(err, ErrUserNotFound) {
			return fmt.Errorf("failed to get user for deletion: %w", err)
		}
		lookup, err := s.CaptureIdentity(ctx, did)
		if err != nil {
			return err
		}
		before, ok := LookupSnapshot(lookup)
		if !ok || before.Version == 0 {
			return ErrUserNotFound
		}
		ctx = lookup
		user = &User{Handle: before.Handle}
	}

	// Perform the deletion
	if err := s.userRepo.Delete(ctx, did); err != nil {
		// Log failed deletion attempt
		slog.Error("account deletion failed",
			slog.String("did", did),
			slog.String("handle", user.Handle),
			slog.String("error", err.Error()),
		)
		return fmt.Errorf("failed to delete account: %w", err)
	}

	// Log successful deletion for audit trail
	// SECURITY: Only log DID and handle (non-sensitive identifiers), never tokens
	slog.Info("account deleted successfully",
		slog.String("did", did),
		slog.String("handle", user.Handle),
		slog.Time("deleted_at", time.Now().UTC()),
	)

	if s.erasureFollowUp != nil {
		s.erasureFollowUp.AfterErasure(ctx, did)
	}

	return nil
}

// DismissBlueskyProfileImport records that the user no longer wants the
// Bluesky profile import offered.
func (s *userService) DismissBlueskyProfileImport(ctx context.Context, did string) error {
	did = strings.TrimSpace(did)
	if did == "" {
		return &InvalidDIDError{DID: did, Reason: "DID is required"}
	}
	if !strings.HasPrefix(did, "did:") {
		return &InvalidDIDError{DID: did, Reason: "must start with 'did:'"}
	}
	if err := s.userRepo.SetBlueskyProfileImportDismissed(ctx, did); err != nil {
		return fmt.Errorf("dismissing Bluesky profile import: %w", err)
	}
	return nil
}

// GetBlueskyProfileImportDismissedAt returns when the user dismissed the
// Bluesky profile import.
func (s *userService) GetBlueskyProfileImportDismissedAt(ctx context.Context, did string) (*time.Time, error) {
	did = strings.TrimSpace(did)
	if did == "" {
		return nil, &InvalidDIDError{DID: did, Reason: "DID is required"}
	}
	if !strings.HasPrefix(did, "did:") {
		return nil, &InvalidDIDError{DID: did, Reason: "must start with 'did:'"}
	}
	dismissedAt, err := s.userRepo.GetBlueskyProfileImportDismissedAt(ctx, did)
	if err != nil {
		return nil, fmt.Errorf("reading Bluesky profile import dismissal: %w", err)
	}
	return dismissedAt, nil
}

// ShouldShowFirstSignIn reports whether the first-sign-in flow is shown: the
// user is eligible and has not completed or skipped it.
func (s *userService) ShouldShowFirstSignIn(ctx context.Context, did string) (bool, error) {
	did = strings.TrimSpace(did)
	if did == "" {
		return false, &InvalidDIDError{DID: did, Reason: "DID is required"}
	}
	if !strings.HasPrefix(did, "did:") {
		return false, &InvalidDIDError{DID: did, Reason: "must start with 'did:'"}
	}
	state, err := s.userRepo.GetFirstSignInState(ctx, did)
	if err != nil {
		return false, fmt.Errorf("reading first-sign-in state: %w", err)
	}
	return state.Eligible && state.CompletedAt == nil, nil
}

// CompleteFirstSignIn records that the user completed or skipped the
// first-sign-in flow, keeping an existing completion.
func (s *userService) CompleteFirstSignIn(ctx context.Context, did string) error {
	did = strings.TrimSpace(did)
	if did == "" {
		return &InvalidDIDError{DID: did, Reason: "DID is required"}
	}
	if !strings.HasPrefix(did, "did:") {
		return &InvalidDIDError{DID: did, Reason: "must start with 'did:'"}
	}
	if err := s.userRepo.SetFirstSignInCompleted(ctx, did); err != nil {
		return fmt.Errorf("completing first sign-in: %w", err)
	}
	return nil
}
