package communities

import (
	"context"
	"time"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
)

// BridgedStatsRepository stores the counts a community's
// social.coves.community.bridgedStats record carries. It is separate from
// Repository because only the community consumer writes them.
type BridgedStatsRepository interface {
	// SetBridgedStats replaces the community's bridged stats with stats.
	// Returns ErrCommunityNotFound when no community has this DID.
	SetBridgedStats(ctx context.Context, did string, stats BridgedStatsRecord) error
	// ClearBridgedStats sets the bridged subscriber count to 0 and the other
	// bridged stats to NULL. A DID with no community is a no-op.
	ClearBridgedStats(ctx context.Context, did string) error
}

// Repository defines the interface for community data persistence
// This is the AppView's indexed view of communities from the firehose
type Repository interface {
	// Community CRUD
	Create(ctx context.Context, community *Community, options ...CreateOption) (*Community, error)
	GetByDID(ctx context.Context, did string) (*Community, error)
	GetByHandle(ctx context.Context, handle string) (*Community, error)

	// ExistsByDID, GetDIDByHandle and GetDIDByNameAndOrigin answer "which
	// community is this?" without loading it. The full lookups compute the
	// community's live post count — a scan of every post it holds — and
	// decrypt its credentials, which is wasted on identifier resolution and
	// existence checks that only need the key: every community feed request
	// and every postv2 event goes through one. GetDIDByHandle and
	// GetDIDByNameAndOrigin report misses and ambiguity with the same errors as
	// the full lookups (ErrCommunityNotFound, ErrAmbiguousCommunity).
	// ExistsByDID reports a miss as (false, nil) and returns an error only when
	// the lookup itself fails. Unlike GetByDID it never decrypts credentials,
	// so a community whose credentials cannot be decrypted still exists.
	ExistsByDID(ctx context.Context, did string) (bool, error)
	GetDIDByHandle(ctx context.Context, handle string) (string, error)
	GetDIDByNameAndOrigin(ctx context.Context, name, origin string) (string, error)

	// GetByNameAndOrigin resolves the name@origin form against the stored
	// (name, origin) pair, comparing name case-insensitively (names are
	// stored as the record spelled them). Returns ErrCommunityNotFound when
	// nothing matches and ErrAmbiguousCommunity when more than one row does;
	// origin is expected already normalised (lower-case hostname).
	GetByNameAndOrigin(ctx context.Context, name, origin string) (*Community, error)
	Update(ctx context.Context, community *Community) (*Community, error)
	UpdateHandle(ctx context.Context, did, handle string) error
	Delete(ctx context.Context, did string) error

	// Provisioning accounts hold the generated credentials of a community PDS
	// account from before createAccount until the community row stores them.
	SaveProvisioningAccount(ctx context.Context, account *ProvisioningAccount) error
	// ReserveProvisioningAccount saves a provisioning account like
	// SaveProvisioningAccount after checking the creation limits, refusing
	// with *CreationLimitError when one is reached. The per-account limit is
	// checked before the instance limit, so a create over both is refused
	// with the per-account code.
	ReserveProvisioningAccount(ctx context.Context, account *ProvisioningAccount, limits CreationLimits) error
	// ListRecentCommunityCreateTimes returns, ascending, the times of the creates the per-account limit counts against creatorDID.
	ListRecentCommunityCreateTimes(ctx context.Context, creatorDID, hostedByDID string) ([]time.Time, error)
	GetProvisioningAccountByHandle(ctx context.Context, handle string) (*ProvisioningAccount, error)
	DeleteProvisioningAccount(ctx context.Context, handle string) error
	// AttachHostedCredentials stores credentials on an existing credential-less
	// row hosted by community.HostedByDID.
	AttachHostedCredentials(ctx context.Context, community *Community) error
	RebuildProfileBlobReferences(ctx context.Context, did string) error

	// Credential Management (for token refresh)
	UpdateCredentials(ctx context.Context, did, accessToken, refreshToken string) error

	// Listing & Search
	List(ctx context.Context, req ListCommunitiesRequest) ([]*Community, error)
	Search(ctx context.Context, req SearchCommunitiesRequest) ([]*Community, int, error)

	// Subscriptions (lightweight feed follows)
	Subscribe(ctx context.Context, subscription *Subscription) (*Subscription, error)
	SubscribeWithCount(ctx context.Context, subscription *Subscription) (*Subscription, error) // Idempotent for indexed record replay
	Unsubscribe(ctx context.Context, userDID, communityDID string) error
	UnsubscribeWithCount(ctx context.Context, userDID, communityDID string) error // Idempotent for indexed record replay
	GetSubscription(ctx context.Context, userDID, communityDID string) (*Subscription, error)
	GetSubscriptionByURI(ctx context.Context, recordURI string) (*Subscription, error) // For Jetstream delete operations
	ListSubscriptions(ctx context.Context, userDID string, limit, offset int) ([]*Subscription, error)
	ListSubscribers(ctx context.Context, communityDID string, limit, offset int) ([]*Subscription, error)
	// GetSubscribedCommunityDIDs maps each subscribed community DID to its stored subscription state; unsubscribed DIDs are absent.
	GetSubscribedCommunityDIDs(ctx context.Context, userDID string, communityDIDs []string) (map[string]SubscriptionViewerState, error)

	// Community Blocks
	BlockCommunity(ctx context.Context, block *CommunityBlock) (*CommunityBlock, error)
	UnblockCommunity(ctx context.Context, userDID, communityDID string) error
	GetBlock(ctx context.Context, userDID, communityDID string) (*CommunityBlock, error)
	GetBlockByURI(ctx context.Context, recordURI string) (*CommunityBlock, error) // For Jetstream delete operations
	ListBlockedCommunities(ctx context.Context, userDID string, limit, offset int) ([]*CommunityBlock, error)
	IsBlocked(ctx context.Context, userDID, communityDID string) (bool, error)

	// Memberships (active participation with reputation)
	CreateMembership(ctx context.Context, membership *Membership) (*Membership, error)
	GetMembership(ctx context.Context, userDID, communityDID string) (*Membership, error)
	UpdateMembership(ctx context.Context, membership *Membership) (*Membership, error)
	ListMembers(ctx context.Context, communityDID string, limit, offset int) ([]*Membership, error)

	// Moderation (V2 feature, prepared interface)
	CreateModerationAction(ctx context.Context, action *ModerationAction) (*ModerationAction, error)
	ListModerationActions(ctx context.Context, communityDID string, limit, offset int) ([]*ModerationAction, error)

	// Statistics
	IncrementMemberCount(ctx context.Context, communityDID string) error
	DecrementMemberCount(ctx context.Context, communityDID string) error
	IncrementPostCount(ctx context.Context, communityDID string) error
}

