package communities

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"Coves/internal/core/blobs"
)

// communityHandlePrefix is the LEGACY community handle namespace. Communities
// created before bare handles were provisioned as c-{name}.{domain}
// (c-gardening.coves.social) and keep that handle; new communities get
// {name}.{domain} and share the instance's handle namespace with users. Names
// starting with the prefix stay reserved for both users and communities so a
// legacy handle can never be read as a different account's bare one.
// Communities bridged in from other platforms keep their source handle.
const communityHandlePrefix = "c-"

// LookupByHandle fetches a community by handle, falling back between the bare
// and the legacy communityHandlePrefix forms of the same handle.
//
// New communities and bridged ones are stored under the handle clients use and
// resolve on the first lookup. Legacy communities are stored prefixed
// (c-gardening.coves.social) while clients display and link to the prefix-free
// form, so a bare handle falls back to the prefixed row. A community renamed
// from its legacy handle to the bare one is stored bare, so an old link naming
// the prefixed handle falls back the other way. Names starting with the prefix
// are reserved, so the two forms can never name two different communities.
//
// Errors other than "not found" propagate untouched: a database outage must
// not masquerade as a missing community, and must not trigger a second query.
func LookupByHandle(ctx context.Context, repo Repository, handle string) (*Community, error) {
	handle = strings.ToLower(handle)

	community, err := repo.GetByHandle(ctx, handle)
	if err == nil {
		return community, nil
	}
	if !IsNotFound(err) {
		return nil, err
	}

	alternate, ok := alternateCommunityHandle(handle)
	if !ok {
		return nil, err
	}
	other, otherErr := repo.GetByHandle(ctx, alternate)
	if otherErr != nil {
		if IsNotFound(otherErr) {
			// Report the miss against the handle the caller actually asked for.
			return nil, err
		}
		return nil, otherErr
	}
	return other, nil
}

// LookupDIDByHandle is LookupByHandle's key-only counterpart: the same
// bare/prefixed fallback, answered without loading the community.
func LookupDIDByHandle(ctx context.Context, repo Repository, handle string) (string, error) {
	return lookupDIDByHandleWith(ctx, repo.GetDIDByHandle, handle)
}

// lookupDIDByHandleWith is LookupDIDByHandle over getDIDByHandle.
func lookupDIDByHandleWith(ctx context.Context, getDIDByHandle func(context.Context, string) (string, error), handle string) (string, error) {
	handle = strings.ToLower(handle)

	did, err := getDIDByHandle(ctx, handle)
	if err == nil {
		return did, nil
	}
	if !IsNotFound(err) {
		return "", err
	}

	alternate, ok := alternateCommunityHandle(handle)
	if !ok {
		return "", err
	}
	otherDID, otherErr := getDIDByHandle(ctx, alternate)
	if otherErr != nil {
		if IsNotFound(otherErr) {
			// Report the miss against the handle the caller actually asked for.
			return "", err
		}
		return "", otherErr
	}
	return otherDID, nil
}

// alternateCommunityHandle returns the other form of a community handle: the
// legacy c-{label} form of a bare handle, or the bare form of a prefixed one.
// A prefixed handle with nothing usable after the prefix has no alternate, and
// neither has a doubly prefixed one (c-c-gaming.coves.social): stripping it
// would land on the legacy handle of the community named gaming.
func alternateCommunityHandle(handle string) (string, bool) {
	if !strings.HasPrefix(handle, communityHandlePrefix) {
		return communityHandlePrefix + handle, true
	}
	bare := handle[len(communityHandlePrefix):]
	if strings.HasPrefix(bare, communityHandlePrefix) {
		return "", false
	}
	if dot := strings.Index(bare, "."); dot <= 0 || dot == len(bare)-1 {
		return "", false
	}
	return bare, true
}

// NameHolderLookup answers which community holds a name or handle, counting
// unhosted communities: the hosted reads (GetDIDByNameAndOrigin,
// GetDIDByHandle) skip them, but an unhosted community keeps its name.
type NameHolderLookup interface {
	GetDIDByNameAndOriginIncludingUnhosted(ctx context.Context, name, origin string) (string, error)
	GetDIDByHandleIncludingUnhosted(ctx context.Context, handle string) (string, error)
}

