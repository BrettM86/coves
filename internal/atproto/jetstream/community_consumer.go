package jetstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"Coves/internal/atproto/identity"
	covesoauth "Coves/internal/atproto/oauth"
	"Coves/internal/atproto/pds"
	"Coves/internal/atproto/utils"
	"Coves/internal/core/communities"
	"Coves/internal/core/richtext"
	"Coves/internal/validation"

	lru "github.com/hashicorp/golang-lru/v2"
	"golang.org/x/net/publicsuffix"
	"golang.org/x/time/rate"
)

// codeCommunityNSFWWarningRemoved marks the log record written when a
// community profile update removes "nsfw" from its content warnings.
const codeCommunityNSFWWarningRemoved = "community_nsfw_warning_removed"

const (
	// wellKnownVerificationTimeout bounds the limiter wait and fetch together.
	// The HTTP client has the tighter per-fetch ceiling below.
	wellKnownVerificationTimeout = 15 * time.Second

	// wellKnownTimeout is the ceiling on one DID-document fetch. It is
	// re-applied over the shared SSRF client's own 15s; see newWellKnownClient.
	//
	// It ran at 10s until the consumer trust audit (docs/SECURITY_MODEL.md,
	// Firehose error classes) priced it: the host is named by the record, so a
	// wildcard-DNS host that accepts TCP and never answers costs the
	// communities lane the full timeout per distinct did:web, with no cache to
	// help until the fetch returns. A DID document is a static file behind a
	// well-known path; a host that cannot serve it in 5s is not one the AppView
	// should be waiting on, and a genuinely slow one gets the redrive.
	wellKnownTimeout = 5 * time.Second

	// wellKnownFailureTTL keeps repeated failures from turning into repeated
	// outbound requests. Cache hits are marked as deferred redrives and do not
	// consume attempts, so this TTL is independent of the configured redrive
	// interval. It remains short so a newly published DID document is noticed.
	wellKnownFailureTTL = time.Minute

	// wellKnownInFlightTTL is how long the pre-fetch negative marker stands if
	// the fetch never writes a result of its own (a panic, a cancelled context).
	// Just past the overall verification ceiling: long enough to cover both the
	// limiter queue and fetch, short enough that a lost marker does not shadow a
	// later valid document for the ordinary failure TTL.
	wellKnownInFlightTTL = wellKnownVerificationTimeout + time.Second

	// wellKnownMaxIdleConnsPerHost is the per-host pool depth this consumer has
	// always run with, kept because net/http's default is 2 and a federated
	// instance is verified repeatedly.
	wellKnownMaxIdleConnsPerHost = 10

	didVerificationInFlight didVerificationOutcome = iota
	didVerificationValid
	didVerificationUnresolved
	didVerificationPermanent
)

type didVerificationCacheKey struct {
	did          string
	handleDomain string
}

type didVerificationOutcome uint8

// cachedDIDDoc represents a cached verification result with expiration.
type cachedDIDDoc struct {
	expiresAt time.Time
	outcome   didVerificationOutcome
	reason    string
}

// CommunityEventConsumer consumes community-related events from Jetstream
type CommunityEventConsumer struct {
	repo             communities.Repository                            // Repository for community operations
	identityResolver identity.Resolver                                 // For resolving handles from DIDs
	httpClient       *http.Client                                      // Shared HTTP client with connection pooling
	didCache         *lru.Cache[didVerificationCacheKey, cachedDIDDoc] // Bounded LRU cache for .well-known verification results
	didCacheMu       sync.Mutex                                        // Makes cache check + in-flight marker insertion atomic
	wellKnownLimiter *rate.Limiter                                     // Rate limiter for .well-known fetches
	instanceDID      string                                            // DID of this Coves instance
	skipVerification bool                                              // Skip did:web verification (for dev mode)
	revGate          *RevGate                                          // Optional: cross-feed ordering guard for commit events (nil = ungated)
	roster           communities.RoleRepository                        // Optional: community role index (nil = role records not indexed)
	hostingRecords   communities.HostingRecordRepository               // Optional: hosting record index (nil = hosting records not indexed)

	// bridgeTrust decides which repos may assert an `origin` that differs from
	// their verified handle's domain (see admitCommunityOrigin). nil is
	// default-deny: only a handle-matching origin is kept.
	bridgeTrust *BridgeTrust

	// uncachedIdentityResolver answers the fresh resolution a profile carrying
	// originUrl or originSoftware needs (resolveFreshCommunityIdentity). nil
	// means those fields are never stored.
	uncachedIdentityResolver identity.UncachedResolver
	// identityRefreshFailures is this consumer's own debounce of DIDs whose
	// fresh resolution recently timed out.
	identityRefreshFailures *identityRefreshFailureDebounce
	// identityRefreshLock serializes identity refreshes of one DID. nil
	// refuses identity refreshes.
	identityRefreshLock IdentityRefreshLock

	// allowPrivateHosts disables the SSRF address guard on the .well-known
	// fetch. NEVER set in production: the domain this consumer dials comes off a
	// community record published by anyone on the federated network.
	allowPrivateHosts bool

	// transportOptions is the TEST SEAM, carried on the consumer so that the
	// client the guard tests exercise is the one this constructor builds.
	//
	// The alternative — a fixture that constructs the consumer and then assigns
	// newWellKnownClient(...) over its client — is what this field exists to
	// delete, and it is the SECOND time that mistake was made here. The comment
	// block above guardedConsumer in community_consumer_ssrf_test.go records the
	// first: a client injected through withWellKnownHTTPClient could not see a
	// mutation of newWellKnownClient, so the seam was moved onto that function —
	// and its one caller, applyWellKnownClient below, was left just as
	// uncovered, because the fixture went on to overwrite what the caller built.
	// c.allowPrivateHosts is read in exactly one place; threading the seam
	// through the constructor is what puts that place under test.
	//
	// It is UNEXPORTED, and so is the option that sets it: oauth.WithHostResolver
	// must not be reachable from any non-test package, which scripts/ssrf-audit.sh
	// enforces as a hard gate. See pds.bearerClientConfig.transportOptions, the
	// same field for the same reason.
	transportOptions []covesoauth.Option

	// flagNotifier delivers the community nsfw flag alerts a create or update
	// recorded, after that write committed. nil sends nothing.
	flagNotifier CommunityFlagNotifier
}

// CommunityFlagNotifier delivers a community's pending nsfw flag change
// alerts after its profile change has committed. It records failures itself
// and never fails the event.
type CommunityFlagNotifier interface {
	DeliverPending(ctx context.Context, communityDID string)
}

// WithCommunityFlagNotifier installs the notifier the consumer calls,
// synchronously, after every successful community create or update.
func WithCommunityFlagNotifier(n CommunityFlagNotifier) CommunityConsumerOption {
	return func(c *CommunityEventConsumer) { c.flagNotifier = n }
}

// notifyFlagChange hands a committed community write to the flag notifier.
func (c *CommunityEventConsumer) notifyFlagChange(ctx context.Context, communityDID string) {
	if c.flagNotifier != nil {
		c.flagNotifier.DeliverPending(ctx, communityDID)
	}
}

// CommunityConsumerOption configures optional CommunityEventConsumer behaviour.
type CommunityConsumerOption func(*CommunityEventConsumer)

// WithCommunityRevGate installs the per-record rev gate (see rev_gate.go) so
// profile, subscription, and block commits are applied in repo commit order even
// when the same repo is carried by multiple Jetstream feeds. Subscriptions and
// blocks are HARD-deleted, so the gate row is the only tombstone that can reject
// a stale cross-feed copy of the create arriving after the delete (which would
// otherwise silently re-subscribe/re-block the user).
func WithCommunityRevGate(gate *RevGate) CommunityConsumerOption {
	return func(c *CommunityEventConsumer) {
		c.revGate = gate
	}
}

// WithCommunityBridgeTrust installs the provenance gate that decides which
// community repos may self-assert an `origin` foreign to their handle's domain
// (a Tidepool-bridged community claiming lemmy.world). Without it, a foreign
// origin is dropped and the community is indexed without one — mirrors
// WithPostBridgeTrust.
func WithCommunityBridgeTrust(bt *BridgeTrust) CommunityConsumerOption {
	return func(c *CommunityEventConsumer) { c.bridgeTrust = bt }
}

// WithCommunityHostingRecords turns on indexing of social.coves.community.hosting
// records into store and the community creation gate that consults them.
func WithCommunityHostingRecords(store communities.HostingRecordRepository) CommunityConsumerOption {
	return func(c *CommunityEventConsumer) {
		c.hostingRecords = store
	}
}

// WithCommunityUncachedIdentityResolver sets the resolver that answers a fresh,
// uncached identity for profiles carrying origin display fields.
func WithCommunityUncachedIdentityResolver(resolver identity.UncachedResolver) CommunityConsumerOption {
	return func(c *CommunityEventConsumer) { c.uncachedIdentityResolver = resolver }
}

// WithCommunityIdentityRefreshFailureTTL sets how long a fresh profile
// resolution that hit identityResolveTimeout suppresses further fresh
// resolutions of the same DID. Pass IDENTITY_NEGATIVE_CACHE_TTL: config keeps
// it below REDRIVE_INTERVAL, so each redrive reaches the network. Defaults to
// identity.DefaultNegativeCacheTTL.
func WithCommunityIdentityRefreshFailureTTL(ttl time.Duration) CommunityConsumerOption {
	return func(c *CommunityEventConsumer) { c.identityRefreshFailures.ttl = ttl }
}

// WithPrivateHostsAllowed disables the SSRF address guard on the .well-known
// DID-document fetch.
//
// THE NAME IS THE CONTRACT: production must not call this. cmd/server derives
// the value from config once (the IS_DEV_ENV gate); tests that serve a DID
// document from httptest pass it because loopback is exactly what the guard
// refuses.
func WithPrivateHostsAllowed() CommunityConsumerOption { // coves:allow-ssrf-hatch: this IS the hatch itself; the name is the contract
	return func(c *CommunityEventConsumer) { c.allowPrivateHosts = true }
}

// withTransportOptions passes oauth transport options through to the client
// applyWellKnownClient builds, and is UNEXPORTED so production cannot reach it.
//
// It is not a second hatch: whatever a resolver seam answers is classified by
// the same pass a real DNS answer goes through, and the dial still goes only to
// addresses that survived it. See CommunityEventConsumer.transportOptions, and
// pds/factory.go's withTransportOptions, which is the shape this copies.
//
// Unlike withWellKnownHTTPClient, this does NOT replace the consumer's client —
// it configures the one the constructor builds, which is the whole difference
// between a test that exercises this consumer's wiring and one that exercises a
// client the test assembled itself.
func withTransportOptions(opts ...covesoauth.Option) CommunityConsumerOption {
	return func(c *CommunityEventConsumer) { c.transportOptions = append(c.transportOptions, opts...) }
}

// withWellKnownHTTPClient replaces the client used for the .well-known fetch,
// and is UNEXPORTED because replacing is all it can do.
//
// IT EXISTS FOR TESTS, and it is the narrowest seam that makes the two
// mechanisms separable. The guard classifies ADDRESSES, so proving it requires a
// hostname that passes validation and answers with a private address — and
// there is no hermetic way to make a name resolve to a chosen address without
// oauth.WithHostResolver, which must not appear in production code. Injecting a
// client the test built with that resolver keeps the seam on the test side.
//
// A caller must still inject a guarded client, or the test proves nothing.
// Keeping this option unexported (like pds/factory.go's withTransportOptions)
// prevents callers outside this package from bypassing the SSRF guard.
//
// TestNoExportedSeamCanReplaceTheGuardedClient pins the property in general —
// nothing exported from this package takes an *http.Client — so the next seam
// somebody adds is covered too.
func withWellKnownHTTPClient(client *http.Client) CommunityConsumerOption {
	return func(c *CommunityEventConsumer) {
		if client == nil {
			return
		}
		c.httpClient = client
	}
}

// PrivateHostOptions returns the options a caller holding an allow-private
// boolean should pass to NewCommunityEventConsumer: the hatch when it is set,
// and NOTHING when it is not.
//
// It mirrors oauth.PrivateAddressOptions, imageproxy.PrivateHostOptions and
// unfurl.PrivateHostOptions, and it is a function rather than an `if` in
// cmd/server/wiring.go for the reason documented there: `.env.ci:140` sets
// IS_DEV_ENV=true, so `make ci` takes the PERMISSIVE branch at every call site
// holding such a boolean. A unit test against this function is the only place in
// the repository where the branch production actually runs is ever evaluated. Do
// not inline it back.
//
// FALSE RETURNS ZERO OPTIONS, AND THAT IS THE CONTRACT — not "options that are
// safe", but none, so that what production gets is exactly the constructor's own
// defaults.
func PrivateHostOptions(allowPrivate bool) []CommunityConsumerOption {
	if !allowPrivate {
		return nil
	}
	return []CommunityConsumerOption{WithPrivateHostsAllowed()} // coves:allow-ssrf-hatch: the gate helper allow-branch; its false branch returns nothing
}