// Service defines the interface for community business logic
// Coordinates between Repository and external services (PDS, identity, etc.)
type Service interface {
	// Community operations (write-forward pattern: Service -> PDS -> Firehose -> Consumer -> Repository)
	CreateCommunity(ctx context.Context, req CreateCommunityRequest) (*Community, error)
	GetCommunity(ctx context.Context, identifier string) (*Community, error) // identifier can be DID or handle
	UpdateCommunity(ctx context.Context, req UpdateCommunityRequest) (*Community, error)
	ListCommunities(ctx context.Context, req ListCommunitiesRequest) ([]*Community, error)
	SearchCommunities(ctx context.Context, req SearchCommunitiesRequest) ([]*Community, int, error)

	// Subscription operations (write-forward: creates record in user's PDS)
	// OAuth session is passed for DPoP authentication to the user's PDS
	SubscribeToCommunity(ctx context.Context, session *oauth.ClientSessionData, communityIdentifier string, contentVisibility int, favorite *bool) (*Subscription, error)
	UnsubscribeFromCommunity(ctx context.Context, session *oauth.ClientSessionData, communityIdentifier string) error
	GetUserSubscriptions(ctx context.Context, userDID string, limit, offset int) ([]*Subscription, error)
	GetCommunitySubscribers(ctx context.Context, communityIdentifier string, limit, offset int) ([]*Subscription, error)

	// Block operations (write-forward: creates record in user's PDS)
	// OAuth session is passed for DPoP authentication to the user's PDS
	BlockCommunity(ctx context.Context, session *oauth.ClientSessionData, communityIdentifier string) (*CommunityBlock, error)
	UnblockCommunity(ctx context.Context, session *oauth.ClientSessionData, communityIdentifier string) error
	GetBlockedCommunities(ctx context.Context, userDID string, limit, offset int) ([]*CommunityBlock, error)
	IsBlocked(ctx context.Context, userDID, communityIdentifier string) (bool, error)

	// Membership operations (indexed from firehose, reputation managed internally)
	GetMembership(ctx context.Context, userDID, communityIdentifier string) (*Membership, error)
	ListCommunityMembers(ctx context.Context, communityIdentifier string, limit, offset int) ([]*Membership, error)

	// Validation helpers
	ValidateHandle(handle string) error
	ResolveCommunityIdentifier(ctx context.Context, identifier string) (string, error) // Returns DID from handle or DID

	// Token management (for post service to use when writing to community repos)
	EnsureFreshToken(ctx context.Context, community *Community) (*Community, error)

	// Direct repository access (for post service)
	GetByDID(ctx context.Context, did string) (*Community, error)

	// CreationAllowance reports how many communities viewerDID may still create under the per-account limit.
	CreationAllowance(ctx context.Context, viewerDID string) (CreationAllowance, error)
}