// LocalNameTaken reports whether a community on this instance already holds
// name: by its (name, origin) pair, by the bare handle {name}.{instanceDomain},
// or by the legacy c-{name}.{instanceDomain} handle. Community creation uses it
// to keep one community per name, and hosted sign-up uses it so a new user
// cannot take the bare handle a legacy community's name points at.
//
// An unhosted community still holds its name, so repo must also be a
// NameHolderLookup; a repo that is not one is an error, never read as free.
func LocalNameTaken(ctx context.Context, repo Repository, name, instanceDomain string) (bool, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	instanceDomain = strings.ToLower(strings.TrimSpace(instanceDomain))
	if name == "" || instanceDomain == "" {
		return false, nil
	}

	holders, ok := repo.(NameHolderLookup)
	if !ok {
		return false, fmt.Errorf("checking community name %q: the community repository cannot look up unhosted communities", name)
	}
	getDIDByNameAndOrigin := holders.GetDIDByNameAndOriginIncludingUnhosted
	getDIDByHandle := holders.GetDIDByHandleIncludingUnhosted

	_, err := getDIDByNameAndOrigin(ctx, name, instanceDomain)
	switch {
	case err == nil, IsAmbiguous(err):
		return true, nil
	case !IsNotFound(err):
		return false, fmt.Errorf("checking community name %q: %w", name, err)
	}

	// Rows indexed before the origin column existed carry no origin, so the
	// handle is the only record of the name.
	_, err = lookupDIDByHandleWith(ctx, getDIDByHandle, name+"."+instanceDomain)
	switch {
	case err == nil:
		return true, nil
	case IsNotFound(err):
		return false, nil
	default:
		return false, fmt.Errorf("checking community handle for name %q: %w", name, err)
	}
}

// Community represents a Coves community indexed from the firehose
// Communities are federated, instance-scoped forums built on atProto
type Community struct {
	CreatedAt              time.Time             `json:"createdAt" db:"created_at"`
	UpdatedAt              time.Time             `json:"updatedAt" db:"updated_at"`
	RecordURI              string                `json:"recordUri,omitempty" db:"record_uri"`
	FederatedFrom          string                `json:"federatedFrom,omitempty" db:"federated_from"`
	DisplayName            string                `json:"displayName" db:"display_name"`
	Description            string                `json:"description" db:"description"`
	PDSURL                 string                `json:"-" db:"pds_url"`
	AvatarCID              string                `json:"avatarCid,omitempty" db:"avatar_cid"`
	BannerCID              string                `json:"bannerCid,omitempty" db:"banner_cid"`
	OwnerDID               string                `json:"ownerDid" db:"owner_did"`
	CreatedByDID           string                `json:"createdByDid" db:"created_by_did"`
	HostedByDID            string                `json:"hostedByDid" db:"hosted_by_did"`
	PDSEmail               string                `json:"-" db:"pds_email"`
	PDSPassword            string                `json:"-" db:"pds_password_encrypted"`
	Name                   string                `json:"name" db:"name"`                 // Short name (e.g., "gardening")
	DisplayHandle          string                `json:"displayHandle,omitempty" db:"-"` // UI hint: !gardening@coves.social (computed, not stored)
	Origin                 string                `json:"origin,omitempty" db:"origin"`   // Instance the community lives on (hostname only); empty when unknown
	OriginURL              string                `json:"originUrl,omitempty" db:"origin_url"`
	OriginSoftware         string                `json:"originSoftware,omitempty" db:"origin_software"`
	RecordCID              string                `json:"recordCid,omitempty" db:"record_cid"`
	FederatedID            string                `json:"federatedId,omitempty" db:"federated_id"`
	PDSAccessToken         string                `json:"-" db:"pds_access_token"`
	SigningKeyPEM          string                `json:"-" db:"signing_key_encrypted"`
	ModerationType         string                `json:"moderationType,omitempty" db:"moderation_type"`
	Handle                 string                `json:"handle" db:"handle"` // Canonical atProto handle (e.g., gardening.community.coves.social)
	PDSRefreshToken        string                `json:"-" db:"pds_refresh_token"`
	Visibility             string                `json:"visibility" db:"visibility"`
	RotationKeyPEM         string                `json:"-" db:"rotation_key_encrypted"`
	DID                    string                `json:"did" db:"did"`
	ContentWarnings        []string              `json:"contentWarnings,omitempty" db:"content_warnings"`
	DescriptionFacets      []byte                `json:"descriptionFacets,omitempty" db:"description_facets"`
	PostCount              int                   `json:"postCount" db:"post_count"`
	SubscriberCount        int                   `json:"subscriberCount" db:"subscriber_count"`
	MemberCount            int                   `json:"memberCount" db:"member_count"`
	ID                     int                   `json:"id" db:"id"`
	AllowExternalDiscovery bool                  `json:"allowExternalDiscovery" db:"allow_external_discovery"`
	Viewer                 *CommunityViewerState `json:"viewer,omitempty" db:"-"`
	Status                 string                `json:"status,omitempty" db:"-"`
	// Bridged stats from the community's social.coves.community.bridgedStats
	// record; BridgedStatsAsOf is nil when the community has none.
	BridgedSubscriberCount  int        `json:"-" db:"bridged_subscriber_count"`
	BridgedPostCount        *int       `json:"-" db:"bridged_post_count"`
	BridgedCommentCount     *int       `json:"-" db:"bridged_comment_count"`
	BridgedActiveUsersMonth *int       `json:"-" db:"bridged_active_users_month"`
	BridgedStatsAsOf        *time.Time `json:"-" db:"bridged_stats_as_of"`
}