// newWellKnownClient builds the client the DID-document fetch goes through.
//
// The SSRF-safe transport of internal/atproto/oauth resolves the host, refuses
// private, loopback and link-local addresses, and then dials only the address it
// vetted — closing the check-then-dial window a naive guard leaves open. The
// domain it is pointed at comes off a community record published by anyone
// federated with this instance, and the fetch runs from inside the AppView's own
// network, next to its Postgres, its PDS and, in production, a metadata endpoint
// that hands credentials to anything that can reach it.
//
// IT IS HALF OF A TWO-MECHANISM DEFENCE and does not subsume the other half. A
// safe dialler has an opinion about addresses and none about paths, so
// `internal-admin/v1/secrets?x=y#` walks straight past it: that names no private
// address, it names whatever `internal-admin` resolves to, and the trailing `#`
// turns the `.well-known/did.json` suffix into a fragment that is never sent.
// validation.NormalizeDomain, called in verifyDIDDocument BEFORE the URL is
// built, is what closes that. Neither mechanism is redundant with the other.
//
// EVERY SETTING THIS CONSUMER ALREADY HAD IS RE-APPLIED. The shared transport
// carries MaxIdleConns 100 and IdleConnTimeout 90s of its own; the per-host pool
// depth and the 5s ceiling are the two it does not, and both are restored here
// — a firehose path silently re-timed from 10s to the shared client's 15s would
// be a second change wearing an SSRF fix's clothes, the way
// blobs.NewBlobService, imageproxy.NewPDSFetcher and unfurl.NewService all say.
//
// # THE opts PARAMETER IS THE TEST SEAM, AND IT IS WHY THE GUARD IS PROVABLE
//
// It mirrors internal/api/handlers/aggregator's registerHTTPClient exactly, and
// it exists because of a hole a mutation found: with no seam here, the only way
// to test the guard was for a test to build its OWN oauth client with
// WithHostResolver and inject it. That proves internal/atproto/oauth works,
// which the transport tests already prove, and says nothing about this consumer —
// flipping the boolean below to a constant `true` failed no test at all,
// because every input the other tests use is eaten by validation.NormalizeDomain
// one branch earlier and never reaches a transport.
//
// Passing the resolver through HERE means the client under test is the one this
// function builds, from the same allowPrivateHosts boolean production passes. So
// disabling the guard on this line now fails
// TestVerifyDIDDocument_RefusesAValidationPassingHostThatResolvesPrivate.
//
// IT CANNOT OPEN THE GUARD. WithPrivateAddressesAllowed is the only thing that
// does, it is one-way, and it is named at a call site or nowhere; an option
// passed here is classified by the same pass a real DNS answer goes through.
// The seam chooses what gets classified, never whether classification happens.
//
// Production passes nothing.
func newWellKnownClient(allowPrivateHosts bool, opts ...covesoauth.Option) *http.Client {
	client := covesoauth.NewSSRFSafeHTTPClient(append(
		covesoauth.PrivateAddressOptions(allowPrivateHosts),
		append([]covesoauth.Option{
			covesoauth.WithMaxIdleConnsPerHost(wellKnownMaxIdleConnsPerHost),
		}, opts...)...,
	)...)
	client.Timeout = wellKnownTimeout
	return client
}

// NewCommunityEventConsumer creates a new Jetstream consumer for community events
// instanceDID: The DID of this Coves instance (for hostedBy verification)
// skipVerification: Skip did:web verification (for dev mode)
// identityResolver: Optional resolver for resolving handles from DIDs (can be nil for tests)
func NewCommunityEventConsumer(repo communities.Repository, instanceDID string, skipVerification bool, identityResolver identity.Resolver,
	opts ...CommunityConsumerOption,
) *CommunityEventConsumer {
	// Create bounded LRU cache for DID document verification results
	// Max 1000 entries to prevent unbounded memory growth (PR review feedback)
	// Each entry ~100 bytes → max ~100KB memory overhead
	cache, err := lru.New[didVerificationCacheKey, cachedDIDDoc](1000)
	if err != nil {
		// This should never happen with a valid size, but handle gracefully
		log.Printf("WARNING: Failed to create DID cache (size=1000), verification will be slower: %v", err)
		// Create minimal cache to avoid nil pointer
		cache, fallbackErr := lru.New[didVerificationCacheKey, cachedDIDDoc](1)
		if fallbackErr != nil {
			// Both attempts failed - this indicates a serious issue with the LRU library
			log.Printf("CRITICAL: Failed to create fallback DID cache (size=1): %v", fallbackErr)
			panic(fmt.Sprintf("cannot create LRU cache: primary error=%v, fallback error=%v", err, fallbackErr))
		}
		fallback := &CommunityEventConsumer{
			repo:             repo,
			identityResolver: identityResolver,
			instanceDID:      instanceDID,
			skipVerification: skipVerification,
			didCache:         cache,
			wellKnownLimiter: rate.NewLimiter(10, 20),

			identityRefreshFailures: newIdentityRefreshFailureDebounce(identity.DefaultNegativeCacheTTL),
		}
		for _, opt := range opts {
			opt(fallback)
		}
		applyWellKnownClient(fallback)
		return fallback
	}

	consumer := &CommunityEventConsumer{
		repo:             repo,
		identityResolver: identityResolver, // Optional - can be nil for tests
		instanceDID:      instanceDID,
		skipVerification: skipVerification,
		// Bounded LRU cache for .well-known verification results (max 1000 entries)
		// Automatically evicts least-recently-used entries when full
		didCache: cache,
		// Rate limiter: 10 requests per second, burst of 20
		// Prevents DoS via excessive .well-known fetches
		wellKnownLimiter: rate.NewLimiter(10, 20),

		identityRefreshFailures: newIdentityRefreshFailureDebounce(identity.DefaultNegativeCacheTTL),
	}
	for _, opt := range opts {
		opt(consumer)
	}
	applyWellKnownClient(consumer)
	return consumer
}

// applyWellKnownClient gives a consumer its guarded .well-known client, AFTER
// the options have run.
//
// The ordering is the whole of it, in both directions. The hatch is an option,
// so building the client before the loop would read allowPrivateHosts before
// anything could set it and hand every developer a client that refuses their own
// machine. And withWellKnownHTTPClient is also an option, so overwriting
// unconditionally after the loop would throw away the client a test injected —
// which would make every ordering assertion in community_consumer_ssrf_test.go
// pass against a consumer quietly using a client the test cannot see.
//
// Hence the nil check: an injected client wins, and a consumer that was given
// none gets the guarded one.
//
// The transport options are threaded for a third reason, and it is what makes
// this function's own argument observable: the guard tests build a consumer
// through the constructor and pass the resolver seam as an option, so THIS line
// is the one that carries their seam. Replacing c.allowPrivateHosts with a
// constant here now fails them.
func applyWellKnownClient(c *CommunityEventConsumer) {
	if c.httpClient != nil {
		return
	}
	c.httpClient = newWellKnownClient(c.allowPrivateHosts, c.transportOptions...)
}

// RevGated reports whether this consumer applies the per-record rev gate (true when a
// gate was injected via WithCommunityRevGate). main.go checks this at boot to refuse
// multi-feed operation with an ungated consumer.
func (c *CommunityEventConsumer) RevGated() bool { return c.revGate != nil }

// HandleEvent processes a Jetstream event for community records
// This is called by the main Jetstream consumer when it receives commit events
func (c *CommunityEventConsumer) HandleEvent(ctx context.Context, event *JetstreamEvent) error {
	if event.Kind == "identity" {
		return c.handleIdentityEvent(ctx, event)
	}
	// Other non-commit kinds carry nothing for community records.
	if event.Kind != "commit" || event.Commit == nil {
		return nil
	}

	commit := event.Commit

	// Route to appropriate handler based on collection
	// IMPORTANT: Collection names refer to RECORD TYPES in repositories, not XRPC procedures
	// - social.coves.community.profile: Community profile records (in community's own repo)
	// - social.coves.community.subscription: Subscription records (in user's repo)
	// - social.coves.community.block: Block records (in user's repo)
	//
	// XRPC procedures (social.coves.community.subscribe/unsubscribe) are just HTTP endpoints
	// that CREATE or DELETE records in these collections
	// All three collections run under the rev gate (check→write→advance, see
	// rev_gate.go): events apply in repo commit order even when the same repo
	// is carried by multiple Jetstream feeds. Subscriptions and blocks are
	// HARD-deleted, so the gate row is the tombstone that rejects a stale
	// cross-feed copy of the create arriving after the delete — without it,
	// an unsubscribed user would be silently re-subscribed hours later.
	switch commit.Collection {
	case "social.coves.community.profile":
		return applyGated(ctx, c.revGate, ConsumerCommunities, event.Did, commit, func() error {
			return c.handleCommunityProfile(ctx, event.Did, commit)
		})
	case "social.coves.community.subscription":
		// Handle both create (subscribe) and delete (unsubscribe) operations
		return applyGated(ctx, c.revGate, ConsumerCommunities, event.Did, commit, func() error {
			return c.handleSubscription(ctx, event.Did, commit)
		})
	case "social.coves.community.block":
		// Handle both create (block) and delete (unblock) operations
		return applyGated(ctx, c.revGate, ConsumerCommunities, event.Did, commit, func() error {
			return c.handleBlock(ctx, event.Did, commit)
		})
	case communities.RoleCollection:
		return c.handleCommunityRoleEvent(ctx, event.Did, commit)
	case communities.HostingCollection:
		if c.hostingRecords == nil {
			return nil
		}
		// Hosting records are hard-deleted, so the gate row is the tombstone
		// that rejects a stale cross-feed create arriving after the delete.
		return applyGated(ctx, c.revGate, ConsumerCommunities, event.Did, commit, func() error {
			return c.handleHostingRecord(ctx, event.Did, commit)
		})
	case communities.BridgedStatsCollection:
		// The record is a singleton; any other key is dropped before it can
		// claim a rev-gate row.
		if commit.RKey != "self" {
			log.Printf("Ignoring %s at rkey %q from %s: only rkey self is indexed",
				commit.Collection, commit.RKey, event.Did)
			return nil
		}
		return applyGated(ctx, c.revGate, ConsumerCommunities, event.Did, commit, func() error {
			return c.handleBridgedStats(ctx, event.Did, commit)
		})
	default:
		// Not a community-related collection
		return nil
	}
}

// handleIdentityEvent refreshes the stored handle of an indexed community from
// a fresh, verified resolution of its DID. The event's own handle is never
// trusted, and an event for a DID this instance does not index is acknowledged
// without resolving anything.
func (c *CommunityEventConsumer) handleIdentityEvent(ctx context.Context, event *JetstreamEvent) error {
	if event.Identity == nil {
		return fmt.Errorf("%w: identity event missing identity data", ErrPermanentEvent)
	}
	did := event.Identity.Did
	if did == "" {
		return fmt.Errorf("%w: identity event missing did", ErrPermanentEvent)
	}

	// Only filters unknown DIDs. The stored row is read again inside the
	// refresh lock, since another refresh may change it meanwhile.
	if _, err := c.repo.GetByDID(ctx, did); err != nil {
		if errors.Is(err, communities.ErrCommunityNotFound) {
			return nil
		}
		return fmt.Errorf("failed to check if community exists: %w", err)
	}

	refresh, err := c.RefreshCommunityHandle(ctx, did)
	if err != nil {
		return err
	}
	if !refresh.Changed {
		log.Printf("Community handle unchanged for %s (%s)", refresh.VerifiedHandle, did)
		return nil
	}
	log.Printf("Community handle changed: %s → %s (DID: %s)", refresh.StoredHandle, refresh.VerifiedHandle, did)
	return nil
}

// RefreshCommunityHandle runs the locked handle refresh an identity event runs
// for an indexed community: RefreshIdentityHandle with the stored row re-read
// inside the lock, and a changed handle written only after ValidateHandle and
// the hostedBy verification against the stored hosted_by_did pass. The error
// chain keeps its cause: ErrIdentityResolveFailed,
// identity.ErrHandleUnverified, identity.ErrIdentitySubjectMismatch,
// ErrVerifiedHandleInvalid, ErrHostedByMismatch, ErrHostedByVerificationPending,
// communities.ErrHandleTaken or
// ErrIdentityRefreshBusy, each under the connector class the identity-event
// path uses.
func (c *CommunityEventConsumer) RefreshCommunityHandle(ctx context.Context, did string) (IdentityHandleRefresh, error) {
	var refresh IdentityHandleRefresh
	var hostedByDID string
	verifiedHandle, changed, err := RefreshIdentityHandle(ctx, did, c.identityRefreshLock,
		c.identityResolver, c.uncachedIdentityResolver, c.identityRefreshFailures,
		func(ctx context.Context) (string, error) {
			community, readErr := c.repo.GetByDID(ctx, did)
			if readErr != nil {
				return "", fmt.Errorf("failed to read stored community: %w", readErr)
			}
			refresh.StoredHandle = community.Handle
			hostedByDID = community.HostedByDID
			return community.Handle, nil
		},
		func(ctx context.Context, handle string) error {
			if validateErr := communities.ValidateHandle(handle); validateErr != nil {
				return markRefreshError(
					fmt.Errorf("%w: verified handle %q breaks community handle rules: %w", ErrPermanentEvent, handle, validateErr),
					ErrVerifiedHandleInvalid)
			}
			if verifyErr := c.verifyHostedByClaim(ctx, handle, hostedByDID); verifyErr != nil {
				if errors.Is(verifyErr, ErrPermanentEvent) {
					return markRefreshError(verifyErr, ErrHostedByMismatch)
				}
				return verifyErr
			}
			if updateErr := c.repo.UpdateHandle(ctx, did, handle); updateErr != nil {
				if errors.Is(updateErr, communities.ErrHandleTaken) {
					return fmt.Errorf("%w: failed to update handle: %w", ErrUnresolvedReference, updateErr)
				}
				return fmt.Errorf("failed to update handle: %w", updateErr)
			}
			return nil
		})
	refresh.VerifiedHandle = verifiedHandle
	refresh.Changed = changed
	return refresh, err
}

// handleCommunityProfile processes community profile create/update/delete events
func (c *CommunityEventConsumer) handleCommunityProfile(ctx context.Context, did string, commit *CommitEvent) error {
	switch commit.Operation {
	case "create":
		return c.createCommunity(ctx, did, commit)
	case "update":
		return c.updateCommunity(ctx, did, commit)
	case "delete":
		return c.deleteCommunity(ctx, did)
	default:
		log.Printf("Unknown operation for community profile: %s", commit.Operation)
		return nil
	}
}

