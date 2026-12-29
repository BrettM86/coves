package users

import (
	"time"
)

// User represents an atProto user tracked in the Coves AppView
// This is NOT the user's repository - that lives in the PDS
// This table only tracks metadata for efficient AppView queries
type User struct {
	CreatedAt   time.Time `json:"createdAt" db:"created_at"`
	UpdatedAt   time.Time `json:"updatedAt" db:"updated_at"`
	DID         string    `json:"did" db:"did"`
	Handle      string    `json:"handle" db:"handle"`
	PDSURL      string    `json:"pdsUrl" db:"pds_url"`
	DisplayName string    `json:"displayName,omitempty" db:"display_name"`
	Description string    `json:"description,omitempty" db:"description"`
	AvatarCID   string    `json:"avatarCid,omitempty" db:"avatar_cid"`
	BannerCID   string    `json:"bannerCid,omitempty" db:"banner_cid"`
	// Origin fields: the bridged account's fediverse address and display hints.
	Origin         string `json:"origin,omitempty" db:"origin"`
	OriginUsername string `json:"originUsername,omitempty" db:"origin_username"`
	OriginURL      string `json:"originUrl,omitempty" db:"origin_url"`
	OriginSoftware string `json:"originSoftware,omitempty" db:"origin_software"`
	// IndexSource records why the users row exists.
	IndexSource IndexSource `json:"-" db:"index_source"`
	// TermsVersion is the terms version the account accepted at signup; empty = none.
	TermsVersion string `json:"-" db:"terms_version"`
	// TermsAcceptedAt is when the account accepted TermsVersion; nil = never.
	TermsAcceptedAt *time.Time `json:"-" db:"terms_accepted_at"`
	// Aggregator is the display badge for registered aggregators and bridged
	// bots. Build views from GetByDID or GetByDIDs. Never use it for authorization.
	Aggregator bool `json:"-"`
}

// IndexSource is why a users row exists.
type IndexSource string

const (
	// IndexSourceAccount: the DID was indexed as an account (firehose identity
	// or profile, signup, login).
	IndexSourceAccount IndexSource = "account"
	// IndexSourceAuthorHydration: the DID was indexed only as the author of a
	// record.
	IndexSourceAuthorHydration IndexSource = "author_hydration"
)

// CreateUserRequest represents the input for creating a new user
type CreateUserRequest struct {
	DID    string `json:"did"`
	Handle string `json:"handle"`
	PDSURL string `json:"pdsUrl"` // User's PDS host URL
}

// RegisterAccountRequest represents the input for registering a new account on the PDS
type RegisterAccountRequest struct {
	Handle     string `json:"handle"`
	Email      string `json:"email"`
	Password   string `json:"password"`
	InviteCode string `json:"inviteCode,omitempty"`
}

// RegisterAccountResponse represents the response from PDS account creation
type RegisterAccountResponse struct {
	DID        string `json:"did"`
	Handle     string `json:"handle"`
	AccessJwt  string `json:"accessJwt"`
	RefreshJwt string `json:"refreshJwt"`
	PDSURL     string `json:"pdsUrl"`
}

// CreateHostedAccountRequest is the input to social.coves.actor.createAccount.
// EmailCode is a pointer so an omitted code (nil) differs from an empty one.
type CreateHostedAccountRequest struct {
	Handle               string  `json:"handle"`
	Email                string  `json:"email"`
	Password             string  `json:"password"`
	AcceptedTermsVersion string  `json:"acceptedTermsVersion"`
	SignupTicket         string  `json:"signupTicket"`
	EmailCode            *string `json:"emailCode"`
}

// CreateHostedAccountResponse is the output of social.coves.actor.createAccount.
type CreateHostedAccountResponse struct {
	DID    string `json:"did"`
	Handle string `json:"handle"`
}

// ProfileStats contains aggregated user statistics
// Matches the social.coves.actor.defs#profileStats lexicon
type ProfileStats struct {
	PostCount       int `json:"postCount"`
	CommentCount    int `json:"commentCount"`
	CommunityCount  int `json:"communityCount"`  // Number of communities subscribed to
	Reputation      int `json:"reputation"`      // Global reputation score (sum across communities)
	MembershipCount int `json:"membershipCount"` // Number of communities with active membership
}

// ProfileViewDetailed is the full profile response
// Matches the social.coves.actor.defs#profileViewDetailed lexicon
type ProfileViewDetailed struct {
	DID         string        `json:"did"`
	Handle      string        `json:"handle,omitempty"`
	CreatedAt   time.Time     `json:"createdAt"`
	Stats       *ProfileStats `json:"stats,omitempty"`
	DisplayName string        `json:"displayName,omitempty"`
	// Description is the user's bio.
	Description string              `json:"description,omitempty"`
	Avatar      string              `json:"avatar,omitempty"` // URL, not CID
	Banner      string              `json:"banner,omitempty"` // URL, not CID
	Viewer      *ProfileViewerState `json:"viewer,omitempty"`
	// Origin fields (bridged accounts only); empty values are omitted.
	Origin         string `json:"origin,omitempty"`
	OriginUsername string `json:"originUsername,omitempty"`
	OriginURL      string `json:"originUrl,omitempty"`
	OriginSoftware string `json:"originSoftware,omitempty"`
	Aggregator     bool   `json:"aggregator,omitempty"`
	// AccountStatus is "suspended" when another viewer reads a banned account.
	AccountStatus string `json:"accountStatus,omitempty"`
	// BanNotice is set only on a banned account's own profile.
	BanNotice *AccountBanNotice `json:"banNotice,omitempty"`
}

// AccountBanNotice tells a banned account why it is banned and, for a
// temporary ban, when the ban ends.
type AccountBanNotice struct {
	Reason    string     `json:"reason"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

// ProfileViewerState contains the authenticated viewer's relationship to this profile.
// Populated when the request is authenticated; nil for unauthenticated requests.
type ProfileViewerState struct {
	// Blocking is the AT-URI of the block record if the viewer has blocked this user.
	// nil if the viewer has not blocked this user.
	Blocking *string `json:"blocking,omitempty"`
}

// FirstSignInState is the stored first-sign-in state of one user. It is
// private UI state: no profile view or User field carries it.
type FirstSignInState struct {
	Eligible    bool
	CompletedAt *time.Time
}