// BridgedStatsRecord is a validated social.coves.community.bridgedStats
// record. A nil count is one the home instance does not report.
type BridgedStatsRecord struct {
	Subscribers      int
	Posts            *int
	Comments         *int
	ActiveUsersMonth *int
	AsOf             time.Time
}

// BridgedStats is the bridgedStats object of a community view: the origin
// instance's own counts as a trusted bridge reported them.
type BridgedStats struct {
	Subscribers      int       `json:"subscribers"`
	Posts            *int      `json:"posts,omitempty"`
	Comments         *int      `json:"comments,omitempty"`
	ActiveUsersMonth *int      `json:"activeUsersMonth,omitempty"`
	AsOf             time.Time `json:"asOf"`
}

// CreateOption adjusts a rule Repository.Create applies to a new community.
type CreateOption int

// AllowAccountActivityForTrustedBridge skips Create's refusal of a community
// DID with account activity (ErrDIDHasAccountActivity). The community consumer
// passes it only for a trusted bridge's community.
const AllowAccountActivityForTrustedBridge CreateOption = 1

// CommunityStatusRemoved is the Status of a community under an active instance removal.
const CommunityStatusRemoved = "removed"

// BridgedStatsCollection is the record a trusted bridge writes, at rkey self,
// to report the counts a community's home instance publishes.
const BridgedStatsCollection = "social.coves.community.bridgedStats"

// RemovalReader reports whether a community is under an active instance removal.
type RemovalReader interface {
	CommunityRemoved(ctx context.Context, communityDID string) (bool, error)
}

// CommunityViewerState contains viewer-specific state for community list views.
// This is a simplified version - detailed views use the full viewerState from lexicon.
//
// Fields use *bool to represent three states:
//   - nil: State not queried (unauthenticated request)
//   - true: User has this relationship
//   - false: User does not have this relationship
type CommunityViewerState struct {
	Subscribed *bool `json:"subscribed,omitempty"`
	// ContentVisibility is the subscription's 1-5 setting, set only when subscribed.
	ContentVisibility *int `json:"contentVisibility,omitempty"`
	// Favorite is the subscription's favorite flag, set only when subscribed.
	Favorite *bool `json:"favorite,omitempty"`
	Member   *bool `json:"member,omitempty"`
	// Blocked reports whether the viewer hides this community from aggregate feeds.
	Blocked *bool `json:"blocked,omitempty"`
	// Banned and the ban fields are set only when the viewer has an active
	// ban in this community; otherwise they are omitted.
	Banned       *bool  `json:"banned,omitempty"`
	BanURI       string `json:"banUri,omitempty"`
	BanReason    string `json:"banReason,omitempty"`
	BanExpiresAt string `json:"banExpiresAt,omitempty"`
	// Role is the viewer's usable role in this community (owner or moderator).
	Role string `json:"role,omitempty"`
	// Invitation is the viewer's pending invitation to a role in this
	// community; omitted when there is none.
	Invitation *CommunityViewerInvitation `json:"invitation,omitempty"`
	// CommunityModeration lists the community moderation actions the viewer
	// may take on the community. Omitted when there are none.
	CommunityModeration []string `json:"communityModeration,omitempty"`
}