// resolveVerifiedHandle asks the directory about did and returns the identity it
// answered with, together with the handle identity.VerifiedHandle established
// for that DID.
//
// # ONE COPY, BECAUSE THE TWO ALREADY DRIFTED
//
// createCommunity and updateCommunity ran near-identical resolution blocks that
// had come to disagree about the same resolver: one nil-checked the identity and
// the other dereferenced it, and neither asked whether the answer described the
// DID that signed the commit. Every fix then had to be made twice, and was not.
// The paths differ in what they DO about a failure, which is a decision for
// them; how the question is asked and answered is not.
//
// # THE THREE OUTCOMES, AND WHY THEY ARE DISTINGUISHABLE
//
//   - The directory could not be reached. On create this is an unresolved
//     reference: it may answer next time, but the emitting repo must not buy
//     in-line retries on the serial lane.
//   - identity.ErrHandleUnverified: the lookup succeeded but established no
//     handle (empty, or the reserved handle.invalid placeholder that resolution
//     reports as a SUCCESS), or returned no identity at all. This is likewise an
//     unresolved reference on create.
//   - identity.ErrIdentitySubjectMismatch: the answer is about somebody else.
//     Wrapped in ErrPermanentEvent here rather than at the call sites, because
//     it is permanent for the same reason on both — a contradiction reproduces
//     on every redrive, and classifying it transient parks the event in a retry
//     queue that can never drain. Production wraps the directory in a Postgres
//     cache, so a stale or mis-keyed row handing back a well-formed identity for
//     the wrong subject is the realistic way this arrives.
//
// The callers handle the first two differently by operation: on create there is
// no handle to index under, so the bounded unresolved-redrive budget preserves
// recovery without in-line retries; on update a verified handle is already
// stored from the create that made the row, so a directory that cannot answer
// right now says nothing about that community and the edit proceeds.
//
// The identity is returned even alongside an error, so a caller that tolerates
// the failure can still hand what came back to admitRecordOrigin — which applies
// the same predicate itself and default-denies. It is nil after a directory
// error, and callers must not dereference it without checking err.
func (c *CommunityEventConsumer) resolveVerifiedHandle(ctx context.Context, did string) (*identity.Identity, string, error) {
	// NO FALLBACK - if PLC is down, we fail and backfill later
	// This prevents storing incorrect handles in federated scenarios
	resolveCtx, cancel := context.WithTimeout(ctx, identityResolveTimeout)
	defer cancel()
	resolved, err := c.identityResolver.Resolve(resolveCtx, did)
	if err != nil {
		// A MALFORMED IDENTIFIER can never succeed on redrive, so it is the one
		// resolver failure that is permanent. identity.ErrInvalidIdentifier means
		// syntax.ParseAtIdentifier refused the string before any network call was
		// made, and the string is this event's own repo DID — fixed for the life
		// of the event. Every in-line retry and every redrive re-asks a question
		// already answered, and a repo emitting malformed DIDs decides how many
		// times we ask.
		//
		// Every OTHER resolver failure is unresolved. The emitting repo decides
		// how often this path fires, so a plain transient error would grant it
		// in-line retries on the serial lane. The unresolved budget denies those
		// retries while retaining UnresolvedRedriveAttempts chances for a genuine
		// PLC outage to converge.
		var invalidIdentifier *identity.ErrInvalidIdentifier
		if errors.As(err, &invalidIdentifier) {
			return nil, "", fmt.Errorf("%w: resolving community %s: %w (the identifier is malformed, so no "+
				"redrive can turn this into a success)", ErrPermanentEvent, did, err)
		}
		return nil, "", fmt.Errorf("%w: failed to resolve handle from PLC for %s: %w (no fallback - will retry during backfill)",
			ErrUnresolvedReference, did, err)
	}

	verifiedHandle, err := identity.VerifiedHandle(resolved, did)
	if err != nil {
		if errors.Is(err, identity.ErrIdentitySubjectMismatch) {
			return resolved, "", fmt.Errorf("%w: resolving the handle of community %s: %w (the directory described %q instead, "+
				"and its handle must not be indexed under this DID)",
				ErrPermanentEvent, did, err, resolved.DID)
		}
		return resolved, "", fmt.Errorf("%w: resolving the handle of community %s: %w — an empty handle or the reserved %q "+
			"placeholder must never be stored in a unique column (retryable — the directory may verify it later)",
			ErrUnresolvedReference, did, err, identity.InvalidHandle)
	}

	return resolved, verifiedHandle, nil
}

// resolveVerifiedHandleForUpdate is resolveVerifiedHandle with the update path's
// classification applied: a failure that can NEVER succeed on redrive is
// returned to be rejected, and everything else is logged and swallowed.
//
// The line is drawn at "can this ever succeed", not at any particular sentinel.
// It used to test for a subject mismatch specifically, which was right only for
// as long as a mismatch was the sole permanent failure the shared helper could
// produce — the moment it also began classifying identity.ErrInvalidIdentifier
// as permanent, that error fell into the tolerate-everything arm. The
// consequence is worse than mis-logging it: swallowing means the event is ACKED,
// so it is neither redriven nor dead-lettered, it simply disappears, having
// already written a row against an identity nothing established. Testing for
// ErrPermanentEvent itself keeps the two in step however many permanent kinds
// the helper grows.
//
// Both directions matter and each can be broken by over-correcting the other.
// Propagating every error would turn one PLC outage into a dead-letter storm
// across every community being edited, which is precisely what the tolerant arm
// exists to prevent.
//
// A NON-EMPTY handle means "verified, and safe to believe". That is the signal
// the caller gates the pds_url write on, and the reason a tolerated failure
// returns "" rather than whatever unverified string came back: an identity
// nothing confirmed must not be able to look like one that was.
//
// The identity itself is still returned on a tolerated failure, so the caller can
// hand it to admitRecordOrigin — which runs the same predicate and default-denies
// the origin on it — instead of leaving that function to resolve all over again.
//
// A nil resolver is the test and dev construction: there is nothing to ask, so
// this establishes nothing and the stored row is the whole provenance.
func (c *CommunityEventConsumer) resolveVerifiedHandleForUpdate(ctx context.Context, did string) (*identity.Identity, string, error) {
	if c.identityResolver == nil {
		return nil, "", nil
	}

	resolved, verifiedHandle, err := c.resolveVerifiedHandle(ctx, did)
	switch {
	case err == nil:
		return resolved, verifiedHandle, nil
	case errors.Is(err, ErrPermanentEvent):
		// Already classified by the shared helper — a subject mismatch, a
		// malformed identifier, or whatever it comes to classify next.
		return nil, "", err
	default:
		log.Printf("WARNING: could not refresh the identity of community %s (%v); applying the profile edit "+
			"against its stored handle and PDS host", did, err)
		return resolved, "", nil
	}
}

// profileCarriesOriginDisplay reports whether a profile record asserts
// originUrl or originSoftware. Either key, whatever its value, switches the
// event to the fresh resolution path.
func profileCarriesOriginDisplay(record map[string]interface{}) bool {
	_, hasURL := record["originUrl"]
	_, hasSoftware := record["originSoftware"]
	return hasURL || hasSoftware
}

// originDisplayVerdict is why a profile's originUrl and originSoftware were or
// were not stored. It is logged by name; the record's values never are.
type originDisplayVerdict int

const (
	// originDisplayAbsent: the record carries neither field.
	originDisplayAbsent originDisplayVerdict = iota
	// originDisplayAdmitted: a fresh, verified identity on a trusted bridge PDS
	// with its handle under that PDS host's registrable domain. admitOriginDisplay
	// keeps it only when the record's origin was admitted too.
	originDisplayAdmitted
	// originDisplayNoUncachedResolver: no fresh resolution is available.
	originDisplayNoUncachedResolver
	// originDisplayUntrustedDocument: the fresh DID document names a PDS outside
	// bridge trust or declares a handle outside its PDS host's registrable
	// domain. No handle lookup is made for the fields.
	originDisplayUntrustedDocument
	// originDisplayUntrustedResolution: the verified answer names a PDS outside
	// bridge trust.
	originDisplayUntrustedResolution
	// originDisplayHandleOutsideBridgeDomain: the verified handle is outside the
	// bridge PDS host's registrable domain.
	originDisplayHandleOutsideBridgeDomain
	// originDisplayOriginNotAdmitted: the identity admits the fields but the
	// record has no admitted origin.
	originDisplayOriginNotAdmitted
	// originDisplayValueRejected: admitted, but a value failed sanitizing (a
	// non-https or off-origin URL, or software outside 1-64 bytes).
	originDisplayValueRejected
)

func (v originDisplayVerdict) String() string {
	switch v {
	case originDisplayAbsent:
		return "absent"
	case originDisplayAdmitted:
		return "admitted"
	case originDisplayNoUncachedResolver:
		return "no-uncached-resolver"
	case originDisplayUntrustedDocument:
		return "untrusted-document"
	case originDisplayUntrustedResolution:
		return "untrusted-resolution"
	case originDisplayHandleOutsideBridgeDomain:
		return "handle-outside-bridge-domain"
	case originDisplayOriginNotAdmitted:
		return "origin-not-admitted"
	case originDisplayValueRejected:
		return "value-rejected"
	default:
		return fmt.Sprintf("originDisplayVerdict(%d)", int(v))
	}
}

// freshCommunityIdentity is what resolveFreshCommunityIdentity established.
type freshCommunityIdentity struct {
	// resolved and verifiedHandle are set only when the document admitted the
	// lookup and Resolve verified the handle. With originDisplayUntrustedDocument
	// they are empty: no handle lookup was made.
	resolved       *identity.Identity
	verifiedHandle string
	verdict        originDisplayVerdict
}

// resolveFreshCommunityIdentity is resolveVerifiedHandle for a profile that
// carries originUrl or originSoftware. It never consults the caching resolver:
// an identity_cache row can name a trusted bridge PDS long after the repo
// moved, and these fields are admitted only on a fresh answer.
//
// It follows the user consumer's resolveFreshUserProfileIdentity order
// (debounce, DID document, trust and domain checks, uncached Resolve,
// verification). A document that fails the trust or domain check is settled
// before any handle I/O: it returns originDisplayUntrustedDocument with no
// resolved identity and no error, so a repo cannot make the serial community
// lane wait on a handle domain it controls for fields that could never be
// admitted. The caller then indexes the rest of the record as it would a record
// without the fields. A subject mismatch in the document or the Resolve answer
// is ErrPermanentEvent, as it is on the caching path.
//
// Once the document admits the lookup, any failure to verify the handle is
// ErrUnresolvedReference, so the event is redriven rather than applied without
// the fields. A timeout of the identityResolveTimeout deadline (not the caller's
// context) is recorded in the consumer's debounce; while it is recent the lookup
// is deferred without touching the network.
func (c *CommunityEventConsumer) resolveFreshCommunityIdentity(ctx context.Context, did string) (freshCommunityIdentity, error) {
	if c.identityRefreshFailures.recentlyFailed(did) {
		return freshCommunityIdentity{}, deferRedrive(fmt.Errorf("%w: community identity resolution for %s debounced after a recent resolution timeout",
			ErrUnresolvedReference, did))
	}
	resolveCtx, cancel := context.WithTimeout(ctx, identityResolveTimeout)
	defer cancel()
	recordIfTimedOut := func() {
		if ctx.Err() == nil && errors.Is(resolveCtx.Err(), context.DeadlineExceeded) {
			c.identityRefreshFailures.recordFailure(did)
		}
	}

	declared, err := c.uncachedIdentityResolver.ResolveDeclaredIdentity(resolveCtx, did)
	if err != nil {
		recordIfTimedOut()
		return freshCommunityIdentity{}, classifyFreshProfileResolveError(did, "read community identity document", err)
	}
	if declared == nil {
		return freshCommunityIdentity{}, fmt.Errorf("%w: read community identity document %s: no document", ErrUnresolvedReference, did)
	}
	if declared.DID != did {
		return freshCommunityIdentity{}, fmt.Errorf("%w: community identity document for %s describes %q instead",
			ErrPermanentEvent, did, declared.DID)
	}
	var fresh freshCommunityIdentity
	if !c.bridgeTrust.TrustsPDS(declared.PDSURL) ||
		!handleUnderPDSRegistrableDomain(declared.DeclaredHandle, declared.PDSURL) {
		fresh.verdict = originDisplayUntrustedDocument
		return fresh, nil
	}

	resolved, err := c.uncachedIdentityResolver.Resolve(resolveCtx, did)
	// Recorded before any outcome: indigo reports a handle domain that hung past
	// the deadline as handle.invalid with a nil error.
	recordIfTimedOut()
	if err != nil {
		return freshCommunityIdentity{}, classifyFreshProfileResolveError(did, "resolve community identity", err)
	}
	verifiedHandle, err := identity.VerifiedHandle(resolved, did)
	if errors.Is(err, identity.ErrIdentitySubjectMismatch) {
		return freshCommunityIdentity{}, fmt.Errorf("%w: resolving community %s: %w (the directory described %q instead)",
			ErrPermanentEvent, did, err, resolved.DID)
	}
	if err != nil {
		return freshCommunityIdentity{}, fmt.Errorf("%w: resolving the handle of community %s: %w", ErrUnresolvedReference, did, err)
	}
	c.identityRefreshFailures.clear(did)

	fresh.resolved, fresh.verifiedHandle = resolved, verifiedHandle
	switch {
	case !c.bridgeTrust.TrustsPDS(resolved.PDSURL):
		fresh.verdict = originDisplayUntrustedResolution
	case !handleUnderPDSRegistrableDomain(verifiedHandle, resolved.PDSURL):
		fresh.verdict = originDisplayHandleOutsideBridgeDomain
	default:
		fresh.verdict = originDisplayAdmitted
	}
	return fresh, nil
}

// admitOriginDisplay returns the originUrl and originSoftware to store, and the
// final verdict. Both are empty unless verdict is originDisplayAdmitted and an
// origin was admitted. The record's values are display data and are never
// logged.
func admitOriginDisplay(record map[string]interface{}, admittedOrigin string, verdict originDisplayVerdict) (originURL, originSoftware string, outcome originDisplayVerdict) {
	if verdict == originDisplayAdmitted && admittedOrigin == "" {
		verdict = originDisplayOriginNotAdmitted
	}
	if verdict != originDisplayAdmitted {
		return "", "", verdict
	}
	rawURL, _ := record["originUrl"].(string)
	rawSoftware, _ := record["originSoftware"].(string)
	originURL, originSoftware = sanitizeOriginURL(rawURL, admittedOrigin), sanitizeOriginSoftware(rawSoftware)
	_, assertedURL := record["originUrl"]
	_, assertedSoftware := record["originSoftware"]
	if (assertedURL && originURL == "") || (assertedSoftware && originSoftware == "") {
		verdict = originDisplayValueRejected
	}
	return originURL, originSoftware, verdict
}

// logOriginDisplayLoss logs one line when the record asserted a display field
// that is not stored, or a stored one is cleared. Only the DID and the reason
// code are logged, never the values.
func logOriginDisplayLoss(did string, record map[string]interface{}, outcome originDisplayVerdict, storedURL, storedSoftware, keptURL, keptSoftware string) {
	_, assertedURL := record["originUrl"]
	_, assertedSoftware := record["originSoftware"]
	droppedAsserted := (assertedURL && keptURL == "") || (assertedSoftware && keptSoftware == "")
	clearedStored := (storedURL != "" && keptURL == "") || (storedSoftware != "" && keptSoftware == "")
	if !droppedAsserted && !clearedStored {
		return
	}
	if outcome == originDisplayAdmitted {
		// Admitted with nothing rejected: a stored value was cleared because the
		// record omitted that field.
		outcome = originDisplayAbsent
	}
	log.Printf("Community %s: originUrl/originSoftware not stored or cleared (reason=%s)", did, outcome)
}

// originDisplayVerdictWithoutFreshResolution is the verdict for a record that
// was not resolved fresh: it carries neither field, or no uncached resolver is
// configured.
func originDisplayVerdictWithoutFreshResolution(record map[string]interface{}) originDisplayVerdict {
	if profileCarriesOriginDisplay(record) {
		return originDisplayNoUncachedResolver
	}
	return originDisplayAbsent
}