// CommunityViewerInvitation is the viewer's pending invitation as community.get
// serves it. ExpiresAt is RFC 3339 UTC.
type CommunityViewerInvitation struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	ExpiresAt string `json:"expiresAt"`
}

// CommunityView is the API view for community lists
// Based on social.coves.community.defs#communityView lexicon
type CommunityView struct {
	DID             string                `json:"did"`
	Handle          string                `json:"handle,omitempty"`
	Name            string                `json:"name"`
	DisplayName     string                `json:"displayName,omitempty"`
	DisplayHandle   string                `json:"displayHandle,omitempty"`
	Origin          string                `json:"origin,omitempty"`
	OriginURL       string                `json:"originUrl,omitempty"`
	OriginSoftware  string                `json:"originSoftware,omitempty"`
	Avatar          string                `json:"avatar,omitempty"` // URL, not CID
	Visibility      string                `json:"visibility,omitempty"`
	SubscriberCount int                   `json:"subscriberCount"`
	MemberCount     int                   `json:"memberCount"`
	PostCount       int                   `json:"postCount"`
	BridgedStats    *BridgedStats         `json:"bridgedStats,omitempty"`
	Viewer          *CommunityViewerState `json:"viewer,omitempty"`
}

// CommunityViewDetailed is the full API view for single community lookups
// Based on social.coves.community.defs#communityViewDetailed lexicon
type CommunityViewDetailed struct {
	DID                    string                `json:"did"`
	Handle                 string                `json:"handle,omitempty"`
	Name                   string                `json:"name"`
	DisplayName            string                `json:"displayName,omitempty"`
	DisplayHandle          string                `json:"displayHandle,omitempty"`
	Origin                 string                `json:"origin,omitempty"`
	OriginURL              string                `json:"originUrl,omitempty"`
	OriginSoftware         string                `json:"originSoftware,omitempty"`
	Description            string                `json:"description,omitempty"`
	DescriptionFacets      json.RawMessage       `json:"descriptionFacets,omitempty"`
	Avatar                 string                `json:"avatar,omitempty"` // URL
	Banner                 string                `json:"banner,omitempty"` // URL
	CreatedByDID           string                `json:"createdBy,omitempty"`
	HostedByDID            string                `json:"hostedBy,omitempty"`
	Visibility             string                `json:"visibility,omitempty"`
	ModerationType         string                `json:"moderationType,omitempty"`
	ContentWarnings        []string              `json:"contentWarnings,omitempty"`
	CreatedAt              time.Time             `json:"createdAt"`
	AllowExternalDiscovery bool                  `json:"allowExternalDiscovery"`
	SubscriberCount        int                   `json:"subscriberCount"`
	MemberCount            int                   `json:"memberCount"`
	PostCount              int                   `json:"postCount"`
	BridgedStats           *BridgedStats         `json:"bridgedStats,omitempty"`
	Viewer                 *CommunityViewerState `json:"viewer,omitempty"`
	Status                 string                `json:"status,omitempty"`
}

// Subscription represents a lightweight feed follow (user subscribes to see posts)
type Subscription struct {
	SubscribedAt      time.Time `json:"subscribedAt" db:"subscribed_at"`
	UserDID           string    `json:"userDid" db:"user_did"`
	CommunityDID      string    `json:"communityDid" db:"community_did"`
	RecordURI         string    `json:"recordUri,omitempty" db:"record_uri"`
	RecordCID         string    `json:"recordCid,omitempty" db:"record_cid"`
	ContentVisibility int       `json:"contentVisibility" db:"content_visibility"` // Feed slider: 1-5 (1=best content only, 5=all content)
	ID                int       `json:"id" db:"id"`
	Favorite          bool      `json:"favorite" db:"favorite"`
	// Existing is true when the viewer already had a subscription record on its PDS.
	Existing bool `json:"-" db:"-"`
}

// SubscriptionViewerState is the viewer's stored state for one subscribed community.
type SubscriptionViewerState struct {
	ContentVisibility int
	Favorite          bool
}

// CommunityBlock represents a user blocking a community
// Block records live in the user's repository (at://user_did/social.coves.community.block/{rkey})
type CommunityBlock struct {
	BlockedAt    time.Time `json:"blockedAt" db:"blocked_at"`
	UserDID      string    `json:"userDid" db:"user_did"`
	CommunityDID string    `json:"communityDid" db:"community_did"`
	RecordURI    string    `json:"recordUri,omitempty" db:"record_uri"`
	RecordCID    string    `json:"recordCid,omitempty" db:"record_cid"`
	ID           int       `json:"id" db:"id"`
}

// Membership represents active participation with reputation tracking
type Membership struct {
	JoinedAt          time.Time `json:"joinedAt" db:"joined_at"`
	LastActiveAt      time.Time `json:"lastActiveAt" db:"last_active_at"`
	UserDID           string    `json:"userDid" db:"user_did"`
	CommunityDID      string    `json:"communityDid" db:"community_did"`
	ID                int       `json:"id" db:"id"`
	ReputationScore   int       `json:"reputationScore" db:"reputation_score"`
	ContributionCount int       `json:"contributionCount" db:"contribution_count"`
	IsModerator       bool      `json:"isModerator" db:"is_moderator"`
}

// ModerationAction represents a moderation action taken against a community
type ModerationAction struct {
	CreatedAt    time.Time  `json:"createdAt" db:"created_at"`
	ExpiresAt    *time.Time `json:"expiresAt,omitempty" db:"expires_at"`
	CommunityDID string     `json:"communityDid" db:"community_did"`
	Action       string     `json:"action" db:"action"`
	Reason       string     `json:"reason,omitempty" db:"reason"`
	InstanceDID  string     `json:"instanceDid" db:"instance_did"`
	ID           int        `json:"id" db:"id"`
	Broadcast    bool       `json:"broadcast" db:"broadcast"`
}

const (
	// MaxAvatarBlobSize is the maximum decoded avatar size in bytes,
	// matching the community.profile lexicon's avatar maxSize (1MB).
	MaxAvatarBlobSize = 1_000_000
	// MaxBannerBlobSize is the maximum decoded banner size in bytes,
	// matching the community.profile lexicon's banner maxSize (2MB).
	MaxBannerBlobSize = 2_000_000
)

// CreateCommunityRequest represents input for creating a new community
type CreateCommunityRequest struct {
	Name                   string   `json:"name"`
	DisplayName            string   `json:"displayName,omitempty"`
	Description            string   `json:"description"`
	Language               string   `json:"language,omitempty"`
	Visibility             string   `json:"visibility"`
	CreatedByDID           string   `json:"createdByDid"`
	HostedByDID            string   `json:"hostedByDid"`
	AvatarBlob             []byte   `json:"avatarBlob,omitempty"`
	BannerBlob             []byte   `json:"bannerBlob,omitempty"`
	AvatarMimeType         string   `json:"avatarMimeType,omitempty"`
	BannerMimeType         string   `json:"bannerMimeType,omitempty"`
	Rules                  []string `json:"rules,omitempty"`
	Categories             []string `json:"categories,omitempty"`
	AllowExternalDiscovery bool     `json:"allowExternalDiscovery"`
}