// createCommunity indexes a new community from the firehose
func (c *CommunityEventConsumer) createCommunity(ctx context.Context, did string, commit *CommitEvent) error {
	if commit.Record == nil {
		return fmt.Errorf("%w: community profile create event missing record data", ErrPermanentEvent)
	}

	// REJECT non-V2 communities (pre-production: no V1 compatibility).
	// PERMANENT: the rkey is immutable — replays fail identically.
	//
	// FIRST, ahead of the resolution below, and the ordering is the point rather
	// than a micro-optimisation. This check is pure and total: it reads one
	// string already in hand and can fail for no reason outside the event. The
	// resolution is the opposite — it leaves the process, on the firehose worker,
	// against a directory we do not operate. Running the expensive one first
	// meant every malformed event bought a PLC lookup before being thrown away,
	// and the rkey is chosen by whoever writes the record: a repo could emit
	// profiles at arbitrary keys as fast as it liked and charge this AppView one
	// directory round trip apiece, for events rejected on a field the answer
	// could not have affected. Cheap total checks before expensive fallible ones.
	//
	// updateCommunity has had the same check in the same position all along; the
	// create path is what was out of step.
	if commit.RKey != "self" {
		return fmt.Errorf("%w: invalid community profile rkey: expected 'self', got '%s' (V1 communities not supported)", ErrPermanentEvent, commit.RKey)
	}

	// Parse the community profile record
	profile, err := parseCommunityProfile(commit.Record)
	if err != nil {
		return fmt.Errorf("failed to parse community profile: %w", err)
	}

	// Always resolve the handle from the DID directory rather than trusting
	// profile.Handle: social.coves.community.profile does not declare a handle
	// property, so a foreign PDS can publish an arbitrary unchecked value. Since
	// communities.handle is UNIQUE and resolveScopedIdentifier addresses
	// communities by it, trusting a record-supplied handle would let any repo
	// hijack a community handle.
	//
	// The saving that guard bought — one directory round trip on records that
	// already "know" their handle — is exactly the shape a future refactor will
	// propose reinstating. It is invisible in the stored row whenever the record
	// and the directory agree, which is the common case; the CALL COUNT in
	// TestCreateCommunity_ResolvesEvenWhenTheRecordCarriesAHandle (and its
	// acceptance twin in internal/core/communities) is the only place in the
	// suite it would show up. That assertion is load-bearing, not incidental.
	// The record's CLAIM, captured before the resolution overwrites it. It is
	// never stored; it exists only to be contradicted.
	claimedHandle := profile.Handle

	var resolvedPDSURL string
	var resolved *identity.Identity
	var verifiedHandle string
	// EVERY resolution failure is fatal here, which is what separates this path
	// from the update one. A create has no stored handle to fall back on: without
	// a verified one there is nothing to index the community under, so a
	// resolution that established nothing has to become a retry rather than a
	// row. updateCommunity tolerates the same two failures precisely because the
	// row it is editing already carries a handle this consumer verified when it
	// created it.
	//
	// A record carrying originUrl or originSoftware is resolved fresh, through
	// the uncached resolver, in place of the caching one. When the fresh DID
	// document can never admit those fields (originDisplayUntrustedDocument) no
	// handle lookup is made there, and the handle is verified through the
	// caching resolver below, as for a record without the fields: the create
	// still needs a verified handle, and the caching resolver's positive and
	// negative caches hold the lane cost to that of an ordinary create.
	displayVerdict := originDisplayVerdictWithoutFreshResolution(commit.Record)
	if c.uncachedIdentityResolver != nil && profileCarriesOriginDisplay(commit.Record) {
		var fresh freshCommunityIdentity
		fresh, err = c.resolveFreshCommunityIdentity(ctx, did)
		if err != nil {
			return err
		}
		resolved, verifiedHandle, displayVerdict = fresh.resolved, fresh.verifiedHandle, fresh.verdict
	}
	if resolved == nil && c.identityResolver != nil {
		resolved, verifiedHandle, err = c.resolveVerifiedHandle(ctx, did)
		if err != nil {
			return err
		}
	}
	if resolved != nil {
		// A record that claims a handle the directory contradicts is WARNED
		// ABOUT, not refused. The claim is inert either way: profile.Handle is
		// overwritten with the verified handle on the next line, so the string
		// the record asserted reaches no column and survives only in the local
		// above. There is nothing left for a refusal to protect.
		//
		// Refusing here WAS implemented, and reverted. It will be proposed
		// again, because it reads like obvious hardening, so:
		//
		// It buys no security. The takeover was never that a record could CLAIM
		// c-nba.coves.social — it was that the claim was STORED, and B1 ended
		// that by resolving unconditionally. The real spoof is still refused a
		// few lines below: verifyHostedByClaim measures the VERIFIED handle's
		// domain against the record's hostedBy, so a repo resolving to
		// c-atk.attacker.example that claims hostedBy did:web:coves.social dies
		// on attacker.example != coves.social. The string comparison here was
		// never the thing stopping it.
		//
		// It costs a PERMANENT false positive on ordinary drift. Handles are
		// mutable and a record is a SNAPSHOT, so the field goes stale the
		// instant a community renames and then contradicts its own correct
		// resolution. ErrPermanentEvent means no redrive: that community is
		// dead-lettered until someone intervenes by hand. These are our own
		// communities — CreateCommunity writes the field into every profile
		// this instance publishes (communities/service.go) — and the update
		// path's GetByDID-NotFound fallthrough routes updates for unindexed
		// repos into this create path, so stale-handle records land here
		// routinely. Dead-lettering a community for renaming is a worse
		// outcome than indexing a forgery whose forged part is discarded.
		//
		// The disagreement is still worth SAYING: it is either a rename caught
		// mid-propagation or an attempted land grab, and an operator wants to
		// see it. Both strings go in the line because neither alone
		// distinguishes those two.
		if claimedHandle != "" && claimedHandle != verifiedHandle {
			log.Printf("WARNING: community %s published a profile claiming the handle %q, but its DID document resolves to %q; "+
				"indexing under the resolved handle and ignoring the claim", did, claimedHandle, verifiedHandle)
		}

		profile.Handle = verifiedHandle
		// Persist the resolved PDS host: BridgeTrust gates bridgedStats
		// on the post's community row carrying its repo's PDS URL, and a
		// firehose-indexed community (a Tidepool bridge community above
		// all) is created HERE — leaving pds_url empty makes the trust
		// gate default-deny every bridged vote count forever.
		resolvedPDSURL = resolved.PDSURL
		log.Printf("✓ Resolved handle from PLC: %s (did=%s, method=%s)",
			profile.Handle, did, resolved.Method)
	} else if profile.Handle == "" {
		// Test mode only: construct deterministically when no resolver available.
		// The record's own handle is preferred over construction here — it is
		// the only thing that establishes anything at all on a path with no
		// directory to ask, and fixtures routinely carry a handle
		// (gaming.coves.social) that construction would never produce from the
		// record's name.
		profile.Handle = constructHandleFromProfile(profile)
		log.Printf("✓ Constructed handle (test mode): %s (name=%s, hostedBy=%s)",
			profile.Handle, profile.Name, profile.HostedBy)
	}

	// SECURITY: Verify hostedBy claim matches handle domain
	// This prevents malicious instances from claiming to host communities for domains they don't own
	if err := c.verifyHostedByClaim(ctx, profile.Handle, profile.HostedBy); err != nil {
		log.Printf("🚨 SECURITY: Rejecting community %s - hostedBy verification failed: %v", did, err)
		log.Printf("    Handle: %s, HostedBy: %s", profile.Handle, profile.HostedBy)
		return fmt.Errorf("hostedBy verification failed: %w", err)
	}

	// The creation gate: a profile alone does not make a community. Its
	// hostedBy must also publish social.coves.community.hosting/<did>. A
	// community BridgeTrust admits is exempt; skipVerification does not skip it.
	if c.hostingRecords != nil && (resolved == nil || !c.bridgeTrust.TrustsCommunity(profile.Handle, resolved.PDSURL)) {
		admitted, err := c.hostAdmitsCommunity(ctx, profile.HostedBy, did)
		if err != nil {
			return err
		}
		if !admitted {
			slog.Info("community profile not indexed: its host publishes no hosting record for it",
				"did", did, "hosted_by", profile.HostedBy)
			return nil
		}
	}

	// Build AT-URI for this record
	// V2 Architecture (ONLY):
	//   - 'did' parameter IS the community DID (community owns its own repo)
	//   - rkey MUST be "self" for community profiles (checked at the top)
	//   - URI: at://community_did/social.coves.community.profile/self
	uri := fmt.Sprintf("at://%s/social.coves.community.profile/self", did)

	// V2: Community ALWAYS owns itself
	ownerDID := did

	// The origin gate measures against the repo's RESOLVED identity, never the
	// record's own handle field: a record can carry any handle it likes. A
	// fresh resolution also backfills the PDS host the gate (and bridgedStats)
	// reads.
	origin, provenancePDSURL := c.admitRecordOrigin(ctx, did, profile, resolved, profile.Handle, resolvedPDSURL)
	if resolvedPDSURL == "" {
		resolvedPDSURL = provenancePDSURL
	}
	originURL, originSoftware, displayOutcome := admitOriginDisplay(commit.Record, origin, displayVerdict)
	logOriginDisplayLoss(did, commit.Record, displayOutcome, "", "", originURL, originSoftware)

	// Create community entity
	community := &communities.Community{
		DID:                    did, // V2: Repository DID IS the community DID
		Handle:                 profile.Handle,
		Name:                   profile.Name,
		DisplayName:            profile.DisplayName,
		Description:            profile.Description,
		OwnerDID:               ownerDID, // V2: same as DID (self-owned)
		CreatedByDID:           profile.CreatedBy,
		HostedByDID:            profile.HostedBy,
		PDSURL:                 resolvedPDSURL,
		Visibility:             profile.Visibility,
		AllowExternalDiscovery: profile.Federation.AllowExternalDiscovery,
		ModerationType:         profile.ModerationType,
		ContentWarnings:        profile.ContentWarnings,
		MemberCount:            profile.MemberCount,
		FederatedFrom:          profile.FederatedFrom,
		FederatedID:            profile.FederatedID,
		CreatedAt:              profile.CreatedAt,
		UpdatedAt:              time.Now(),
		RecordURI:              uri,
		RecordCID:              commit.CID,
		Origin:                 origin,
		OriginURL:              originURL,
		OriginSoftware:         originSoftware,
	}

	// Handle blobs (avatar/banner) if present
	if avatarCID, ok := extractBlobCID(profile.Avatar); ok {
		community.AvatarCID = canonicalProfileBlobCID(did, "avatar", avatarCID)
	}
	if bannerCID, ok := extractBlobCID(profile.Banner); ok {
		community.BannerCID = canonicalProfileBlobCID(did, "banner", bannerCID)
	}

	// Handle description facets (rich text). Sanitized like post/comment facets:
	// federated profiles cannot be rejected back to their author, and clients
	// must never receive ranges that slice outside the description.
	if kept := sanitizedDescriptionFacets(profile, did); kept != nil {
		facetsJSON, marshalErr := json.Marshal(kept)
		if marshalErr != nil {
			log.Printf("WARNING: Failed to marshal description facets for community %s: %v (facets will be omitted)", did, marshalErr)
		} else {
			community.DescriptionFacets = facetsJSON
		}
	}
	// A trusted bridge's group posts and comments as itself before its
	// profile arrives, so only a repo whose verified resolved PDS is a
	// trusted bridge host, and whose verified handle is under that host's
	// registrable domain, may be indexed despite account activity. The
	// record's own origin or hostedBy never exempts it. BanAccount applies
	// the same BridgeTrust.TrustsCommunity rule to the stored handle and PDS.
	var createOptions []communities.CreateOption
	if resolved != nil && c.bridgeTrust.TrustsCommunity(profile.Handle, resolved.PDSURL) {
		createOptions = append(createOptions, communities.AllowAccountActivityForTrustedBridge)
	}

	// Index in AppView database.
	//
	// THE TWO CONFLICTS MEAN OPPOSITE THINGS, and treating them alike is what
	// turned one handle collision into a flood of unrelated dead letters.
	// communities.IsConflict matches both, so it is too wide to switch on here.
	_, err = c.repo.Create(ctx, community, createOptions...)
	if err != nil {
		switch {
		case errors.Is(err, communities.ErrCommunityAlreadyExists):
			// The DID is already in the table: a genuine idempotent replay.
			// The connector rewinds its cursor after every reconnect and the
			// AppView consumes overlapping feeds, so this path is walked
			// constantly. Restore references from the stored row, never from
			// the replayed record, which may be older than the row.
			if rebuildErr := c.repo.RebuildProfileBlobReferences(ctx, did); rebuildErr != nil {
				if errors.Is(rebuildErr, communities.ErrCommunityNotFound) {
					// Deleted after the create conflict; delete deactivated references.
					log.Printf("Community %s was deleted during a create replay; not re-indexing it", did)
					return nil
				}
				return fmt.Errorf("failed to rebuild community profile blob references: %w", rebuildErr)
			}
			log.Printf("Community already indexed: %s (%s)", community.Handle, community.DID)
			return nil

		case errors.Is(err, communities.ErrDIDHasAccountActivity):
			// The DID is an account here (a users row, or an authored post,
			// comment or vote): indexing it as a community too would make its
			// moderation subject ambiguous. PERMANENT: that history does not
			// go away on replay.
			slog.Warn("security: refusing community profile from a DID with account activity", "did", community.DID)
			return fmt.Errorf("%w: cannot index community %s: %w", ErrPermanentEvent, community.DID, err)

		case errors.Is(err, communities.ErrHandleTaken):
			// A DIFFERENT DID already holds this handle. Nothing about that is
			// idempotent: the community in this event was NOT indexed, is in
			// the table under no DID at all, and never will be while the
			// incumbent stands.
			//
			// PERMANENT. A handle held by someone else does not resolve itself
			// by waiting, so a transient classification spends the connector's
			// full inline retry budget — about 4.2 seconds of blocking, on a
			// lane that also carries posts — and then ten redrives, per
			// delivery, forever. Both DIDs and the handle go in the message
			// because a log line is the only place this is diagnosable from.
			return fmt.Errorf("%w: cannot index community %s: handle %q is already held by community %s",
				ErrPermanentEvent, community.DID, community.Handle, c.incumbentOfHandle(ctx, community.Handle))

		case communities.IsConflict(err):
			// A conflict this build does not recognise. Reported rather than
			// swallowed: the swallow is what hid the handle collision, and a
			// new unique constraint would otherwise inherit the same silence.
			return fmt.Errorf("failed to index community %s: unclassified conflict: %w", community.DID, err)
		}
		return fmt.Errorf("failed to index community: %w", err)
	}

	log.Printf("Indexed new community: %s (%s)", community.Handle, community.DID)
	c.notifyFlagChange(ctx, community.DID)
	return nil
}