// UpdateCommunityRequest represents input for updating community metadata
type UpdateCommunityRequest struct {
	CommunityDID           string   `json:"communityDid"`
	UpdatedByDID           string   `json:"updatedByDid"` // User making the update (for authorization)
	DisplayName            *string  `json:"displayName,omitempty"`
	Description            *string  `json:"description,omitempty"`
	AvatarBlob             []byte   `json:"avatarBlob,omitempty"`
	BannerBlob             []byte   `json:"bannerBlob,omitempty"`
	AvatarMimeType         string   `json:"avatarMimeType,omitempty"`
	BannerMimeType         string   `json:"bannerMimeType,omitempty"`
	Visibility             *string  `json:"visibility,omitempty"`
	AllowExternalDiscovery *bool    `json:"allowExternalDiscovery,omitempty"`
	ModerationType         *string  `json:"moderationType,omitempty"`
	ContentWarnings        []string `json:"contentWarnings,omitempty"`
}

// ListCommunitiesRequest represents query parameters for listing communities
type ListCommunitiesRequest struct {
	Sort          string `json:"sort,omitempty"`          // Enum: popular, active, new, alphabetical
	Visibility    string `json:"visibility,omitempty"`    // Filter: public, unlisted, private
	Category      string `json:"category,omitempty"`      // Optional: filter by category (future)
	Language      string `json:"language,omitempty"`      // Optional: filter by language (future)
	SubscriberDID string `json:"subscriberDid,omitempty"` // If set, filter to only subscribed communities
	Limit         int    `json:"limit"`                   // 1-100, default 50
	Offset        int    `json:"offset"`                  // Pagination offset
}

// Community search sorts. Relevance keeps the match tiers and orders by
// subscribers inside each; popular orders every match by subscribers.
const (
	SearchSortRelevance = "relevance"
	SearchSortPopular   = "popular"
)

// SearchCommunitiesRequest represents query parameters for searching communities
type SearchCommunitiesRequest struct {
	Query      string `json:"query"`
	Visibility string `json:"visibility,omitempty"`
	Limit      int    `json:"limit"`
	Offset     int    `json:"offset"`
	Sort       string `json:"sort,omitempty"` // SearchSortRelevance (default) or SearchSortPopular
}

// GetDisplayHandle returns the user-facing display format for a community handle
// Following Bluesky's pattern where client adds @ prefix for users, but for communities we use ! prefix
// Example: "c-gardening.coves.social" -> "!gardening@coves.social"
//
// When the community carries a validated Origin, the display handle is
// "!{Name}@{Origin}" regardless of the DNS handle's shape. That is what lets a
// bridged community whose handle is the lossy "comicstrips.lemmy-world.tdpl.io"
// render as "!comicstrips@lemmy.world". Without an origin (or without a name to
// pair it with) the handle-derived form below is the fallback.
//
// Handles various domain formats correctly:
// - "c-gaming.coves.social" -> "!gaming@coves.social"
// - "c-gaming.coves.co.uk" -> "!gaming@coves.co.uk"
// - "c-test.dev.coves.social" -> "!test@dev.coves.social"
func (c *Community) GetDisplayHandle() string {
	if origin := c.EffectiveOrigin(); origin != "" && c.Name != "" {
		return fmt.Sprintf("!%s@%s", c.Name, origin)
	}

	// Legacy native handle format without a stored name: c-{name}.{instance}.
	if !strings.HasPrefix(c.Handle, "c-") {
		log.Printf("DEBUG: GetDisplayHandle: handle %q missing c- prefix, returning raw handle", c.Handle)
		return c.Handle // Fallback for invalid format
	}

	// Remove "c-" prefix and find first dot
	afterPrefix := c.Handle[2:]
	dotIndex := strings.Index(afterPrefix, ".")
	if dotIndex == -1 {
		log.Printf("DEBUG: GetDisplayHandle: handle %q has no dot after c- prefix, returning raw handle", c.Handle)
		return c.Handle
	}

	// Edge case: "c-." would result in empty name
	if dotIndex == 0 {
		log.Printf("DEBUG: GetDisplayHandle: handle %q has empty name after c- prefix, returning raw handle", c.Handle)
		return c.Handle
	}

	name := afterPrefix[:dotIndex]
	instanceDomain := afterPrefix[dotIndex+1:]

	return fmt.Sprintf("!%s@%s", name, instanceDomain)
}

// EffectiveOrigin returns the instance a community should be addressed at in
// the name@origin form: the validated Origin column when present, otherwise
// the domain DeriveOrigin finds in the handle.
//
// Rows indexed before the origin column existed carry NULL there even though
// they are native communities whose origin is fully determined by the handle,
// and ingest drops the origin of a record it cannot verify. Deriving it here
// means API views carry an origin for native communities, so a client can
// build /c/{name} or /c/{name}@{origin} links without re-implementing the
// handle convention. A bridged community stored without an origin has no
// derivable one — its DNS handle is lossy — and gets the empty string.
func (c *Community) EffectiveOrigin() string {
	if c.Origin != "" {
		return c.Origin
	}
	return DeriveOrigin(c.Handle, c.Name, c.HostedByDID)
}

// DeriveOrigin derives a native community's origin from its handle: the
// domain of a legacy c-{name}.{domain} handle (OriginFromHandle), or the
// domain of a bare {name}.{domain} handle whose domain is the did:web the
// community is hosted by. The hostedBy match is what tells a bare native
// handle from a bridged one; ingest only admits a community whose handle sits
// under its hostedBy domain. Anything else yields the empty string.
func DeriveOrigin(handle, name, hostedByDID string) string {
	if origin := OriginFromHandle(handle); origin != "" {
		return origin
	}
	domain, ok := strings.CutPrefix(strings.ToLower(hostedByDID), "did:web:")
	if !ok || domain == "" || name == "" {
		return ""
	}
	if !strings.EqualFold(handle, name+"."+domain) {
		return ""
	}
	return domain
}

// OriginFromHandle derives the instance domain from a native community handle
// (c-{name}.{domain} -> domain). Handles without the community prefix — bridged
// communities keep their source platform's handle — yield the empty string,
// because the domain after the first label is the bridge's, not the origin's.
func OriginFromHandle(handle string) string {
	if !strings.HasPrefix(handle, communityHandlePrefix) {
		return ""
	}
	afterPrefix := handle[len(communityHandlePrefix):]
	dotIndex := strings.Index(afterPrefix, ".")
	if dotIndex <= 0 || dotIndex == len(afterPrefix)-1 {
		return ""
	}
	return afterPrefix[dotIndex+1:]
}

// GetPDSURL implements blobs.BlobOwner interface.
// Returns the community's PDS URL for blob uploads.
func (c *Community) GetPDSURL() string {
	return c.PDSURL
}

// GetPDSAccessToken implements blobs.BlobOwner interface.
// Returns the community's PDS access token for blob upload authentication.
func (c *Community) GetPDSAccessToken() string {
	return c.PDSAccessToken
}

// ToCommunityView converts a Community to a CommunityView for API responses
// Uses the avatar_small preset (192px) for list views
func (c *Community) ToCommunityView() *CommunityView {
	view := &CommunityView{
		DID:             c.DID,
		Handle:          c.Handle,
		Name:            c.Name,
		DisplayName:     c.DisplayName,
		DisplayHandle:   c.GetDisplayHandle(),
		Origin:          c.EffectiveOrigin(),
		OriginURL:       c.OriginURL,
		OriginSoftware:  c.OriginSoftware,
		Avatar:          blobs.HydrateImageURL(blobs.GetImageURLConfig(), c.PDSURL, c.DID, c.AvatarCID, "avatar_small"),
		Visibility:      c.Visibility,
		SubscriberCount: c.SubscriberCount,
		MemberCount:     c.MemberCount,
		PostCount:       c.PostCount,
		BridgedStats:    c.bridgedStats(),
		Viewer:          c.Viewer,
	}

	return view
}