// incumbentOfHandle names the community that already holds a contested handle,
// for the refusal message.
//
// BEST EFFORT, and never allowed to change the outcome. The refusal is already
// decided by the time this runs; this only fills in the half of the message an
// operator cannot otherwise get — "some other community has it" sends them to
// the database, "did:plc:… has it" sends them to the community. A lookup that
// fails yields a placeholder rather than an error, because replacing a precise
// permanent refusal with a vague transient one would trade the diagnosis for
// the flood this whole change exists to stop.
func (c *CommunityEventConsumer) incumbentOfHandle(ctx context.Context, handle string) string {
	const unknown = "an unidentified DID"
	if c.repo == nil {
		return unknown
	}
	incumbent, err := c.repo.GetByHandle(ctx, handle)
	if err != nil || incumbent == nil {
		return unknown
	}
	return incumbent.DID
}

// updateCommunity updates an existing community from the firehose
func (c *CommunityEventConsumer) updateCommunity(ctx context.Context, did string, commit *CommitEvent) error {
	if commit.Record == nil {
		return fmt.Errorf("%w: community profile update event missing record data", ErrPermanentEvent)
	}

	// REJECT non-V2 communities (pre-production: no V1 compatibility).
	// PERMANENT: the rkey is immutable — replays fail identically.
	if commit.RKey != "self" {
		return fmt.Errorf("%w: invalid community profile rkey: expected 'self', got '%s' (V1 communities not supported)", ErrPermanentEvent, commit.RKey)
	}

	// Parse profile
	profile, err := parseCommunityProfile(commit.Record)
	if err != nil {
		return fmt.Errorf("failed to parse community profile: %w", err)
	}

	// V2: Repository DID IS the community DID
	// Get existing community using the repo DID
	//
	// BEFORE the resolution, so that an update for a repo this AppView has never
	// indexed falls through to createCommunity without having resolved first —
	// create resolves for itself, and a directory round trip per firehose event
	// is not free.
	existing, err := c.repo.GetByDID(ctx, did)
	if err != nil {
		if communities.IsNotFound(err) {
			// Community doesn't exist yet - treat as create
			log.Printf("Community not found for update, creating: %s", did)
			return c.createCommunity(ctx, did, commit)
		}
		return fmt.Errorf("failed to get existing community: %w", err)
	}

	// Always resolve unconditionally rather than skipping when profile.Handle is
	// set, so the consumer always verifies the repo's current DID and PDS host.
	//
	// What is done with the answer is where this path parts company with
	// createCommunity, and the asymmetry is the whole point:
	//
	//   - A SUBJECT MISMATCH is refused, permanently, exactly as on create.
	//     Applying the edit would write another repo's PDS host onto this
	//     community — worse in a quiet way than a bad create, because the row
	//     keeps its correct handle and looks entirely healthy while BridgeTrust
	//     makes admissibility decisions about it from somebody else's provenance.
	//   - EVERY OTHER FAILURE — the directory unreachable, an unverifiable
	//     handle, no identity at all — is TOLERATED. This community's handle was
	//     verified when the row was created, so a directory that cannot answer
	//     right now says nothing about it, and refusing would dead-letter every
	//     profile edit made during a DNS wobble.
	//
	// Tolerating is not believing. resolvedPDSURL stays empty, so nothing
	// unverified reaches the column BridgeTrust reads and admitRecordOrigin's
	// stored-row fallback governs the origin instead. That pairing is the
	// substance of this cycle: an unverified resolution can arrive carrying a
	// confident-looking PDS host — the TRUSTED bridge host, even — and taking it
	// would promote a community's provenance on the strength of an identity
	// nothing confirmed. Only a VERIFIED resolution may write that column, which
	// keeps the backfill working (rows predating pds_url carry an empty value and
	// this path is what repairs them) without making it a trust hole.
	//
	// A record carrying originUrl or originSoftware is resolved fresh
	// (resolveFreshCommunityIdentity) instead. When its DID document can admit
	// those fields, any failure to verify the handle fails the event, because
	// applying the profile without them and acking it would lose them. When the
	// document can never admit them (originDisplayUntrustedDocument), no handle
	// lookup is made through either resolver: the edit is applied against the
	// stored handle, the fields are cleared, and the origin is measured against
	// the stored handle and the stored pds_url, both verified when they were
	// written. The document's PDS host is not verified, so it neither decides
	// the origin nor is written to pds_url.
	var resolvedPDSURL string
	var resolved *identity.Identity
	var verifiedHandle string
	displayVerdict := originDisplayVerdictWithoutFreshResolution(commit.Record)
	if c.uncachedIdentityResolver != nil && profileCarriesOriginDisplay(commit.Record) {
		var fresh freshCommunityIdentity
		fresh, err = c.resolveFreshCommunityIdentity(ctx, did)
		resolved, verifiedHandle, displayVerdict = fresh.resolved, fresh.verifiedHandle, fresh.verdict
	} else {
		resolved, verifiedHandle, err = c.resolveVerifiedHandleForUpdate(ctx, did)
	}
	if err != nil {
		return err
	}
	if verifiedHandle != "" {
		// Backfill the stored PDS host (see createCommunity): rows with an
		// empty pds_url cause BridgeTrust to default-deny their posts'
		// bridgedStats. Update() only overwrites when non-empty.
		resolvedPDSURL = resolved.PDSURL
		log.Printf("✓ Resolved handle from PLC: %s (did=%s, method=%s)",
			verifiedHandle, did, resolved.Method)
	}

	// The origin gate runs BEFORE the record's fields are copied over, so it
	// measures against the handle this row was created with (verified then,
	// never rewritten by Update) and, when a resolver is configured, against a
	// fresh resolution of the repo — not against whatever handle or stale
	// pds_url the record's author would like it to see. The fresh PDS host
	// replaces the stored one for the same reason.
	var admittedOrigin string
	if displayVerdict == originDisplayUntrustedDocument {
		// No resolver call on this path: admitRecordOrigin would fall back to
		// the caching resolver when resolved is nil. The document's PDS host is
		// unverified, so a document naming a trusted bridge must not admit an
		// origin; the stored pds_url, verified when written, decides instead.
		admittedOrigin = admitCommunityOrigin(c.bridgeTrust, did, existing.PDSURL, existing.Handle, profile.Origin)
	} else {
		var provenancePDSURL string
		admittedOrigin, provenancePDSURL = c.admitRecordOrigin(ctx, did, profile, resolved, existing.Handle, existing.PDSURL)
		if resolvedPDSURL == "" && provenancePDSURL != existing.PDSURL {
			resolvedPDSURL = provenancePDSURL
		}
	}
	if existing.Origin != "" && admittedOrigin == "" {
		log.Printf("WARNING: community %s loses its stored origin %q: this profile update carries origin %q, which was absent or not admitted", did, existing.Origin, profile.Origin)
	}

	// Update fields
	if resolvedPDSURL != "" {
		existing.PDSURL = resolvedPDSURL
	}
	// existing.Handle is intentionally not assigned from the record: Update
	// does not write the handle column, so overwriting it here would only
	// replace the verified handle in logs with an unverified record value.
	existing.Name = profile.Name
	existing.DisplayName = profile.DisplayName
	existing.Description = profile.Description
	existing.Visibility = profile.Visibility
	existing.AllowExternalDiscovery = profile.Federation.AllowExternalDiscovery
	existing.ModerationType = profile.ModerationType
	droppedNSFWWarning := slices.Contains(existing.ContentWarnings, "nsfw") && !slices.Contains(profile.ContentWarnings, "nsfw")
	existing.ContentWarnings = profile.ContentWarnings
	existing.RecordCID = commit.CID
	existing.Origin = admittedOrigin
	// Every update replaces both display fields: absent or not admitted clears them.
	storedOriginURL, storedOriginSoftware := existing.OriginURL, existing.OriginSoftware
	var displayOutcome originDisplayVerdict
	existing.OriginURL, existing.OriginSoftware, displayOutcome = admitOriginDisplay(commit.Record, admittedOrigin, displayVerdict)
	logOriginDisplayLoss(did, commit.Record, displayOutcome, storedOriginURL, storedOriginSoftware, existing.OriginURL, existing.OriginSoftware)

	// The profile record replaces both images; absent or invalid refs clear them.
	existing.AvatarCID = ""
	if avatarCID, ok := extractBlobCID(profile.Avatar); ok {
		existing.AvatarCID = canonicalProfileBlobCID(did, "avatar", avatarCID)
	}
	existing.BannerCID = ""
	if bannerCID, ok := extractBlobCID(profile.Banner); ok {
		existing.BannerCID = canonicalProfileBlobCID(did, "banner", bannerCID)
	}

	// Update description facets (sanitized; see the create path). The incoming
	// record replaces the stored one wholesale, so a record without (surviving)
	// facets clears the stored facets — keeping them would leave stale offsets
	// annotating the freshly updated description text.
	if kept := sanitizedDescriptionFacets(profile, existing.DID); kept != nil {
		facetsJSON, marshalErr := json.Marshal(kept)
		if marshalErr != nil {
			log.Printf("WARNING: Failed to marshal description facets for community %s: %v (clearing stored facets)", existing.DID, marshalErr)
			existing.DescriptionFacets = nil
		} else {
			existing.DescriptionFacets = facetsJSON
		}
	} else {
		existing.DescriptionFacets = nil
	}

	// Save updates
	_, err = c.repo.Update(ctx, existing)
	if err != nil {
		return fmt.Errorf("failed to update community: %w", err)
	}

	log.Printf("Updated community: %s (%s)", existing.Handle, existing.DID)
	if droppedNSFWWarning {
		// Nothing re-checks the community's existing posts and comments, which
		// the automatic label skipped while the community was nsfw; the record
		// lets an operator find communities whose content may need a look.
		slog.Info("community dropped its nsfw content warning; its existing posts and comments are not re-checked for the automatic nsfw label",
			slog.String("code", codeCommunityNSFWWarningRemoved),
			slog.String("community_did", did))
	}
	c.notifyFlagChange(ctx, existing.DID)
	return nil
}

// deleteCommunity removes a community from the index
func (c *CommunityEventConsumer) deleteCommunity(ctx context.Context, did string) error {
	err := c.repo.Delete(ctx, did)
	if err != nil {
		if communities.IsNotFound(err) {
			log.Printf("Community already deleted: %s", did)
			return nil
		}
		return fmt.Errorf("failed to delete community: %w", err)
	}

	log.Printf("Deleted community: %s", did)
	return nil
}

// verifyHostedByClaim verifies that the community's hostedBy claim matches the handle domain
// This prevents malicious instances from claiming to host communities for domains they don't own
func (c *CommunityEventConsumer) verifyHostedByClaim(ctx context.Context, handle, hostedByDID string) error {
	// Skip verification in dev mode
	if c.skipVerification {
		return nil
	}

	// Bound the limiter wait and fetch together. The HTTP client applies the
	// tighter wellKnownTimeout once a request actually starts.
	ctx, cancel := context.WithTimeout(ctx, wellKnownVerificationTimeout)
	defer cancel()

	// Verify hostedByDID is did:web format.
	// PERMANENT: derived purely from the immutable record — replays fail identically.
	if !strings.HasPrefix(hostedByDID, "did:web:") {
		return fmt.Errorf("%w: hostedByDID must use did:web method, got: %s", ErrPermanentEvent, hostedByDID)
	}

	// Extract domain from did:web DID
	hostedByDomain := strings.TrimPrefix(hostedByDID, "did:web:")

	// Extract domain from community handle
	// Handle format examples:
	//   - "!gaming@coves.social" → domain: "coves.social"
	//   - "gaming.community.coves.social" → domain: "coves.social"
	handleDomain := extractDomainFromHandle(handle)
	if handleDomain == "" {
		return fmt.Errorf("%w: failed to extract domain from handle: %s", ErrPermanentEvent, handle)
	}

	// Verify handle domain matches hostedBy domain.
	// PERMANENT security rejection: the mismatch is inherent to the record.
	if handleDomain != hostedByDomain {
		return fmt.Errorf("%w: handle domain (%s) doesn't match hostedBy domain (%s)", ErrPermanentEvent, handleDomain, hostedByDomain)
	}

	// SECURITY: Verify DID document exists and is valid (Bluesky-compatible security model)
	// MANDATORY bidirectional verification: DID document must claim this handle in alsoKnownAs
	// This matches Bluesky's security requirements and prevents domain impersonation
	if err := c.verifyDIDDocument(ctx, hostedByDID, hostedByDomain, handle); err != nil {
		if errors.Is(err, ErrPermanentEvent) {
			log.Printf("🚨 SECURITY: Rejecting community - bidirectional DID verification failed: %v", err)
			return fmt.Errorf("bidirectional DID verification required: %w", err)
		}
		log.Printf("DID verification deferred for community handle %s: %v", handle, err)
		// UNRESOLVED, not transient. The host being fetched is named by the
		// record (hostedBy) and can be made to accept the connection and
		// never answer; the fetch already costs up to wellKnownTimeout once
		// per DID, and an in-line retry loop on top of it — against a
		// negative cache entry, so pure sleep — would hand the record's
		// author 4.2 seconds of this lane per distinct DID. The verification
		// is genuinely re-attemptable (the DID document may be published
		// after the record), which is what the redrive budget is for.
		classified := fmt.Errorf("%w: bidirectional DID verification required: %v", ErrUnresolvedReference, err)
		if errors.Is(err, ErrHostedByVerificationPending) {
			classified = markRefreshError(classified, ErrHostedByVerificationPending)
		}
		if errors.Is(err, errRedriveDeferred) {
			return deferRedrive(classified)
		}
		return classified
	}

	return nil
}

// verifyDIDDocument fetches and validates the DID document from .well-known/did.json
// Implements Bluesky's bidirectional verification model:
//  1. Verify DID document exists at https://domain/.well-known/did.json
//  2. Verify DID document ID matches claimed DID
//  3. Verify DID document claims the handle in alsoKnownAs field
//
// Results are cached with TTL and rate-limited to prevent DoS attacks
func (c *CommunityEventConsumer) verifyDIDDocument(ctx context.Context, did, domain, handle string) error {
	// Skip verification in dev mode
	if c.skipVerification {
		return nil
	}

	// SECURITY: the domain came off a community record published by anyone
	// federated with this instance, and the URL below is built by concatenating
	// it into a string. A URL parser has no way to know the concatenation was
	// meant to stop at the host, so every part of a URL that comes after the host
	// can be smuggled in through it:
	//
	//	internal-admin/v1/secrets?x=y#   fetches /v1/secrets?x=y from internal-admin
	//	evil.com@internal-host           fetches from internal-host; evil.com is userinfo
	//	127.0.0.1:5432                   fetches from a port on the loopback interface
	//
	// The trailing `#` in the first is what makes this a full request-forgery
	// primitive rather than an SSRF to one fixed path: it turns the
	// `.well-known/did.json` suffix into a fragment, which is never sent, so the
	// publisher chooses the path AND the query as well as the host.
	//
	// THE GUARDED CLIENT CANNOT CLOSE THIS. It refuses private ADDRESSES and has
	// no opinion about paths, and `internal-admin` is not an address — it is
	// whatever this AppView's resolver says it is, which on a split-horizon DNS
	// is an ordinary-looking answer. The two mechanisms are halves; see
	// newWellKnownClient.
	//
	// IT RUNS BEFORE THE CACHE AND BEFORE THE RATE LIMITER, not just before the
	// URL. Malformed domains never create cache entries; and the limiter blocks, which would
	// let a flood of malformed records spend the budget that legitimate
	// verifications share.
	//
	// The refusal is NOT cached. It costs one pass over a string to recompute,
	// and caching it would let one bad record suppress a later good one.
	normalizedDomain, err := validation.NormalizeDomain(domain)
	if err != nil {
		// PERMANENT: the value is on the record and a replay carries it again.
		return fmt.Errorf("%w: refusing to fetch a DID document for %s: %q is not a hostname: %w",
			ErrPermanentEvent, did, domain, err)
	}
	// The canonical form from here on, so one domain has one spelling in the URL
	// and in the logs.
	domain = normalizedDomain

	handleDomain := extractDomainFromHandle(handle)
	handleDomain, err = validation.NormalizeDomain(handleDomain)
	if err != nil {
		return fmt.Errorf("%w: refusing to verify DID document %s against invalid handle %q: %v",
			ErrPermanentEvent, did, handle, err)
	}
	cacheKey := didVerificationCacheKey{did: did, handleDomain: handleDomain}

	// The cache lookup and in-flight insertion are one atomic operation. The
	// LRU is thread-safe per method, but a separate Get followed by Add lets two
	// goroutines both observe a miss and start the same attacker-controlled
	// request.
	if cached, ok := c.cachedDIDVerificationOrMarkInFlight(cacheKey); ok {
		switch cached.outcome {
		case didVerificationValid:
			log.Printf("✓ DID document verification (cached): %s", domain)
			return nil
		case didVerificationPermanent:
			return fmt.Errorf("%w: cached DID document verification failure for %s and handle domain %s: %s",
				ErrPermanentEvent, did, handleDomain, cached.reason)
		default:
			return deferRedrive(markRefreshError(fmt.Errorf("cached DID document verification pending for %s and handle domain %s: %s",
				did, handleDomain, cached.reason), ErrHostedByVerificationPending))
		}
	}

	// IN-FLIGHT MARKER. The fetch below can take the full wellKnownTimeout
	// against a host that accepts the connection and never answers, and the
	// host is chosen by whoever wrote the record. Only the failure was cached,
	// and only once the fetch had returned — so every other delivery of the
	// same DID that arrived meanwhile (the redriver runs on its own goroutine;
	// overlapping feeds replay the same commit) started a fetch of its own,
	// and the limiter, which bounds the RATE, queued them all behind this one.
	// Atomically writing the negative entry before the fetch turns each of those into an
	// immediate cache hit. A successful fetch overwrites it with the 24h
	// positive entry below; a failed one re-stamps it with the ordinary TTL.

	// Rate limit .well-known fetches to prevent DoS
	waitErr := c.wellKnownLimiter.Wait(ctx)
	// Waiting can consume most of the original marker's lifetime under load.
	// Re-stamp on every return so it cannot expire during the fetch, and so a
	// limiter refusal does not immediately invite another queued attempt.
	c.cacheVerificationResult(cacheKey, didVerificationInFlight,
		"verification request is rate-limited or in flight", wellKnownInFlightTTL)
	if waitErr != nil {
		return fmt.Errorf("rate limit exceeded for .well-known fetch: %w", waitErr)
	}

	// Construct .well-known URL
	didDocURL := fmt.Sprintf("https://%s/.well-known/did.json", domain)

	// Create HTTP request with timeout
	req, err := http.NewRequestWithContext(ctx, "GET", didDocURL, nil)
	if err != nil {
		c.cacheVerificationResult(cacheKey, didVerificationUnresolved, err.Error(), wellKnownFailureTTL)
		return fmt.Errorf("failed to create request: %w", err)
	}

	// Fetch DID document using shared HTTP client
	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.cacheVerificationResult(cacheKey, didVerificationUnresolved, err.Error(), wellKnownFailureTTL)
		return fmt.Errorf("failed to fetch DID document from %s: %w", didDocURL, err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Printf("Failed to close response body: %v", closeErr)
		}
	}()

	// Verify HTTP status
	if resp.StatusCode != http.StatusOK {
		reason := fmt.Sprintf("DID document returned HTTP %d", resp.StatusCode)
		c.cacheVerificationResult(cacheKey, didVerificationUnresolved, reason, wellKnownFailureTTL)
		return fmt.Errorf("DID document returned HTTP %d from %s", resp.StatusCode, didDocURL)
	}

	// Parse DID document
	var didDoc struct {
		ID          string   `json:"id"`
		AlsoKnownAs []string `json:"alsoKnownAs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&didDoc); err != nil {
		c.cacheVerificationResult(cacheKey, didVerificationUnresolved, err.Error(), wellKnownFailureTTL)
		return fmt.Errorf("failed to parse DID document JSON: %w", err)
	}

	// Verify DID document ID matches claimed DID
	if didDoc.ID != did {
		reason := fmt.Sprintf("DID document ID %q does not match claimed DID %q", didDoc.ID, did)
		c.cacheVerificationResult(cacheKey, didVerificationPermanent, reason, wellKnownFailureTTL)
		return fmt.Errorf("%w: %s", ErrPermanentEvent, reason)
	}

	// SECURITY: Bidirectional verification - DID document must claim this handle
	// Prevents impersonation where someone points DNS to another user's DID
	// Format: handle "coves.social" or "!community@coves.social" → check for "at://coves.social"
	expectedAlias := fmt.Sprintf("at://%s", handleDomain)

	found := false
	for _, alias := range didDoc.AlsoKnownAs {
		if alias == expectedAlias {
			found = true
			break
		}
	}

	if !found {
		reason := fmt.Sprintf("DID document does not claim handle domain %s in alsoKnownAs (expected %s across %d aliases)",
			handleDomain, expectedAlias, len(didDoc.AlsoKnownAs))
		c.cacheVerificationResult(cacheKey, didVerificationPermanent, reason, wellKnownFailureTTL)
		return fmt.Errorf("%w: %s", ErrPermanentEvent, reason)
	}

	// Cache the success (24 hour TTL - matches Bluesky recommendations)
	c.cacheVerificationResult(cacheKey, didVerificationValid, "", 24*time.Hour)

	log.Printf("✓ DID document verified: %s", domain)
	return nil
}

func (c *CommunityEventConsumer) cachedDIDVerificationOrMarkInFlight(key didVerificationCacheKey) (cachedDIDDoc, bool) {
	c.didCacheMu.Lock()
	defer c.didCacheMu.Unlock()

	if cached, ok := c.didCache.Get(key); ok {
		if time.Now().Before(cached.expiresAt) {
			return cached, true
		}
		c.didCache.Remove(key)
	}
	c.didCache.Add(key, cachedDIDDoc{
		outcome:   didVerificationInFlight,
		reason:    "verification request is in flight",
		expiresAt: time.Now().Add(wellKnownInFlightTTL),
	})
	return cachedDIDDoc{}, false
}

func (c *CommunityEventConsumer) cacheVerificationResult(key didVerificationCacheKey, outcome didVerificationOutcome, reason string, ttl time.Duration) {
	c.didCacheMu.Lock()
	defer c.didCacheMu.Unlock()
	c.didCache.Add(key, cachedDIDDoc{
		outcome:   outcome,
		reason:    reason,
		expiresAt: time.Now().Add(ttl),
	})
}

// admitRecordOrigin decides the origin to store for a profile record, and
// returns alongside it the PDS host that decision was made against (so the
// caller can persist it).
//
// The gate's inputs are PROVENANCE, and provenance is never read off the
// record: a record can carry any handle its author likes, and the stored
// pds_url can only ever be as fresh as the last time something resolved it.
// So when a resolver is configured the repo is resolved afresh every time an
// origin is asserted, and that identity's handle and PDS host are what the
// rule sees. resolved short-circuits that when the caller already has one.
// Without a resolver (tests, dev) the fallback handle and PDS host are used —
// on update those are the stored row's, which Update never rewrites from the
// record, so they are the create-time-verified values.
//
// Resolution failing is default-deny on the ORIGIN ONLY: the community is
// still indexed, without one. Rejecting the event would dead-letter every post
// naming the community over a display string, and the next profile write
// gets another chance.
func (c *CommunityEventConsumer) admitRecordOrigin(ctx context.Context, did string, profile *CommunityProfile, resolved *identity.Identity, fallbackHandle, fallbackPDSURL string) (origin, pdsURL string) {
	if profile.Origin == "" {
		return "", fallbackPDSURL
	}

	if resolved == nil && c.identityResolver != nil {
		resolveCtx, cancel := context.WithTimeout(ctx, identityResolveTimeout)
		defer cancel()
		id, err := c.identityResolver.Resolve(resolveCtx, did)
		if err != nil {
			log.Printf("WARNING: dropping origin %q on community %s: could not resolve the repo's identity to check it (%v); indexing without it", profile.Origin, did, err)
			return "", fallbackPDSURL
		}
		resolved = id
	}

	handle, pdsURL := fallbackHandle, fallbackPDSURL
	// Only a resolution that actually happened is measured. resolved staying nil
	// means no resolver is configured at all (tests, dev), which is the fallback
	// contract above and NOT a failed verification — running it through the
	// predicate would turn "we never asked" into "the answer was bad" and drop
	// every origin on those paths.
	if resolved != nil {
		verifiedHandle, err := identity.VerifiedHandle(resolved, did)
		if err != nil {
			// Both sentinels drop the ORIGIN and nothing else, by the contract
			// documented above: a community whose display string is missing is
			// still a community, and rejecting here would dead-letter every post
			// naming it. They are still logged apart because they mean different
			// things to whoever reads the line — an unverifiable handle is the
			// directory being unhelpful for now, while a resolution about another
			// DID means the identity path handed back somebody else's repo and is
			// worth chasing.
			if errors.Is(err, identity.ErrIdentitySubjectMismatch) {
				log.Printf("WARNING: dropping origin %q on community %s: identity resolution described %q instead; indexing without it",
					profile.Origin, did, resolved.DID)
			} else {
				log.Printf("WARNING: dropping origin %q on community %s: the repo's handle could not be verified (%q); indexing without it",
					profile.Origin, did, resolved.Handle)
			}
			return "", fallbackPDSURL
		}
		handle = verifiedHandle
		if resolved.PDSURL != "" {
			pdsURL = resolved.PDSURL
		}
	}

	return admitCommunityOrigin(c.bridgeTrust, did, pdsURL, handle, profile.Origin), pdsURL
}

// admitCommunityOrigin applies the trust rule for a profile record's
// self-asserted `origin` and returns the value to store — "" when the field is
// absent or dropped.
//
// `origin` is the instance a community actually lives on, and exists so a
// bridged community whose DNS handle is the lossy comicstrips.lemmy-world.tdpl.io
// can still render as !comicstrips@lemmy.world. Because it is self-asserted by
// whoever writes the record, an unconstrained value would let any repo claim to
// be !nba@coves.social. So:
//
//   - A repo hosted on a trusted bridge PDS whose handle is under that
//     bridge's domain (BridgeTrust.TrustsActor, the same gate that decides
//     bridgedStats provenance) may assert any well-formed origin.
//   - Any other repo, including one on a trusted bridge PDS with an off-domain
//     handle, may assert only its OWN domain: the origin must be the
//     registrable domain (eTLD+1) of its verified handle
//     (c-nba.coves.social → coves.social) or a parent domain of the handle that
//     sits UNDER that registrable domain (c-nba.dev.coves.social →
//     dev.coves.social). Both are domains the handle already proves control
//     of. A public suffix above the registrable domain (co.uk, github.io) is
//     not: nobody owns it, so it is refused even though it is a parent of the
//     handle.
//   - Anything else is DROPPED with a warning and the community is indexed
//     without an origin. The event is NEVER rejected over this field: a
//     community whose display name would be wrong is still a community, and a
//     refusal would dead-letter every post naming it.
//
// pdsURL and handle are the repo's provenance as admitRecordOrigin established
// it (a fresh resolution when one is available). Empty pdsURL is default-deny,
// exactly as BridgeTrust.TrustsActor treats it.
func admitCommunityOrigin(bt *BridgeTrust, did, pdsURL, handle, origin string) string {
	if origin == "" {
		return ""
	}

	normalized, err := validation.NormalizeDomain(origin)
	if err != nil {
		log.Printf("WARNING: dropping origin %q on community %s: not a valid hostname (%v); indexing without it", origin, did, err)
		return ""
	}

	if bt.TrustsActor(handle, pdsURL) {
		return normalized
	}

	handle = strings.ToLower(strings.TrimSpace(handle))
	registrable := extractDomainFromHandle(handle)
	if registrable != "" && (normalized == registrable ||
		(strings.HasSuffix(handle, "."+normalized) && strings.HasSuffix(normalized, "."+registrable))) {
		return normalized
	}

	log.Printf("WARNING: dropping origin %q on community %s: repo (pds=%q) is not a trusted bridge and the origin does not match its handle %q; indexing without it",
		origin, did, pdsURL, handle)
	return ""
}

// extractDomainFromHandle extracts the registrable domain from a community handle
// Handles both formats:
//   - Bluesky-style: "!gaming@coves.social" → "coves.social"
//   - DNS-style: "c-gaming.coves.social" → "coves.social"
//
// Uses golang.org/x/net/publicsuffix to correctly handle multi-part TLDs:
//   - "c-gaming.coves.co.uk" → "coves.co.uk" (not "co.uk")
//   - "c-gaming.example.com.au" → "example.com.au" (not "com.au")
func extractDomainFromHandle(handle string) string {
	// Remove leading ! if present
	handle = strings.TrimPrefix(handle, "!")

	// Check for @-separated format (e.g., "gaming@coves.social")
	if strings.Contains(handle, "@") {
		parts := strings.Split(handle, "@")
		if len(parts) == 2 {
			domain := parts[1]
			// Validate and extract eTLD+1 from the @-domain part
			registrable, err := publicsuffix.EffectiveTLDPlusOne(domain)
			if err != nil {
				// If publicsuffix fails, fall back to returning the full domain part
				// This handles edge cases like localhost, IP addresses, etc.
				log.Printf("DEBUG: publicsuffix failed for @-format handle domain %q, using raw domain: %v", domain, err)
				return domain
			}
			return registrable
		}
		return ""
	}

	// For DNS-style handles (e.g., "c-gaming.coves.social")
	// Extract the registrable domain (eTLD+1) using publicsuffix
	// This correctly handles multi-part TLDs like .co.uk, .com.au, etc.
	registrable, err := publicsuffix.EffectiveTLDPlusOne(handle)
	if err != nil {
		// If publicsuffix fails (e.g., invalid TLD, localhost, IP address)
		// fall back to naive extraction (last 2 parts)
		// WARNING: This is incorrect for multi-part TLDs (.co.uk -> would return "co.uk")
		// but maintains compatibility for localhost/dev environments
		parts := strings.Split(handle, ".")
		if len(parts) < 2 {
			log.Printf("DEBUG: Invalid handle format (no dots): %q", handle)
			return "" // Invalid handle
		}
		fallbackDomain := strings.Join(parts[len(parts)-2:], ".")
		log.Printf("DEBUG: publicsuffix failed for handle %q, using naive fallback: %q (error: %v)", handle, fallbackDomain, err)
		return fallbackDomain
	}

	return registrable
}

// handleSubscription processes subscription create/update/delete events
// CREATE operation = user subscribed to community
// UPDATE operation = user rewrote the record in place (subscribe with a new
// contentVisibility or favorite rewrites the existing record with putRecord)
// DELETE operation = user unsubscribed from community
func (c *CommunityEventConsumer) handleSubscription(ctx context.Context, userDID string, commit *CommitEvent) error {
	switch commit.Operation {
	case "create", "update":
		return c.createSubscription(ctx, userDID, commit)
	case "delete":
		return c.deleteSubscription(ctx, userDID, commit)
	default:
		log.Printf("Ignoring unexpected operation on subscription: %s (userDID=%s, rkey=%s)",
			commit.Operation, userDID, commit.RKey)
		return nil
	}
}

// createSubscription indexes a subscription from a create or update event.
//
// An update is indexed by record URI: when the row at this URI names a
// different community (the record's subject changed), the old (user,
// community) row is removed before the new one is upserted. A crash between
// the two steps is safe on redrive, because the URI lookup then finds no row
// and only the upsert runs. With no row at this URI (the create was never
// indexed), the update is indexed exactly as a create.
func (c *CommunityEventConsumer) createSubscription(ctx context.Context, userDID string, commit *CommitEvent) error {
	if commit.Record == nil {
		return fmt.Errorf("%w: subscription %s event missing record data", ErrPermanentEvent, commit.Operation)
	}

	// Extract community DID from record's subject field (following atProto conventions)
	communityDID, ok := commit.Record["subject"].(string)
	if !ok {
		// PERMANENT: structurally invalid record — replays parse identically.
		return fmt.Errorf("%w: subscription record missing subject field", ErrPermanentEvent)
	}
	// PERMANENT: a subject that is not a DID can never name a community, so it
	// must not reach the "community not found" branch below, whose redrive
	// budget exists for communities that have merely not arrived yet.
	if err := requireDIDShaped("subscription subject", communityDID); err != nil {
		return err
	}

	// Extract contentVisibility with clamping and default value
	contentVisibility := extractContentVisibility(commit.Record)
	// An absent or non-boolean favorite indexes as not a favorite.
	favorite, _ := commit.Record["favorite"].(bool)

	// Build AT-URI for subscription record
	// IMPORTANT: Collection is social.coves.community.subscription (record type), not the XRPC endpoint
	// The record lives in the USER's repository, but uses the communities namespace
	uri := fmt.Sprintf("at://%s/social.coves.community.subscription/%s", userDID, commit.RKey)

	// Create subscription entity
	// Parse createdAt from record to preserve chronological ordering during replays
	subscription := &communities.Subscription{
		UserDID:           userDID,
		CommunityDID:      communityDID,
		ContentVisibility: contentVisibility,
		Favorite:          favorite,
		SubscribedAt:      utils.ParseCreatedAt(commit.Record, uri),
		RecordURI:         uri,
		RecordCID:         commit.CID,
	}

	if commit.Operation == "update" {
		if err := c.moveSubscriptionIfSubjectChanged(ctx, userDID, uri, communityDID); err != nil {
			return err
		}
	}

	// Idempotent for Jetstream replays: a conflict on (user, community) updates
	// the stored record pointer, contentVisibility and favorite instead of erroring. subscriber_count is
	// maintained by a database trigger on community_subscriptions, not here.
	_, err := c.repo.SubscribeWithCount(ctx, subscription)
	if err != nil {
		// If already exists, that's fine (idempotency)
		if communities.IsConflict(err) {
			log.Printf("Subscription already indexed: %s -> %s (visibility: %d)",
				userDID, communityDID, contentVisibility)
			return nil
		}
		// Deliberately NOT ErrPermanentEvent: "community not found" here is an
		// ORDERING failure (the community's create event may simply not have been
		// indexed yet) — the redrive will succeed once the community arrives.
		// ErrUnresolvedReference keeps that redrive while denying the in-line
		// retries: a subscriber to a made-up DID would otherwise buy 4.2s of
		// this lane per record.
		if communities.IsNotFound(err) {
			return fmt.Errorf("%w: failed to index subscription: %v", ErrUnresolvedReference, err)
		}
		return fmt.Errorf("failed to index subscription: %w", err)
	}

	log.Printf("✓ Indexed subscription: %s -> %s (visibility: %d)",
		userDID, communityDID, contentVisibility)
	return nil
}

// moveSubscriptionIfSubjectChanged removes the user's row for the community
// previously indexed at uri when an update names a different community.
func (c *CommunityEventConsumer) moveSubscriptionIfSubjectChanged(ctx context.Context, userDID, uri, communityDID string) error {
	indexed, err := c.repo.GetSubscriptionByURI(ctx, uri)
	if err != nil {
		if communities.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to look up subscription for update: %w", err)
	}
	if indexed.CommunityDID == communityDID {
		return nil
	}
	if err := c.repo.UnsubscribeWithCount(ctx, userDID, indexed.CommunityDID); err != nil && !communities.IsNotFound(err) {
		return fmt.Errorf("failed to remove subscription moved to another community: %w", err)
	}
	log.Printf("Subscription %s moved: %s -> %s", uri, indexed.CommunityDID, communityDID)
	return nil
}

// deleteSubscription removes a subscription from the index
// DELETE operations don't include record data, so we need to look up the subscription
// by its URI to find which community the user unsubscribed from.
//
// Cross-rkey safety: the rev gate is per record URI, so it cannot order a
// redriven unsubscribe of rkey A against a newer subscribe under rkey B.
// SubscribeWithCount therefore pins the row's record_uri to the NEWEST record
// (last-write-wins on conflict); the redriven delete of the old URI then finds
// no row here and is skipped instead of tearing down the valid subscription.
func (c *CommunityEventConsumer) deleteSubscription(ctx context.Context, userDID string, commit *CommitEvent) error {
	// Build AT-URI from the rkey
	uri := fmt.Sprintf("at://%s/social.coves.community.subscription/%s", userDID, commit.RKey)

	// Look up the subscription to get the community DID
	// (DELETE operations don't include record data in Jetstream)
	subscription, err := c.repo.GetSubscriptionByURI(ctx, uri)
	if err != nil {
		if communities.IsNotFound(err) {
			// Already deleted - this is fine (idempotency)
			log.Printf("Subscription already deleted: %s", uri)
			return nil
		}
		return fmt.Errorf("failed to find subscription for deletion: %w", err)
	}

	// Idempotent for Jetstream replays: a missing row is not an error.
	// subscriber_count is maintained by a database trigger on
	// community_subscriptions, not here.
	err = c.repo.UnsubscribeWithCount(ctx, userDID, subscription.CommunityDID)
	if err != nil {
		if communities.IsNotFound(err) {
			log.Printf("Subscription already removed: %s -> %s", userDID, subscription.CommunityDID)
			return nil
		}
		return fmt.Errorf("failed to remove subscription: %w", err)
	}

	log.Printf("✓ Removed subscription: %s -> %s", userDID, subscription.CommunityDID)
	return nil
}

// handleBlock processes block create/delete events
// CREATE operation = user blocked a community
// DELETE operation = user unblocked a community
func (c *CommunityEventConsumer) handleBlock(ctx context.Context, userDID string, commit *CommitEvent) error {
	switch commit.Operation {
	case "create":
		return c.createBlock(ctx, userDID, commit)
	case "delete":
		return c.deleteBlock(ctx, userDID, commit)
	default:
		// Update operations shouldn't happen on blocks, but ignore gracefully
		log.Printf("Ignoring unexpected operation on block: %s (userDID=%s, rkey=%s)",
			commit.Operation, userDID, commit.RKey)
		return nil
	}
}

// createBlock indexes a new block
func (c *CommunityEventConsumer) createBlock(ctx context.Context, userDID string, commit *CommitEvent) error {
	if commit.Record == nil {
		return fmt.Errorf("%w: block create event missing record data", ErrPermanentEvent)
	}

	// Extract community DID from record's subject field (following atProto conventions)
	communityDID, ok := commit.Record["subject"].(string)
	if !ok {
		// PERMANENT: structurally invalid record — replays parse identically.
		return fmt.Errorf("%w: block record missing subject field", ErrPermanentEvent)
	}
	// PERMANENT: community_blocks.community_did carries a CHECK constraint on
	// DID shape (migration 009). Without this gate a non-DID subject reached
	// the INSERT, failed the CHECK, and was classified transient — 4.2s of
	// in-line retries plus ten redrives against a value no replay can repair.
	if err := requireDIDShaped("block subject", communityDID); err != nil {
		return err
	}

	// Build AT-URI for block record
	// The record lives in the USER's repository
	uri := fmt.Sprintf("at://%s/social.coves.community.block/%s", userDID, commit.RKey)

	// Create block entity
	// Parse createdAt from record to preserve chronological ordering during replays
	block := &communities.CommunityBlock{
		UserDID:      userDID,
		CommunityDID: communityDID,
		BlockedAt:    utils.ParseCreatedAt(commit.Record, uri),
		RecordURI:    uri,
		RecordCID:    commit.CID,
	}

	// Index the block
	// This is idempotent - safe for Jetstream replays
	_, err := c.repo.BlockCommunity(ctx, block)
	if err != nil {
		// If already exists, that's fine (idempotency)
		if communities.IsConflict(err) {
			log.Printf("Block already indexed: %s -> %s", userDID, communityDID)
			return nil
		}
		return fmt.Errorf("failed to index block: %w", err)
	}

	log.Printf("✓ Indexed block: %s -> %s", userDID, communityDID)
	return nil
}

// deleteBlock removes a block from the index
// DELETE operations don't include record data, so we need to look up the block
// by its URI to find which community the user unblocked
func (c *CommunityEventConsumer) deleteBlock(ctx context.Context, userDID string, commit *CommitEvent) error {
	// Build AT-URI from the rkey
	uri := fmt.Sprintf("at://%s/social.coves.community.block/%s", userDID, commit.RKey)

	// Look up the block to get the community DID
	// (DELETE operations don't include record data in Jetstream)
	block, err := c.repo.GetBlockByURI(ctx, uri)
	if err != nil {
		if communities.IsNotFound(err) {
			// Already deleted - this is fine (idempotency)
			log.Printf("Block already deleted: %s", uri)
			return nil
		}
		return fmt.Errorf("failed to find block for deletion: %w", err)
	}

	// Remove the block from the index
	err = c.repo.UnblockCommunity(ctx, userDID, block.CommunityDID)
	if err != nil {
		if communities.IsNotFound(err) {
			log.Printf("Block already removed: %s -> %s", userDID, block.CommunityDID)
			return nil
		}
		return fmt.Errorf("failed to remove block: %w", err)
	}

	log.Printf("✓ Removed block: %s -> %s", userDID, block.CommunityDID)
	return nil
}

// Helper types and functions

// sanitizedDescriptionFacets drops description facets whose byte ranges fall
// outside the community description (or are otherwise structurally invalid)
// before indexing, mirroring the post/comment consumers: firehose records from
// federated repos cannot be rejected back to their author, and clients must
// never receive ranges that slice outside the description. Returns nil when no
// facets survive.
func sanitizedDescriptionFacets(profile *CommunityProfile, did string) []interface{} {
	if profile.DescriptionFacets == nil {
		return nil
	}
	kept, dropped := richtext.SanitizeFacets(profile.DescriptionFacets, len(profile.Description))
	if dropped > 0 {
		log.Printf("Warning: dropped %d invalid description facet(s) on community %s during indexing", dropped, did)
	}
	return kept
}

type CommunityProfile struct {
	CreatedAt         time.Time              `json:"createdAt"`
	Avatar            map[string]interface{} `json:"avatar"`
	Banner            map[string]interface{} `json:"banner"`
	CreatedBy         string                 `json:"createdBy"`
	Visibility        string                 `json:"visibility"`
	AtprotoHandle     string                 `json:"atprotoHandle"`
	DisplayName       string                 `json:"displayName"`
	Name              string                 `json:"name"`
	Handle            string                 `json:"handle"`
	Origin            string                 `json:"origin"`
	HostedBy          string                 `json:"hostedBy"`
	Description       string                 `json:"description"`
	FederatedID       string                 `json:"federatedId"`
	ModerationType    string                 `json:"moderationType"`
	FederatedFrom     string                 `json:"federatedFrom"`
	ContentWarnings   []string               `json:"contentWarnings"`
	DescriptionFacets []interface{}          `json:"descriptionFacets"`
	MemberCount       int                    `json:"memberCount"`
	Federation        FederationConfig       `json:"federation"`
}

type FederationConfig struct {
	AllowExternalDiscovery bool `json:"allowExternalDiscovery"`
}

// parseCommunityProfile converts a raw record map to a CommunityProfile
func parseCommunityProfile(record map[string]interface{}) (*CommunityProfile, error) {
	recordJSON, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal record: %w", err)
	}

	var profile CommunityProfile
	if err := json.Unmarshal(recordJSON, &profile); err != nil {
		// PERMANENT: the record's shape doesn't match the lexicon; replaying the
		// identical bytes can never parse differently.
		return nil, fmt.Errorf("%w: failed to unmarshal profile: %v", ErrPermanentEvent, err)
	}

	// The lexicon marks visibility optional with default "public"
	// (lexicons/social/coves/community/profile.json). A record that omits
	// it is valid — writers relying on the declared default (the Tidepool
	// bridge does) must not fail the communities_visibility_check
	// constraint with an empty string.
	if profile.Visibility == "" {
		profile.Visibility = "public"
	}

	return &profile, nil
}

// constructHandleFromProfile constructs a deterministic handle from profile data
// Format: {name}.{instanceDomain}, the handle new communities are provisioned
// with (legacy communities hold c-{name}.{instanceDomain}).
// Example: gaming.coves.social
// This is ONLY used in test mode (when identity resolver is nil)
// Production MUST resolve handles from PLC (source of truth)
// Returns empty string if hostedBy is not did:web format (caller will fail validation)
func constructHandleFromProfile(profile *CommunityProfile) string {
	if !strings.HasPrefix(profile.HostedBy, "did:web:") {
		// hostedBy must be did:web format for handle construction
		// Log warning since this indicates invalid community data
		log.Printf("WARNING: constructHandleFromProfile: hostedBy %q is not did:web format, cannot construct handle for community %q",
			profile.HostedBy, profile.Name)
		// Return empty to trigger validation error in repository
		return ""
	}
	instanceDomain := strings.TrimPrefix(profile.HostedBy, "did:web:")
	return fmt.Sprintf("%s.%s", profile.Name, instanceDomain)
}

// extractContentVisibility extracts contentVisibility from a subscription
// record using the shared indexing rule (truncate, clamp to 1-5, default 3).
func extractContentVisibility(record map[string]interface{}) int {
	return communities.ContentVisibilityFromRecord(record["contentVisibility"])
}

// extractBlobCID extracts the CID from a blob reference
// Blob format: {"$type": "blob", "ref": {"$link": "cid"}, "mimeType": "...", "size": 123}
func extractBlobCID(blob map[string]interface{}) (string, bool) {
	if blob == nil {
		return "", false
	}

	// Check if it's a blob type
	blobType, ok := blob["$type"].(string)
	if !ok || blobType != "blob" {
		return "", false
	}

	// Extract ref
	ref, ok := blob["ref"].(map[string]interface{})
	if !ok {
		return "", false
	}

	// Extract $link (the CID)
	link, ok := ref["$link"].(string)
	if !ok {
		return "", false
	}

	return link, true
}

// handleHostingRecord indexes a social.coves.community.hosting record from
// hostDID's repo. The rkey is the hosted community's DID; a record is indexed
// only when its community equals its rkey and that is a did:plc. Anything else
// is acknowledged without a row, and a record whose community no longer
// matches its rkey removes the row an earlier version left. While did:web
// verification is on, only a did:web repo can be a host, so records from any
// other repo are acknowledged without a row or a fetch. A delete removes the row.
//
// A delete also unhosts the community the deleting repo hosts (unhosted_at),
// unless BridgeTrust trusts it by its stored handle and PDS; it does so even
// when no row was stored. An indexed create or update clears that mark for
// the community the writing repo hosts. Nothing else changes the mark.
func (c *CommunityEventConsumer) handleHostingRecord(ctx context.Context, hostDID string, commit *CommitEvent) error {
	communityDID := commit.RKey
	switch commit.Operation {
	case "create", "update":
		if !c.skipVerification && !strings.HasPrefix(hostDID, "did:web:") {
			slog.Info("hosting record from a repo that is not a did:web; not indexed",
				"host_did", hostDID, "rkey", communityDID)
			return nil
		}
		if !strings.HasPrefix(communityDID, "did:plc:") {
			slog.Info("hosting record key is not a did:plc; not indexed",
				"host_did", hostDID, "rkey", communityDID)
			return nil
		}
		if recordCommunity, _ := commit.Record["community"].(string); recordCommunity != communityDID {
			if err := c.hostingRecords.DeleteHostingRecord(ctx, hostDID, communityDID); err != nil {
				return fmt.Errorf("remove hosting record: %w", err)
			}
			slog.Info("hosting record community differs from its key; not indexed, any stored row removed",
				"host_did", hostDID, "rkey", communityDID, "community", recordCommunity)
			return nil
		}
		record := communities.HostingRecord{
			HostDID:      hostDID,
			CommunityDID: communityDID,
			RecordURI:    fmt.Sprintf("at://%s/%s/%s", hostDID, communities.HostingCollection, communityDID),
			RecordCID:    commit.CID,
		}
		if err := c.hostingRecords.UpsertHostingRecord(ctx, record); err != nil {
			return fmt.Errorf("index hosting record: %w", err)
		}
		if err := c.hostingRecords.ClearCommunityUnhosted(ctx, hostDID, communityDID); err != nil {
			return fmt.Errorf("restore hosted community: %w", err)
		}
		return c.indexArrivedCommunity(ctx, hostDID, communityDID)
	case "delete":
		if err := c.hostingRecords.DeleteHostingRecord(ctx, hostDID, communityDID); err != nil {
			return fmt.Errorf("remove hosting record: %w", err)
		}
		// A trusted bridge's community is not unhosted: the bridge, not a
		// hosting record, vouches for it.
		if err := c.hostingRecords.MarkCommunityUnhosted(ctx, hostDID, communityDID, c.bridgeTrust.TrustsCommunity); err != nil {
			return fmt.Errorf("unhost community: %w", err)
		}
		return nil
	default:
		return nil
	}
}

// hostingRecordLockWait bounds how long the creation gate waits for a hosting
// record's rev-gate row before reading that record from the host's PDS. The
// holder is that record's own event, whose arrival trigger may read and index
// the community's profile, so the bound covers one fetch plus the create
// path's identity resolution and did:web verification.
const hostingRecordLockWait = fetchTimeout + IdentityRefreshLockWaitTimeout

// arrivalProfileLockWait bounds how long a hosting record's arrival trigger
// waits for the community profile's rev-gate row. It is short on purpose: the
// trigger already holds the hosting record's row, and a profile event holding
// the profile's row may be waiting in hostAdmitsCommunity for that hosting
// row. The trigger gives up first and its event is retried.
const arrivalProfileLockWait = time.Second

// hostAdmitsCommunity reports whether hostDID publishes a hosting record for
// communityDID. An indexed row answers without a network read; otherwise the
// record is read from the host's PDS and, when it names communityDID, stored.
// The read and the store run while holding the hosting record's rev-gate row,
// so a delete of that record from another feed cannot land between them and be
// undone by the store. A missing record, or one naming another community, is
// false with no error, as is a profile with no hostedBy or a community whose
// DID is not a did:plc, which are refused without a read. A database failure
// is a plain error; a failed read of the host's PDS, or a hosting event that
// held the record's gate row past hostingRecordLockWait, is
// ErrUnresolvedReference.
func (c *CommunityEventConsumer) hostAdmitsCommunity(ctx context.Context, hostDID, communityDID string) (bool, error) {
	if hostDID == "" {
		slog.Info("community profile names no hostedBy; no host can admit it", "did", communityDID)
		return false, nil
	}
	if !strings.HasPrefix(communityDID, "did:plc:") {
		slog.Info("community DID is not a did:plc; no hosting record can admit it",
			"did", communityDID, "hosted_by", hostDID)
		return false, nil
	}
	exists, err := c.hostingRecords.HostingRecordExists(ctx, hostDID, communityDID)
	if err != nil {
		return false, fmt.Errorf("check hosting record: %w", err)
	}
	if exists {
		return true, nil
	}

	recordURI := fmt.Sprintf("at://%s/%s/%s", hostDID, communities.HostingCollection, communityDID)
	admitted := false
	err = c.revGate.withRecordGateLocked(ctx, recordURI, hostingRecordLockWait, func() error {
		fetched, found, err := c.fetchRepoRecord(ctx, hostDID, communities.HostingCollection, communityDID)
		if err != nil {
			return fmt.Errorf("%w: read hosting record for %s from %s: %w", ErrUnresolvedReference, communityDID, hostDID, err)
		}
		if !found {
			return nil
		}
		if recordCommunity, _ := fetched.Value["community"].(string); recordCommunity != communityDID {
			return nil
		}
		record := communities.HostingRecord{
			HostDID:      hostDID,
			CommunityDID: communityDID,
			RecordURI:    recordURI,
			RecordCID:    fetched.CID,
		}
		if err := c.hostingRecords.UpsertHostingRecord(ctx, record); err != nil {
			return fmt.Errorf("index hosting record: %w", err)
		}
		admitted = true
		return nil
	})
	if errors.Is(err, errRecordGateBusy) {
		return false, fmt.Errorf("%w: %w", ErrUnresolvedReference, err)
	}
	if err != nil {
		return false, err
	}
	return admitted, nil
}

// indexArrivedCommunity indexes a community whose hosting record just arrived,
// when it has no communities row yet: its profile may have been refused by the
// creation gate before the record existed. The profile is read from the
// community's own PDS and goes through the ordinary create path, but only when
// it names hostDID as its host: a profile naming another host waits for that
// host's own record. A community with no profile is left alone. The read and
// the create run while holding the profile's rev-gate row, so a profile delete
// from another feed either finished before the read (and the PDS no longer
// serves the profile) or applies after the create. The hosting record itself
// was valid, so a profile the create path refuses permanently is logged and
// acknowledged; a profile event holding the profile's gate row past
// arrivalProfileLockWait, and any other failure of the read or the create, is
// ErrUnresolvedReference.
func (c *CommunityEventConsumer) indexArrivedCommunity(ctx context.Context, hostDID, communityDID string) error {
	profileURI := fmt.Sprintf("at://%s/social.coves.community.profile/self", communityDID)
	err := c.revGate.withRecordGateLocked(ctx, profileURI, arrivalProfileLockWait, func() error {
		return c.indexArrivedCommunityLocked(ctx, hostDID, communityDID)
	})
	if errors.Is(err, errRecordGateBusy) {
		return fmt.Errorf("%w: index community %s on its hosting record: %w", ErrUnresolvedReference, communityDID, err)
	}
	return err
}

// indexArrivedCommunityLocked is indexArrivedCommunity's work, run while the
// profile's rev-gate row is held.
func (c *CommunityEventConsumer) indexArrivedCommunityLocked(ctx context.Context, hostDID, communityDID string) error {
	if _, err := c.repo.GetByDID(ctx, communityDID); err == nil {
		return nil
	} else if !communities.IsNotFound(err) {
		return fmt.Errorf("look up community %s: %w", communityDID, err)
	}

	fetched, found, err := c.fetchRepoRecord(ctx, communityDID, "social.coves.community.profile", "self")
	if err != nil {
		return fmt.Errorf("%w: read profile of %s: %w", ErrUnresolvedReference, communityDID, err)
	}
	if !found {
		return nil
	}
	if hostedBy, _ := fetched.Value["hostedBy"].(string); hostedBy != hostDID {
		slog.Info("hosting record arrived, but the community's profile names another host; not indexed from it",
			"host_did", hostDID, "did", communityDID, "hosted_by", hostedBy)
		return nil
	}
	commit := &CommitEvent{
		Operation:  "create",
		Collection: "social.coves.community.profile",
		RKey:       "self",
		CID:        fetched.CID,
		Record:     fetched.Value,
	}
	if err := c.createCommunity(ctx, communityDID, commit); err != nil {
		if errors.Is(err, ErrPermanentEvent) {
			slog.Warn("community not indexed on its hosting record: its profile was refused",
				"host_did", hostDID, "did", communityDID, "error", err)
			return nil
		}
		if errors.Is(err, ErrUnresolvedReference) {
			return fmt.Errorf("index community %s on its hosting record: %w", communityDID, err)
		}
		return fmt.Errorf("%w: index community %s on its hosting record: %w", ErrUnresolvedReference, communityDID, err)
	}
	return nil
}

// fetchedRecord is a record read with com.atproto.repo.getRecord.
type fetchedRecord struct {
	CID   string
	Value map[string]interface{}
}

// fetchRepoRecord reads collection/rkey from repoDID's repo on the PDS its DID
// document names, through the consumer's SSRF-guarded client. found is false
// only for the PDS's RecordNotFound answer; every other failure is an error.
func (c *CommunityEventConsumer) fetchRepoRecord(ctx context.Context, repoDID, collection, rkey string) (*fetchedRecord, bool, error) {
	if c.identityResolver == nil {
		return nil, false, fmt.Errorf("no identity resolver to locate %s", repoDID)
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	resolved, err := c.identityResolver.Resolve(ctx, repoDID)
	if err != nil {
		return nil, false, fmt.Errorf("resolve %s: %w", repoDID, err)
	}
	if resolved == nil || resolved.PDSURL == "" {
		return nil, false, fmt.Errorf("%s names no PDS", repoDID)
	}

	query := url.Values{"repo": {repoDID}, "collection": {collection}, "rkey": {rkey}}
	endpoint := strings.TrimSuffix(resolved.PDSURL, "/") + "/xrpc/com.atproto.repo.getRecord?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, fmt.Errorf("build getRecord request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("getRecord %s/%s/%s: %w", repoDID, collection, rkey, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchedRecordBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("read getRecord response: %w", err)
	}
	if len(body) > maxFetchedRecordBytes {
		return nil, false, fmt.Errorf("getRecord response exceeds %d bytes", maxFetchedRecordBytes)
	}
	if resp.StatusCode != http.StatusOK {
		if pds.IsRecordNotFoundResponse(resp.StatusCode, body) {
			return nil, false, nil
		}
		detail := string(body)
		if len(detail) > maxFetchErrorDetailBytes {
			detail = detail[:maxFetchErrorDetailBytes]
		}
		return nil, false, fmt.Errorf("getRecord %s/%s/%s answered status %d: %s",
			repoDID, collection, rkey, resp.StatusCode, strconv.Quote(detail))
	}

	var result struct {
		CID   string                 `json:"cid"`
		Value map[string]interface{} `json:"value"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, false, fmt.Errorf("decode getRecord response: %w", err)
	}
	if result.Value == nil {
		return nil, false, fmt.Errorf("getRecord %s/%s/%s returned no record value", repoDID, collection, rkey)
	}
	return &fetchedRecord{CID: result.CID, Value: result.Value}, true, nil
}