// ToCommunityViewDetailed converts a Community to a CommunityViewDetailed for API responses
// Uses avatar preset (80px) for detail views and banner preset for banners
func (c *Community) ToCommunityViewDetailed() *CommunityViewDetailed {
	view := &CommunityViewDetailed{
		DID:                    c.DID,
		Handle:                 c.Handle,
		Name:                   c.Name,
		DisplayName:            c.DisplayName,
		DisplayHandle:          c.GetDisplayHandle(),
		Origin:                 c.EffectiveOrigin(),
		OriginURL:              c.OriginURL,
		OriginSoftware:         c.OriginSoftware,
		Description:            c.Description,
		Avatar:                 blobs.HydrateImageURL(blobs.GetImageURLConfig(), c.PDSURL, c.DID, c.AvatarCID, "avatar"),
		Banner:                 blobs.HydrateImageURL(blobs.GetImageURLConfig(), c.PDSURL, c.DID, c.BannerCID, "banner"),
		CreatedByDID:           c.CreatedByDID,
		HostedByDID:            c.HostedByDID,
		Visibility:             c.Visibility,
		ModerationType:         c.ModerationType,
		ContentWarnings:        c.ContentWarnings,
		CreatedAt:              c.CreatedAt,
		AllowExternalDiscovery: c.AllowExternalDiscovery,
		SubscriberCount:        c.SubscriberCount,
		MemberCount:            c.MemberCount,
		PostCount:              c.PostCount,
		BridgedStats:           c.bridgedStats(),
		Viewer:                 c.Viewer,
		Status:                 c.Status,
	}
	if hasStoredFacets(c.DescriptionFacets) {
		view.DescriptionFacets = json.RawMessage(c.DescriptionFacets)
	}
	// A removed community keeps its identity in the view; its profile and
	// bridged stats are withheld until a restore.
	if c.Status == CommunityStatusRemoved {
		view.DisplayName = ""
		view.Description = ""
		view.DescriptionFacets = nil
		view.Avatar = ""
		view.Banner = ""
		view.BridgedStats = nil
	}

	return view
}

// bridgedStats returns the view object for the community's bridged stats, or
// nil when no bridgedStats record is indexed.
func (c *Community) bridgedStats() *BridgedStats {
	if c.BridgedStatsAsOf == nil {
		return nil
	}
	return &BridgedStats{
		Subscribers:      c.BridgedSubscriberCount,
		Posts:            c.BridgedPostCount,
		Comments:         c.BridgedCommentCount,
		ActiveUsersMonth: c.BridgedActiveUsersMonth,
		AsOf:             c.BridgedStatsAsOf.UTC(),
	}
}

// hasStoredFacets reports whether stored description facets hold at least one
// facet. Rows written before ingest sanitizing can hold a JSONB `[]` or `null`,
// which the view omits rather than serving.
func hasStoredFacets(stored []byte) bool {
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, stored); err != nil {
		return len(bytes.TrimSpace(stored)) > 0
	}
	switch compacted.String() {
	case "", "[]", "null":
		return false
	}
	return true
}

// ProvisioningAccount is a community PDS account whose generated credentials
// are persisted before createAccount, so a creation that fails part-way can
// resume with the same account.
type ProvisioningAccount struct {
	CreatedAt    time.Time
	Handle       string
	Name         string
	CreatedByDID string
	HostedByDID  string
	PDSURL       string
	PDSEmail     string
	PDSPassword  string
}

// DefaultContentVisibility is the feed slider value used when a subscription
// record carries no usable contentVisibility.
const DefaultContentVisibility = 3

// ContentVisibilityFromRecord reads a subscription record's contentVisibility
// value the way the AppView indexes it: a number is truncated to an integer
// and clamped to 1-5; an absent (nil) or non-number value is
// DefaultContentVisibility.
func ContentVisibilityFromRecord(value any) int {
	var visibility int
	switch v := value.(type) {
	case nil:
		return DefaultContentVisibility
	case float64:
		visibility = int(v)
	case int:
		visibility = v
	default:
		log.Printf("WARNING: contentVisibility has unexpected type %T, using default", value)
		return DefaultContentVisibility
	}
	clamped := min(max(visibility, 1), 5)
	if clamped != visibility {
		log.Printf("WARNING: Clamped contentVisibility from %d to %d", visibility, clamped)
	}
	return clamped
}
