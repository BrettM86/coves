package communities

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	oauthclient "Coves/internal/atproto/oauth"
	"Coves/internal/atproto/pds"
	"Coves/internal/atproto/utils"
	"Coves/internal/core/blobs"
	"Coves/internal/core/media"
	"Coves/internal/validation"

	"github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/indigo/xrpc" //nolint:staticcheck // SA1019: atclient changes error formatting and URL handling; migration tracked separately
	"github.com/rivo/uniseg"
)

// Community handle validation regex (DNS-valid handle: name.community.instance.com)
// Matches standard DNS hostname format (RFC 1035)
var communityHandleRegex = regexp.MustCompile(`^([a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)+[a-zA-Z]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

// DNS label validation (RFC 1035: 1-63 chars, alphanumeric + hyphen, can't start/end with hyphen)
var dnsLabelRegex = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

// Domain validation (simplified - checks for valid DNS hostname structure)
var domainRegex = regexp.MustCompile(`^([a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)*[a-zA-Z]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

// PDSClientFactory creates PDS clients from session data.
// Used to allow injection of different auth mechanisms (OAuth for production, password for tests).
type PDSClientFactory func(ctx context.Context, session *oauth.ClientSessionData) (pds.Client, error)

type communityService struct {
	// Interfaces and pointers first (better alignment)
	repo        Repository
	provisioner *PDSAccountProvisioner
	blobService blobs.Service
	// mediaPipeline sanitizes avatar and banner bytes before upload.
	mediaPipeline *media.Pipeline

	// roles is the community role index the creator's owner role is indexed
	// into; authorizer decides who may change a community. Both come from
	// WithRoleAuthorization, and CreateCommunity and UpdateCommunity refuse to
	// run without them.
	roles      RoleRepository
	authorizer RoleAuthorizer

	// creationLimitExemption names the instance admins the creation limits do
	// not apply to (WithCreationLimitExemption).
	creationLimitExemption InstanceAdminChecker
	// creationLimits caps how many communities a new create may add
	// (WithCreationLimits). The zero value enforces no limits.
	creationLimits CreationLimits

	// OAuth client for user PDS authentication (DPoP-based)
	oauthClient      *oauthclient.OAuthClient
	pdsClientFactory PDSClientFactory // Optional, for testing. If nil, uses OAuth.

	// pdsHTTPClient is the SSRF-guarded client the token-refresh and
	// password-reauth xrpc calls go through, built ONCE at construction. Both
	// carry a live credential to fresh.PDSURL — a per-community database column —
	// so this field is what stands between a credential and an address someone
	// else chose. See newPDSHTTPClient.
	pdsHTTPClient *http.Client

	// pdsClientOptions are the SSRF options for the pds clients this service
	// builds on a community's session (the owner record's commit-returning
	// write). They carry the same hatch as pdsHTTPClient.
	pdsClientOptions []pds.ClientOption

	// Token refresh concurrency control
	// Each community gets its own mutex to prevent concurrent refresh attempts
	refreshMutexes map[string]*sync.Mutex

	// Strings
	pdsURL         string
	instanceDID    string
	instanceDomain string

	// Sync primitives last
	mapMutex sync.RWMutex // Protects refreshMutexes map itself
}

const (
	// CommunityBlockOAuthScope is the complete grant needed by the reversible
	// community-block UI. Keeping the requested and enforced token identical
	// prevents a scope rollout from accepting sessions that can block but cannot
	// unblock (or vice versa).
	CommunityBlockOAuthScope = "repo:social.coves.community.block?action=create&action=delete"

	// Maximum recommended size for mutex cache (warning threshold, not hard limit)
	// At 10,000 entries × 16 bytes = ~160KB memory (negligible overhead)
	// Map can grow larger in production - even 100,000 entries = 1.6MB is acceptable
	maxMutexCacheSize = 10000
)

// NewCommunityService creates a new community service with OAuth client for user authentication
//
// The variadic PDSClientOptions configure the SSRF posture of the token-refresh
// and password-reauth calls, and omitting them yields the GUARDED client — the
// branch a caller that forgets lands on. cmd/server passes
// PrivateHostOptions(cfg.IsDevEnv).
func NewCommunityService(
	repo Repository,
	pdsURL, instanceDID, instanceDomain string,
	provisioner *PDSAccountProvisioner,
	oauthClient *oauthclient.OAuthClient,
	blobService blobs.Service,
	pipeline *media.Pipeline,
	opts ...PDSClientOption,
) Service {
	// SECURITY: Basic validation that did:web domain matches configured instanceDomain
	// This catches honest configuration mistakes but NOT malicious code modifications
	// Full bidirectional did:web verification runs in the community consumer;
	// see docs/SECURITY_MODEL.md, Community handles and hostedBy.
	if strings.HasPrefix(instanceDID, "did:web:") {
		didDomain := strings.TrimPrefix(instanceDID, "did:web:")
		if didDomain != instanceDomain {
			log.Printf("⚠️  SECURITY WARNING: Instance DID domain (%s) doesn't match configured domain (%s)",
				didDomain, instanceDomain)
			log.Printf("    This could indicate a configuration error or potential domain spoofing attempt")
			log.Printf("    Communities will be hosted by: %s", instanceDID)
		}
	}

	cfg := &pdsClientConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	return &communityService{
		repo:             repo,
		pdsURL:           pdsURL,
		instanceDID:      instanceDID,
		instanceDomain:   instanceDomain,
		provisioner:      provisioner,
		oauthClient:      oauthClient,
		blobService:      blobService,
		mediaPipeline:    pipeline,
		pdsHTTPClient:    newPDSHTTPClient(opts...),
		pdsClientOptions: pds.PrivateHostOptions(cfg.allowPrivateHosts),
		refreshMutexes:   make(map[string]*sync.Mutex),
		roles:            cfg.roles,
		authorizer:       cfg.roleAuthorizer,

		creationLimits:         cfg.creationLimits,
		creationLimitExemption: cfg.creationLimitExemption,
	}
}

// NewCommunityServiceWithPDSFactory creates a community service with a custom PDS client factory.
// This is primarily for testing with password-based authentication.
func NewCommunityServiceWithPDSFactory(
	repo Repository,
	pdsURL, instanceDID, instanceDomain string,
	provisioner *PDSAccountProvisioner,
	factory PDSClientFactory,
	blobService blobs.Service,
	pipeline *media.Pipeline,
	opts ...PDSClientOption,
) Service {
	cfg := &pdsClientConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	return &communityService{
		repo:             repo,
		pdsURL:           pdsURL,
		instanceDID:      instanceDID,
		instanceDomain:   instanceDomain,
		provisioner:      provisioner,
		pdsClientFactory: factory,
		blobService:      blobService,
		mediaPipeline:    pipeline,
		pdsHTTPClient:    newPDSHTTPClient(opts...),
		pdsClientOptions: pds.PrivateHostOptions(cfg.allowPrivateHosts),
		refreshMutexes:   make(map[string]*sync.Mutex),
		roles:            cfg.roles,
		authorizer:       cfg.roleAuthorizer,

		creationLimits:         cfg.creationLimits,
		creationLimitExemption: cfg.creationLimitExemption,
	}
}

// getPDSClient creates a PDS client from an OAuth session.
// If a custom factory was provided (for testing), uses that.
// Otherwise, uses DPoP authentication via indigo's APIClient for proper OAuth token handling.
func (s *communityService) getPDSClient(ctx context.Context, session *oauth.ClientSessionData) (pds.Client, error) {
	// Use custom factory if provided (e.g., for testing with password auth)
	if s.pdsClientFactory != nil {
		return s.pdsClientFactory(ctx, session)
	}

	// Production path: use OAuth with DPoP
	if s.oauthClient == nil || s.oauthClient.ClientApp == nil {
		log.Printf("[OAUTH_ERROR] getPDSClient called but OAuth client is not configured - check server initialization")
		return nil, fmt.Errorf("OAuth client not configured")
	}

	client, err := pds.NewFromOAuthSession(ctx, s.oauthClient.ClientApp, session)
	if err != nil {
		return nil, fmt.Errorf("failed to create PDS client: %w", err)
	}

	return client, nil
}

// CreateCommunity creates a new community via write-forward to PDS
// V2 Flow:
// 1. Service creates PDS account for community (PDS generates signing keypair)
// 2. Service writes community profile to COMMUNITY's own repository
// 3. Firehose emits event
// 4. Consumer indexes to AppView DB
//
// V2 Architecture:
// - Community owns its own repository (at://community_did/social.coves.community.profile/self)
// - PDS manages the signing keypair (we never see it)
// - We store PDS credentials to act on behalf of the community
// - Community can migrate to other instances (future V2.1 with rotation keys)
func (s *communityService) CreateCommunity(ctx context.Context, req CreateCommunityRequest) (*Community, error) {
	if err := s.requireRoleAuthorization(); err != nil {
		return nil, err
	}

	// Apply defaults before validation
	if req.Visibility == "" {
		req.Visibility = "public"
	}

	// SECURITY: Auto-populate hostedByDID from instance configuration
	// Clients MUST NOT provide this field - it's derived from the instance receiving the request
	// This prevents malicious instances from claiming to host communities for domains they don't own
	req.HostedByDID = s.instanceDID

	// Validate request
	if err := s.validateCreateRequest(req); err != nil {
		return nil, err
	}
	avatar, banner, err := s.ingestCommunityImages(ctx, req.AvatarBlob, req.AvatarMimeType, req.BannerBlob, req.BannerMimeType)
	if err != nil {
		return nil, err
	}
	if (len(req.AvatarBlob) > 0 || len(req.BannerBlob) > 0) && s.blobService == nil {
		return nil, fmt.Errorf("blob service not configured, cannot upload community images")
	}

	// V2: Provision a real PDS account for this community, or resume the one an
	// interrupted create by the same creator already made.
	// This calls com.atproto.server.createAccount internally
	// The PDS will:
	//   1. Generate a signing keypair (stored in PDS, we never see it)
	//   2. Create a DID (did:plc:xxx)
	//   3. Return credentials (DID, tokens)
	pdsAccount, resumed, provisioningHandle, err := s.provisionOrResumeCommunityAccount(ctx, req)
	if err != nil {
		return nil, err
	}

	// Validate the atProto handle
	if validateErr := s.ValidateHandle(pdsAccount.Handle); validateErr != nil {
		return nil, fmt.Errorf("generated atProto handle is invalid: %w", validateErr)
	}

	// Build community profile record.
	//
	// Include the handle in the record: on egress-blocked stacks where the
	// consumer cannot reach the PLC directory, missing handles fall back to
	// "handle.invalid" and collide on communities.handle's UNIQUE constraint.
	//
	// This is NOT a departure from atProto's "handles are mutable, resolve them
	// from DIDs" guidance. That guidance is about trusting a STRANGER's
	// self-reported handle. This AppView provisioned the account and asked the
	// PDS for exactly this handle, so writing it states a fact this process
	// already holds. Consumers still resolve for federated communities, where
	// resolution is the only option there is.
	profile := map[string]interface{}{
		"$type":      "social.coves.community.profile",
		"name":       req.Name, // Short name for !mentions (e.g., "gaming")
		"handle":     pdsAccount.Handle,
		"origin":     s.instanceDomain, // Instance the community lives on; clients render !name@origin
		"visibility": req.Visibility,
		"hostedBy":   s.instanceDID, // V2: Instance hosts, community owns
		"createdBy":  req.CreatedByDID,
		"createdAt":  time.Now().Format(time.RFC3339),
		"federation": map[string]interface{}{
			"allowExternalDiscovery": req.AllowExternalDiscovery,
		},
	}

	// Add optional fields
	if req.DisplayName != "" {
		profile["displayName"] = req.DisplayName
	}
	if req.Description != "" {
		profile["description"] = req.Description
	}
	if len(req.Rules) > 0 {
		profile["rules"] = req.Rules
	}
	if len(req.Categories) > 0 {
		profile["categories"] = req.Categories
	}
	if req.Language != "" {
		profile["language"] = req.Language
	}

	// Track blob CIDs for storage in the community record
	var avatarCID, bannerCID string

	// Upload avatar if provided
	if len(req.AvatarBlob) > 0 {
		avatarRef, err := s.blobService.UploadBlob(ctx, pdsAccount, avatar.Data, string(avatar.Format))
		if err != nil {
			return nil, fmt.Errorf("failed to upload avatar: %w", err)
		}
		profile["avatar"] = map[string]interface{}{
			"$type":    avatarRef.Type,
			"ref":      avatarRef.Ref,
			"mimeType": avatarRef.MimeType,
			"size":     avatarRef.Size,
		}
		// Extract CID for database storage
		avatarCID = avatarRef.Ref["$link"]
	}

	// Upload banner if provided
	if len(req.BannerBlob) > 0 {
		bannerRef, err := s.blobService.UploadBlob(ctx, pdsAccount, banner.Data, string(banner.Format))
		if err != nil {
			return nil, fmt.Errorf("failed to upload banner: %w", err)
		}
		profile["banner"] = map[string]interface{}{
			"$type":    bannerRef.Type,
			"ref":      bannerRef.Ref,
			"mimeType": bannerRef.MimeType,
			"size":     bannerRef.Size,
		}
		// Extract CID for database storage
		bannerCID = bannerRef.Ref["$link"]
	}

	// V2: Write to COMMUNITY's own repository (not instance repo!)
	// Repository: at://COMMUNITY_DID/social.coves.community.profile/self
	// Authenticate using community's access token
	// A resumed account may already hold the profile from the interrupted
	// create, so it is written with putRecord, which replaces it.
	writeProfile := s.createRecordOnPDSAs
	if resumed {
		writeProfile = s.putRecordOnPDSAs
	}
	recordURI, recordCID, err := writeProfile(
		ctx,
		pdsAccount.DID, // repo = community's DID (community owns its repo!)
		"social.coves.community.profile",
		"self", // canonical rkey for profile
		profile,
		pdsAccount.AccessToken, // authenticate as the community
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create community profile record: %w", err)
	}

	// The creator's owner record follows the profile, written as the community
	// and, on a resumed account that may already hold it, with putRecord. A
	// failure fails the create; the provisioning account stays, so a retry by
	// the same creator resumes and writes it.
	ownerRole, ownerRev, err := s.writeCreatorOwnerRecord(ctx, pdsAccount, req.CreatedByDID, resumed)
	if err != nil {
		return nil, err
	}

	// Build Community object with PDS credentials AND cryptographic keys
	community := &Community{
		DID:                    pdsAccount.DID,    // Community's DID (owns the repo!)
		Handle:                 pdsAccount.Handle, // atProto handle (e.g., gaming.community.coves.social)
		Name:                   req.Name,
		Origin:                 s.instanceDomain, // What the record asserts; the firehose replay is a no-op on this row, so it must land here
		DisplayName:            req.DisplayName,
		Description:            req.Description,
		OwnerDID:               pdsAccount.DID, // V2: Community owns itself
		CreatedByDID:           req.CreatedByDID,
		HostedByDID:            req.HostedByDID,
		PDSEmail:               pdsAccount.Email,
		PDSPassword:            pdsAccount.Password,
		PDSAccessToken:         pdsAccount.AccessToken,
		PDSRefreshToken:        pdsAccount.RefreshToken,
		PDSURL:                 pdsAccount.PDSURL,
		Visibility:             req.Visibility,
		AllowExternalDiscovery: req.AllowExternalDiscovery,
		AvatarCID:              avatarCID,
		BannerCID:              bannerCID,
		MemberCount:            0,
		SubscriberCount:        0,
		CreatedAt:              time.Now(),
		UpdatedAt:              time.Now(),
		RecordURI:              recordURI,
		RecordCID:              recordCID,
		// V2: Cryptographic keys for portability (will be encrypted by repository)
		RotationKeyPEM: pdsAccount.RotationKeyPEM, // CRITICAL: Enables DID migration
		SigningKeyPEM:  pdsAccount.SigningKeyPEM,  // For atproto operations
	}

	// CRITICAL: Persist PDS credentials immediately to database
	// The Jetstream consumer indexes the community profile from the firehose,
	// possibly before this point, but it never has the PDS credentials. We must
	// store them now so we can:
	// 1. Update the community profile later (using its own credentials)
	// 2. Re-authenticate if access tokens expire
	// If this fails, the provisioning account still holds the password and a
	// retry of the same request resumes the account.
	if err := s.persistCreatedCommunity(ctx, community, provisioningHandle); err != nil {
		return nil, fmt.Errorf("failed to persist community with credentials: %w", err)
	}

	// Index the owner role now, at the commit rev that wrote it, so the creator
	// can change the community before the firehose copy of the record lands.
	// The rev gate makes the local index and that copy one roster change. A
	// resumed create whose identical put committed nothing has no rev: the
	// earlier attempt's commit reaches the firehose and indexes it under the
	// gate, and an ungated write here could resurrect an owner a newer change
	// deleted. The community and its owner record exist by this point and the
	// firehose indexes the record anyway, so a failure here is logged rather
	// than failing a create a retry could not repeat.
	if ownerRev != "" {
		if _, err := s.roles.UpsertCommunityRoleAtRev(ctx, ownerRole, ownerRev); err != nil {
			log.Printf("[COMMUNITY_CREATE] failed to index the owner role of community %s locally; the firehose will index it: %v",
				community.DID, err)
		}
	}

	return community, nil
}

// errRoleAuthorizationNotConfigured fails a create or update on a service
// built without WithRoleAuthorization closed.
var errRoleAuthorizationNotConfigured = errors.New("community role authorization is not configured")

func (s *communityService) requireRoleAuthorization() error {
	if s.roles == nil || s.authorizer == nil {
		return errRoleAuthorizationNotConfigured
	}
	return nil
}

// ownerRecordClient is the commit-reporting writes the owner record goes
// through. The concrete pds client satisfies it.
type ownerRecordClient interface {
	CreateRecordWithCommit(ctx context.Context, collection, rkey string, record any) (*pds.RecordCommit, error)
	ReplaceRecordWithCommit(ctx context.Context, collection, rkey string, record any) (*pds.RecordCommit, error)
}

// writeCreatorOwnerRecord writes the creator's owner role record into the new
// community's repo at the creator's role record key, and returns the role to
// index with the rev of the commit that wrote it. A resumed account may already
// hold the record from the interrupted create, so it is written with putRecord,
// which replaces it; when the bytes are identical the PDS commits nothing, and
// the rev is empty.
func (s *communityService) writeCreatorOwnerRecord(ctx context.Context, account *CommunityPDSAccount, creatorDID string, resumed bool) (CommunityRole, string, error) {
	createdAt := time.Now().UTC().Truncate(time.Second)
	recordKey := RoleRecordKey(creatorDID)
	record := map[string]interface{}{
		"$type":     RoleCollection,
		"subject":   creatorDID,
		"role":      RoleOwner,
		"moderator": creatorDID,
		"createdAt": createdAt.Format(time.RFC3339),
	}
	generic, err := pds.NewFromAccessToken(s.pdsURL, account.DID, account.AccessToken, s.pdsClientOptions...)
	if err != nil {
		return CommunityRole{}, "", fmt.Errorf("failed to create the community owner record: %w", err)
	}
	client, ok := generic.(ownerRecordClient)
	if !ok {
		return CommunityRole{}, "", errors.New("failed to create the community owner record: the PDS client does not report commits")
	}
	var written *pds.RecordCommit
	if resumed {
		written, err = client.ReplaceRecordWithCommit(ctx, RoleCollection, recordKey, record)
	} else {
		written, err = client.CreateRecordWithCommit(ctx, RoleCollection, recordKey, record)
	}
	// ErrNoCommit carries the accepted record's URI and CID: the record stands,
	// but there is no rev to index it at.
	if err != nil && !errors.Is(err, pds.ErrNoCommit) {
		return CommunityRole{}, "", fmt.Errorf("failed to create the community owner record: %w", err)
	}
	return CommunityRole{
		CommunityDID:    account.DID,
		SubjectDID:      creatorDID,
		Role:            RoleOwner,
		RecordKey:       recordKey,
		RecordCID:       written.CID,
		RecordCreatedAt: createdAt,
		IndexedAt:       time.Now().UTC(),
	}, written.CommitRev, nil
}

// provisionOrResumeCommunityAccount returns the PDS account for a community
// being created, whether it was resumed from an earlier interrupted create
// rather than created now, and the handle its provisioning account is stored
// under. That key can differ from the account's handle: a row written before
// communities took bare handles is keyed by the legacy c-<name> handle even
// when the account ends on <name>.<domain>.
//
// The generated credentials are saved as a provisioning account BEFORE
// createAccount. The password is generated here, so that row is enough to sign
// in to the account even if the createAccount response is lost; if the save
// fails, no account is created. A later create for the same handle by the same
// creator signs in with the saved credentials instead of creating a second
// account, which the PDS would refuse because the handle is taken.
func (s *communityService) provisionOrResumeCommunityAccount(ctx context.Context, req CreateCommunityRequest) (*CommunityPDSAccount, bool, string, error) {
	prepared, err := s.provisioner.PrepareCommunityAccount(req.Name)
	if err != nil {
		return nil, false, "", fmt.Errorf("failed to provision PDS account for community: %w", err)
	}

	pending, err := s.repo.GetProvisioningAccountByHandle(ctx, prepared.Handle)
	if errors.Is(err, ErrProvisioningAccountNotFound) {
		// A create interrupted before communities got bare handles saved its
		// account under the legacy c- handle. Resume that one (or refuse it to
		// another creator) rather than provision a second account for the name.
		pending, err = s.repo.GetProvisioningAccountByHandle(ctx, communityHandlePrefix+prepared.Handle)
	}
	if errors.Is(err, ErrProvisioningAccountNotFound) {
		// A finished create deletes its provisioning account, so a community
		// row is then all that holds the name: under the bare handle, the
		// legacy c- handle, or the (name, origin) pair.
		taken, lookupErr := LocalNameTaken(ctx, s.repo, req.Name, s.instanceDomain)
		if lookupErr != nil {
			return nil, false, "", fmt.Errorf("failed to check whether community handle %s is taken: %w", prepared.Handle, lookupErr)
		}
		if taken {
			return nil, false, "", fmt.Errorf("community %s: %w", prepared.Handle, ErrHandleTaken)
		}
		saveErr := s.saveNewProvisioningAccount(ctx, &ProvisioningAccount{
			Handle:       prepared.Handle,
			Name:         req.Name,
			CreatedByDID: req.CreatedByDID,
			HostedByDID:  req.HostedByDID,
			PDSURL:       prepared.PDSURL,
			PDSEmail:     prepared.Email,
			PDSPassword:  prepared.Password,
		})
		if errors.Is(saveErr, ErrProvisioningAccountExists) {
			// A concurrent create for the same name saved first.
			return nil, false, "", fmt.Errorf("community %s is being created: %w", prepared.Handle, ErrHandleTaken)
		}
		if saveErr != nil {
			return nil, false, "", fmt.Errorf("failed to save community provisioning account: %w", saveErr)
		}
		account, resumed, err := s.createProvisionedAccount(ctx, prepared)
		return account, resumed, prepared.Handle, err
	}
	if err != nil {
		return nil, false, "", fmt.Errorf("failed to look up community provisioning account: %w", err)
	}

	// Never resume an account another creator started: the name is taken.
	if pending.CreatedByDID != req.CreatedByDID || pending.HostedByDID != req.HostedByDID {
		return nil, false, "", fmt.Errorf("community %s is being created by another creator: %w", prepared.Handle, ErrHandleTaken)
	}

	stored := &PreparedCommunityAccount{
		Name:     req.Name,
		Handle:   pending.Handle,
		Email:    pending.PDSEmail,
		Password: pending.PDSPassword,
		PDSURL:   pending.PDSURL,
	}
	session, err := createPDSSession(ctx, s.pdsHTTPClient, pending.PDSURL, pending.PDSEmail, pending.PDSPassword)
	if errors.Is(err, errPDSSessionAuthenticationFailed) {
		// The interrupted create never made the account: make it now, with the
		// password already saved.
		account, resumed, err := s.createProvisionedAccount(ctx, stored)
		return account, resumed, pending.Handle, err
	}
	if err != nil {
		return nil, false, "", fmt.Errorf("failed to resume PDS account for community %s: %w", pending.Handle, err)
	}
	account, resumed, err := s.resumeProvisionedAccount(ctx, stored, session)
	return account, resumed, pending.Handle, err
}

// resumeProvisionedAccount returns the account a session opened with saved
// provisioning credentials, as resumed.
func (s *communityService) resumeProvisionedAccount(
	ctx context.Context, stored *PreparedCommunityAccount, session *atproto.ServerCreateSession_Output,
) (*CommunityPDSAccount, bool, error) {
	// Never overwrite a finished community. Its credentials are stored, so the
	// provisioning account is a leftover from a cleanup that failed.
	existing, err := s.repo.GetByDID(ctx, session.Did)
	switch {
	case err == nil && existing.PDSRefreshToken != "":
		s.deleteProvisioningAccount(ctx, stored.Handle)
		return nil, false, ErrCommunityAlreadyExists
	case err != nil && !errors.Is(err, ErrCommunityNotFound):
		return nil, false, fmt.Errorf("failed to check community %s for stored credentials: %w", session.Did, err)
	}

	// A reserved-name account whose session shows any handle other than its
	// bare <name>.<domain> (its placeholder, after a failed admin rename) is
	// renamed before anything is written with the handle. If the rename was
	// applied and only its response lost, the session already shows the bare
	// handle. The bare handle derives from the name: stored.Handle is the
	// provisioning row's key, and a row written before reserved names took
	// their bare handle holds the legacy c-<name> placeholder there.
	handle := session.Handle
	if needsPlaceholderRoute(stored.Name) {
		bareHandle := reservedBareHandle(stored.Name, s.instanceDomain)
		if !strings.EqualFold(handle, bareHandle) {
			if err := s.provisioner.SetReservedHandle(ctx, stored.PDSURL, session.Did, bareHandle); err != nil {
				return nil, false, fmt.Errorf("failed to resume PDS account for community %s: %w: %w", stored.Handle, ErrReservedHandleUpdateFailed, err)
			}
		}
		handle = bareHandle
	}

	return &CommunityPDSAccount{
		DID:          session.Did,
		Handle:       handle,
		Email:        stored.Email,
		Password:     stored.Password,
		AccessToken:  session.AccessJwt,
		RefreshToken: session.RefreshJwt,
		PDSURL:       stored.PDSURL,
	}, true, nil
}

// createProvisionedAccount calls createAccount with credentials already saved
// as a provisioning account, and reports whether the account was resumed
// rather than created.
//
// A refusal (a 4xx response) does not prove no account exists: the HTTP client
// retries a request whose response was lost, and an overlapping create by the
// same creator may have made the account first, so the PDS refuses because the
// handle is taken. The saved credentials are tried first; if they open a
// session the account is resumed. The provisioning account is deleted, freeing
// the name, only when the refusal is one a retry cannot change (a 4xx other
// than 408 or 429) AND the PDS rejects the saved credentials as invalid; if the
// refusal says the handle is taken, another account holds it and the error
// wraps ErrHandleTaken. Any other failure, including a 408 or 429 while an
// overlapping create may still be making the account, keeps it.
//
// An InvalidHandle refusal is the exception: no create with that handle can
// ever succeed, so no earlier attempt can have made the account. The
// provisioning account is deleted at once, without the session check, and the
// error is a validation error on the name.
func (s *communityService) createProvisionedAccount(ctx context.Context, prepared *PreparedCommunityAccount) (*CommunityPDSAccount, bool, error) {
	account, err := s.provisioner.CreatePreparedCommunityAccount(ctx, prepared)
	if err == nil {
		return account, false, nil
	}
	createErr := fmt.Errorf("failed to provision PDS account for community: %w", err)
	if errors.Is(err, ErrReservedHandleUpdateFailed) || errors.Is(err, errReservedHandleCheckFailed) {
		// Either the account exists on its placeholder handle, or the bare
		// handle could not be checked and nothing was created. The
		// provisioning account stays, and a retry resumes it.
		return nil, false, createErr
	}
	if errors.Is(err, ErrHandleTaken) {
		// Another account holds a reserved name's bare handle, so nothing was
		// created. As for a createAccount refusal, an overlapping create by
		// the same creator may have made this community's account first: the
		// saved credentials decide.
		session, sessionErr := createPDSSession(ctx, s.pdsHTTPClient, prepared.PDSURL, prepared.Email, prepared.Password)
		switch {
		case sessionErr == nil:
			return s.resumeProvisionedAccount(ctx, prepared, session)
		case errors.Is(sessionErr, errPDSSessionAuthenticationFailed):
			s.deleteProvisioningAccount(ctx, prepared.Handle)
			return nil, false, createErr
		default:
			return nil, false, fmt.Errorf("%w (checking for an existing account also failed: %w)", createErr, sessionErr)
		}
	}
	var xrpcErr *xrpc.Error
	if !errors.As(err, &xrpcErr) || xrpcErr.StatusCode < 400 || xrpcErr.StatusCode >= 500 ||
		xrpcErr.StatusCode == http.StatusRequestTimeout || xrpcErr.StatusCode == http.StatusTooManyRequests {
		return nil, false, createErr
	}
	if message, ok := invalidHandleRefusal(xrpcErr); ok {
		s.deleteProvisioningAccount(ctx, prepared.Handle)
		// The PDS InvalidHandle message is a short, user-facing reason (such
		// as "Handle too long") with no credentials or internals in it, so it
		// is forwarded as the validation message.
		if message == "" {
			return nil, false, NewValidationError("name", "is not a valid handle on this PDS")
		}
		return nil, false, NewValidationError("name", "is not a valid handle on this PDS: "+message)
	}

	session, sessionErr := createPDSSession(ctx, s.pdsHTTPClient, prepared.PDSURL, prepared.Email, prepared.Password)
	if sessionErr == nil {
		return s.resumeProvisionedAccount(ctx, prepared, session)
	}
	if errors.Is(sessionErr, errPDSSessionAuthenticationFailed) {
		s.deleteProvisioningAccount(ctx, prepared.Handle)
		if isHandleTakenRefusal(xrpcErr) {
			return nil, false, fmt.Errorf("%w: %w", ErrHandleTaken, createErr)
		}
		return nil, false, createErr
	}
	return nil, false, fmt.Errorf("%w (checking for an existing account also failed: %w)", createErr, sessionErr)
}

// isHandleTakenRefusal reports whether a createAccount refusal says another
// account already holds the handle. The reference PDS answers 400
// InvalidRequest "Handle already taken: <handle>"; HandleNotAvailable is the
// lexicon's name for the same refusal.
func isHandleTakenRefusal(xrpcErr *xrpc.Error) bool {
	var body *xrpc.XRPCError
	if !errors.As(xrpcErr.Wrapped, &body) {
		return false
	}
	return body.ErrStr == "HandleNotAvailable" ||
		(body.ErrStr == "InvalidRequest" && strings.Contains(strings.ToLower(body.Message), "handle already taken"))
}

// invalidHandleRefusal reports whether a createAccount refusal rejects the
// handle itself, and returns the PDS' reason.
func invalidHandleRefusal(xrpcErr *xrpc.Error) (string, bool) {
	var body *xrpc.XRPCError
	if !errors.As(xrpcErr.Wrapped, &body) || body.ErrStr != "InvalidHandle" {
		return "", false
	}
	return body.Message, true
}

const (
	// communityPersistTimeout bounds the final save, which runs detached from
	// the request: once the account and profile exist, a client disconnect must
	// not abandon storing their credentials.
	communityPersistTimeout = 15 * time.Second
)

// communityPersistBackoffs are the waits between attempts of the final save.
var communityPersistBackoffs = []time.Duration{100 * time.Millisecond, 400 * time.Millisecond}

// persistCreatedCommunity stores a created community with its credentials, then
// deletes its provisioning account, stored under provisioningHandle. Transient failures are retried; a refusal
// that a retry cannot change is returned at once.
func (s *communityService) persistCreatedCommunity(ctx context.Context, community *Community, provisioningHandle string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), communityPersistTimeout)
	defer cancel()

	for attempt := 0; ; attempt++ {
		err := s.createOrAttachCommunity(ctx, community)
		if err == nil {
			break
		}
		if !isRetryablePersistError(err) || attempt == len(communityPersistBackoffs) {
			return err
		}
		timer := time.NewTimer(communityPersistBackoffs[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w (retry abandoned: %w)", err, ctx.Err())
		case <-timer.C:
		}
	}

	s.deleteProvisioningAccount(ctx, provisioningHandle)
	return nil
}

// createOrAttachCommunity inserts the community row, or, when the firehose
// consumer has already indexed the profile record into a credential-less row,
// attaches the credentials to that row.
func (s *communityService) createOrAttachCommunity(ctx context.Context, community *Community) error {
	_, err := s.repo.Create(ctx, community)
	if !errors.Is(err, ErrCommunityAlreadyExists) {
		return err
	}
	attachErr := s.repo.AttachHostedCredentials(ctx, community)
	if errors.Is(attachErr, ErrCommunityCredentialsConflict) {
		// An earlier attempt whose commit acknowledgement was lost may already
		// have stored exactly these credentials.
		existing, getErr := s.repo.GetByDID(ctx, community.DID)
		if getErr != nil {
			return fmt.Errorf("failed to check the stored credentials of community %s: %w", community.DID, getErr)
		}
		if existing.HostedByDID == community.HostedByDID && existing.PDSRefreshToken == community.PDSRefreshToken {
			return nil
		}
	}
	if attachErr != nil {
		return fmt.Errorf("failed to attach credentials to the indexed community: %w", attachErr)
	}
	return nil
}

// isRetryablePersistError reports whether a failed final save may succeed if
// attempted again.
func isRetryablePersistError(err error) bool {
	return !errors.Is(err, ErrHandleTaken) &&
		!errors.Is(err, ErrDIDHasAccountActivity) &&
		!errors.Is(err, ErrCommunityCredentialsConflict) &&
		!IsValidationError(err)
}

// deleteProvisioningAccount removes a provisioning account that is no longer
// needed. A failure only leaves a stale row behind, so it is logged, by handle
// alone, rather than returned.
func (s *communityService) deleteProvisioningAccount(ctx context.Context, handle string) {
	if err := s.repo.DeleteProvisioningAccount(ctx, handle); err != nil {
		log.Printf("[COMMUNITY_CREATE] failed to delete provisioning account for %s: %v", handle, err)
	}
}

// GetCommunity retrieves a community from AppView DB
// identifier can be:
//   - DID: did:plc:xxx
//   - Scoped handle: !name@instance or name@origin (remote origins resolve
//     against the stored (name, origin) pair)
//   - Bare name: name (a community on this instance)
//   - At-identifier: @c-name.domain
//   - Canonical handle: c-name.domain
func (s *communityService) GetCommunity(ctx context.Context, identifier string) (*Community, error) {
	originalIdentifier := identifier
	identifier = strings.TrimSpace(identifier)

	if identifier == "" {
		return nil, ErrInvalidInput
	}

	// 1. DID format
	if strings.HasPrefix(identifier, "did:") {
		community, err := s.repo.GetByDID(ctx, identifier)
		if err != nil {
			return nil, fmt.Errorf("community not found for identifier %q: %w", originalIdentifier, err)
		}
		return community, nil
	}

	// 2. Scoped format: !name@instance
	if strings.HasPrefix(identifier, "!") {
		// Resolve scoped identifier to DID, then fetch
		did, err := s.resolveScopedIdentifier(ctx, identifier)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve identifier %q: %w", originalIdentifier, err)
		}
		community, err := s.repo.GetByDID(ctx, did)
		if err != nil {
			return nil, fmt.Errorf("community not found for identifier %q: %w", originalIdentifier, err)
		}
		return community, nil
	}

	// 3. At-identifier format: @handle (strip @ prefix)
	identifier = strings.TrimPrefix(identifier, "@")

	// 4. Canonical handle format: c-name.domain (also accepts the prefix-free
	// form clients display and link to). Checked only when the identifier
	// carries no "@": name@origin is scoped, whatever dots the origin has.
	if !strings.Contains(identifier, "@") && strings.Contains(identifier, ".") {
		community, err := LookupByHandle(ctx, s.repo, identifier)
		if err != nil {
			if !IsNotFound(err) {
				return nil, fmt.Errorf("failed to look up community %q: %w", originalIdentifier, err)
			}
			return nil, fmt.Errorf("community not found for identifier %q: %w", originalIdentifier, err)
		}
		return community, nil
	}

	// 5. Scoped without the "!" (name@origin) or a bare local name (name):
	// both resolve through the scoped path, then fetch by DID.
	if !strings.Contains(identifier, "@") {
		identifier = identifier + "@" + s.instanceDomain
	}
	did, err := s.resolveScopedIdentifier(ctx, identifier)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve identifier %q: %w", originalIdentifier, err)
	}
	community, err := s.repo.GetByDID(ctx, did)
	if err != nil {
		return nil, fmt.Errorf("community not found for identifier %q: %w", originalIdentifier, err)
	}
	return community, nil
}

// GetByDID retrieves a community by its DID
// Exported for use by post service when validating community references
func (s *communityService) GetByDID(ctx context.Context, did string) (*Community, error) {
	if did == "" {
		return nil, ErrInvalidInput
	}

	if !strings.HasPrefix(did, "did:") {
		return nil, NewValidationError("did", "must be a valid DID")
	}

	return s.repo.GetByDID(ctx, did)
}

// UpdateCommunity updates a community via write-forward to PDS
func (s *communityService) UpdateCommunity(ctx context.Context, req UpdateCommunityRequest) (*Community, error) {
	if err := s.requireRoleAuthorization(); err != nil {
		return nil, err
	}
	if req.CommunityDID == "" {
		return nil, NewValidationError("communityDid", "required")
	}

	if req.UpdatedByDID == "" {
		return nil, NewValidationError("updatedByDid", "required")
	}

	if err := validateUpdateRequest(req); err != nil {
		return nil, err
	}

	// Get existing community
	existing, err := s.repo.GetByDID(ctx, req.CommunityDID)
	if err != nil {
		return nil, err
	}

	// Authorization: the indexed owner, or an instance admin acting for the
	// community, BEFORE any expensive operation, so a refused caller cannot
	// upload orphaned blobs. createdBy is history, not authority.
	if _, err := s.authorizer.Authorize(ctx, existing.DID, req.UpdatedByDID, RoleOwner); err != nil {
		return nil, err
	}

	// CRITICAL: Ensure fresh PDS access token before write operation
	// Community PDS tokens expire every ~2 hours and must be refreshed
	existing, err = s.EnsureFreshToken(ctx, existing)
	if err != nil {
		return nil, fmt.Errorf("failed to ensure fresh credentials: %w", err)
	}
	currentProfile, err := s.getRecordOnPDSAs(ctx, existing.DID, "social.coves.community.profile", "self", existing.PDSAccessToken)
	if err != nil {
		return nil, fmt.Errorf("failed to update community on PDS: %w", err)
	}
	avatar, banner, err := s.ingestCommunityImages(ctx, req.AvatarBlob, req.AvatarMimeType, req.BannerBlob, req.BannerMimeType)
	if err != nil {
		return nil, err
	}
	if (len(req.AvatarBlob) > 0 || len(req.BannerBlob) > 0) && s.blobService == nil {
		return nil, fmt.Errorf("blob service not configured, cannot upload community images")
	}

	// Upload avatar if provided
	var avatarRef *blobs.BlobRef
	if len(req.AvatarBlob) > 0 {
		ref, err := s.blobService.UploadBlob(ctx, existing, avatar.Data, string(avatar.Format))
		if err != nil {
			return nil, fmt.Errorf("failed to upload avatar: %w", err)
		}
		avatarRef = ref
	}

	// Upload banner if provided
	var bannerRef *blobs.BlobRef
	if len(req.BannerBlob) > 0 {
		ref, err := s.blobService.UploadBlob(ctx, existing, banner.Data, string(banner.Format))
		if err != nil {
			return nil, fmt.Errorf("failed to upload banner: %w", err)
		}
		bannerRef = ref
	}

	// Build updated profile record (start with existing)
	profile := map[string]interface{}{
		"$type":     "social.coves.community.profile",
		"name":      existing.Name,
		"origin":    s.instanceDomain, // Re-asserted on every update: the consumer replaces the stored value from the record
		"owner":     existing.OwnerDID,
		"createdBy": existing.CreatedByDID,
		"hostedBy":  existing.HostedByDID,
		"createdAt": existing.CreatedAt.Format(time.RFC3339),
	}

	// Apply updates
	if req.DisplayName != nil {
		profile["displayName"] = *req.DisplayName
	} else {
		profile["displayName"] = existing.DisplayName
	}

	if req.Description != nil {
		profile["description"] = *req.Description
	} else {
		profile["description"] = existing.Description
	}

	if req.Visibility != nil {
		profile["visibility"] = *req.Visibility
	} else {
		profile["visibility"] = existing.Visibility
	}

	if req.AllowExternalDiscovery != nil {
		profile["federation"] = map[string]interface{}{
			"allowExternalDiscovery": *req.AllowExternalDiscovery,
		}
	} else {
		profile["federation"] = map[string]interface{}{
			"allowExternalDiscovery": existing.AllowExternalDiscovery,
		}
	}

	// Preserve moderation settings (even if empty)
	// These fields are optional but should not be erased on update
	if req.ModerationType != nil {
		profile["moderationType"] = *req.ModerationType
	} else if existing.ModerationType != "" {
		profile["moderationType"] = existing.ModerationType
	}

	// nil keeps the existing warnings; a non-nil list replaces them, and an
	// empty list clears them by omitting the field.
	if req.ContentWarnings != nil {
		if len(req.ContentWarnings) > 0 {
			profile["contentWarnings"] = req.ContentWarnings
		}
	} else if len(existing.ContentWarnings) > 0 {
		profile["contentWarnings"] = existing.ContentWarnings
	}

	// Add blob references if uploaded
	if avatarRef != nil {
		profile["avatar"] = map[string]interface{}{
			"$type":    avatarRef.Type,
			"ref":      avatarRef.Ref,
			"mimeType": avatarRef.MimeType,
			"size":     avatarRef.Size,
		}
	} else if avatar, present := currentProfile["avatar"]; present {
		profile["avatar"] = avatar
	}

	if bannerRef != nil {
		profile["banner"] = map[string]interface{}{
			"$type":    bannerRef.Type,
			"ref":      bannerRef.Ref,
			"mimeType": bannerRef.MimeType,
			"size":     bannerRef.Size,
		}
	} else if banner, present := currentProfile["banner"]; present {
		profile["banner"] = banner
	}

	// V2: Community profiles always use "self" as rkey
	// (No need to extract from URI - it's always "self" for V2 communities)

	// V2 CRITICAL FIX: Write-forward using COMMUNITY's own DID and credentials
	// Repository: at://COMMUNITY_DID/social.coves.community.profile/self
	// Authenticate as the community (not as instance!)
	if existing.PDSAccessToken == "" {
		return nil, fmt.Errorf("community %s missing PDS credentials - cannot update", existing.DID)
	}

	recordURI, recordCID, err := s.putRecordOnPDSAs(
		ctx,
		existing.DID, // repo = community's own DID (V2!)
		"social.coves.community.profile",
		"self", // V2: always "self"
		profile,
		existing.PDSAccessToken, // authenticate as the community
	)
	if err != nil {
		return nil, fmt.Errorf("failed to update community on PDS: %w", err)
	}

	// Return updated community representation
	// Actual AppView DB update happens via Jetstream consumer
	updated := *existing
	if req.DisplayName != nil {
		updated.DisplayName = *req.DisplayName
	}
	if req.Description != nil {
		updated.Description = *req.Description
	}
	if req.Visibility != nil {
		updated.Visibility = *req.Visibility
	}
	if req.AllowExternalDiscovery != nil {
		updated.AllowExternalDiscovery = *req.AllowExternalDiscovery
	}
	if req.ModerationType != nil {
		updated.ModerationType = *req.ModerationType
	}
	if req.ContentWarnings != nil {
		updated.ContentWarnings = req.ContentWarnings
	}
	updated.RecordURI = recordURI
	updated.RecordCID = recordCID
	updated.UpdatedAt = time.Now()

	return &updated, nil
}

// ingestCommunityImages checks both inputs and their processed sizes before
// either image can be uploaded or included in a community record.
func (s *communityService) ingestCommunityImages(ctx context.Context, avatarData []byte, avatarMimeType string, bannerData []byte, bannerMimeType string) (media.Result, media.Result, error) {
	if len(avatarData) > 0 {
		if avatarMimeType == "" {
			return media.Result{}, media.Result{}, fmt.Errorf("avatarMimeType is required when avatarBlob is provided")
		}
		if len(avatarData) > MaxAvatarBlobSize {
			return media.Result{}, media.Result{}, NewValidationError("avatarBlob", "avatar exceeds 1MB limit")
		}
	}
	if len(bannerData) > 0 {
		if bannerMimeType == "" {
			return media.Result{}, media.Result{}, fmt.Errorf("bannerMimeType is required when bannerBlob is provided")
		}
		if len(bannerData) > MaxBannerBlobSize {
			return media.Result{}, media.Result{}, NewValidationError("bannerBlob", "banner exceeds 2MB limit")
		}
	}
	if len(avatarData) == 0 && len(bannerData) == 0 {
		return media.Result{}, media.Result{}, nil
	}
	if s.mediaPipeline == nil {
		return media.Result{}, media.Result{}, fmt.Errorf("media pipeline not configured, cannot upload community images")
	}

	var avatar, banner media.Result
	var err error
	if len(avatarData) > 0 {
		avatar, err = s.ingestCommunityImage(ctx, avatarData, avatarMimeType, "avatarBlob", MaxAvatarBlobSize)
		if err != nil {
			return media.Result{}, media.Result{}, err
		}
	}
	if len(bannerData) > 0 {
		banner, err = s.ingestCommunityImage(ctx, bannerData, bannerMimeType, "bannerBlob", MaxBannerBlobSize)
		if err != nil {
			return media.Result{}, media.Result{}, err
		}
	}
	return avatar, banner, nil
}

func (s *communityService) ingestCommunityImage(ctx context.Context, data []byte, declaredMimeType, field string, limit int) (media.Result, error) {
	result, err := s.mediaPipeline.Ingest(ctx, media.Input{
		Data: data, DeclaredContentType: declaredMimeType,
		Accept: []media.Format{media.FormatJPEG, media.FormatPNG, media.FormatWebP},
	})
	if err != nil {
		var mediaError *media.Error
		if errors.As(err, &mediaError) {
			return media.Result{}, NewValidationError(field, "invalid image")
		}
		return media.Result{}, fmt.Errorf("processing %s: %w", field, err)
	}
	if len(result.Data) > limit {
		if field == "avatarBlob" {
			return media.Result{}, NewValidationError(field, "avatar exceeds 1MB limit")
		}
		return media.Result{}, NewValidationError(field, "banner exceeds 2MB limit")
	}
	return result, nil
}

// MediaPipeline returns the pipeline that sanitizes avatar and banner bytes.
func (s *communityService) MediaPipeline() *media.Pipeline { return s.mediaPipeline }

// getOrCreateRefreshMutex returns a mutex for the given community DID
// Thread-safe with read-lock fast path for existing entries
// SAFETY: Does NOT evict entries to avoid race condition where:
//  1. Thread A holds mutex for community-123
//  2. Thread B evicts community-123 from map
//  3. Thread C creates NEW mutex for community-123
//  4. Now two threads can refresh community-123 concurrently (mutex defeated!)
func (s *communityService) getOrCreateRefreshMutex(did string) *sync.Mutex {
	// Fast path: check if mutex already exists (read lock)
	s.mapMutex.RLock()
	mutex, exists := s.refreshMutexes[did]
	s.mapMutex.RUnlock()

	if exists {
		return mutex
	}

	// Slow path: create new mutex (write lock)
	s.mapMutex.Lock()
	defer s.mapMutex.Unlock()

	// Double-check after acquiring write lock (another goroutine might have created it)
	mutex, exists = s.refreshMutexes[did]
	if exists {
		return mutex
	}

	// Create new mutex
	mutex = &sync.Mutex{}
	s.refreshMutexes[did] = mutex

	// SAFETY: No eviction to prevent race condition
	// Map will grow beyond maxMutexCacheSize but this is safer than evicting in-use mutexes
	if len(s.refreshMutexes) > maxMutexCacheSize {
		memoryKB := len(s.refreshMutexes) * 16 / 1024
		log.Printf("[TOKEN-REFRESH] WARN: Mutex cache size (%d) exceeds recommended limit (%d) - this is safe but may indicate high community churn. Memory usage: ~%d KB",
			len(s.refreshMutexes), maxMutexCacheSize, memoryKB)
	}

	return mutex
}

// ensureFreshToken checks if a community's access token needs refresh and updates if needed
// Returns updated community with fresh credentials (or original if no refresh needed)
// Thread-safe: Uses per-community mutex to prevent concurrent refresh attempts
// EnsureFreshToken ensures the community's PDS access token is valid
// Exported for use by post service when writing posts to community repos
func (s *communityService) EnsureFreshToken(ctx context.Context, community *Community) (*Community, error) {
	// Get or create mutex for this specific community DID
	mutex := s.getOrCreateRefreshMutex(community.DID)

	// Lock for this specific community (allows other communities to refresh concurrently)
	mutex.Lock()
	defer mutex.Unlock()

	// Re-fetch community from DB (another goroutine might have already refreshed it)
	fresh, err := s.repo.GetByDID(ctx, community.DID)
	if err != nil {
		return nil, fmt.Errorf("failed to re-fetch community: %w", err)
	}

	// Check if token needs refresh (5-minute buffer before expiration)
	needsRefresh, err := NeedsRefresh(fresh.PDSAccessToken)
	if err != nil {
		log.Printf("[TOKEN-REFRESH] Community: %s, Event: token_parse_failed, Error: %v", fresh.DID, err)
		return nil, fmt.Errorf("failed to check token expiration: %w", err)
	}

	if !needsRefresh {
		// Token still valid, no refresh needed
		return fresh, nil
	}

	log.Printf("[TOKEN-REFRESH] Community: %s, Event: token_refresh_started, Message: Access token expiring soon", fresh.DID)

	// Attempt token refresh using refresh token
	newAccessToken, newRefreshToken, err := refreshPDSToken(ctx, s.pdsHTTPClient, fresh.PDSURL, fresh.PDSRefreshToken)
	if err != nil {
		// Check if refresh token expired (need password fallback)
		// Match both "ExpiredToken" and "Token has expired" error messages
		if strings.Contains(strings.ToLower(err.Error()), "expired") {
			log.Printf("[TOKEN-REFRESH] Community: %s, Event: refresh_token_expired, Message: Re-authenticating with password", fresh.DID)

			// Fallback: Re-authenticate with stored password
			newAccessToken, newRefreshToken, err = reauthenticateWithPassword(
				ctx,
				s.pdsHTTPClient,
				fresh.PDSURL,
				fresh.PDSEmail,
				fresh.PDSPassword, // Retrieved decrypted from DB
			)
			if err != nil {
				log.Printf("[TOKEN-REFRESH] Community: %s, Event: password_auth_failed, Error: %v", fresh.DID, err)
				return nil, fmt.Errorf("failed to re-authenticate community: %w", err)
			}

			log.Printf("[TOKEN-REFRESH] Community: %s, Event: password_fallback_success, Message: Re-authenticated after refresh token expiry", fresh.DID)
		} else {
			log.Printf("[TOKEN-REFRESH] Community: %s, Event: refresh_failed, Error: %v", fresh.DID, err)
			return nil, fmt.Errorf("failed to refresh token: %w", err)
		}
	}

	// CRITICAL: Update database with new tokens immediately
	// Refresh tokens are SINGLE-USE - old one is now invalid
	// Use retry logic to handle transient DB failures
	// The persist ignores caller cancellation: once the PDS has rotated the
	// single-use refresh token, abandoning the write would lock the community out.
	persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelPersist()

	const maxRetries = 3
	var updateErr error
persistLoop:
	for attempt := 0; attempt < maxRetries; attempt++ {
		updateErr = s.repo.UpdateCredentials(persistCtx, fresh.DID, newAccessToken, newRefreshToken)
		if updateErr == nil {
			break // Success
		}

		log.Printf("[TOKEN-REFRESH] Community: %s, Event: db_update_retry, Attempt: %d/%d, Error: %v",
			fresh.DID, attempt+1, maxRetries, updateErr)

		if attempt < maxRetries-1 {
			// Exponential backoff: 100ms, 200ms, 400ms
			backoff := time.Duration(1<<attempt) * 100 * time.Millisecond
			timer := time.NewTimer(backoff)
			select {
			case <-timer.C:
			case <-persistCtx.Done():
				timer.Stop()
				break persistLoop
			}
		}
	}

	if updateErr != nil {
		// CRITICAL: Community is now locked out - old refresh token invalid, new one not saved
		log.Printf("[TOKEN-REFRESH] CRITICAL: Community %s LOCKED OUT - failed to persist credentials after %d retries: %v",
			fresh.DID, maxRetries, updateErr)
		// TODO: Send alert to monitoring system (add in Beta)
		return nil, fmt.Errorf("failed to persist refreshed credentials after %d retries (COMMUNITY LOCKED OUT): %w",
			maxRetries, updateErr)
	}

	// Return updated community object with fresh tokens
	updatedCommunity := *fresh
	updatedCommunity.PDSAccessToken = newAccessToken
	updatedCommunity.PDSRefreshToken = newRefreshToken

	log.Printf("[TOKEN-REFRESH] Community: %s, Event: token_refreshed, Message: Access token refreshed successfully", fresh.DID)

	return &updatedCommunity, nil
}

// ListCommunities queries AppView DB for communities with filters
func (s *communityService) ListCommunities(ctx context.Context, req ListCommunitiesRequest) ([]*Community, error) {
	// Set defaults
	if req.Limit <= 0 || req.Limit > 100 {
		req.Limit = 50
	}

	return s.repo.List(ctx, req)
}

// SearchCommunities performs fuzzy search in AppView DB
func (s *communityService) SearchCommunities(ctx context.Context, req SearchCommunitiesRequest) ([]*Community, int, error) {
	if req.Query == "" {
		return nil, 0, NewValidationError("query", "search query is required")
	}

	// Set defaults
	if req.Limit <= 0 || req.Limit > 100 {
		req.Limit = 50
	}

	return s.repo.Search(ctx, req)
}

// SubscribeToCommunity creates a subscription via write-forward to PDS
// Uses OAuth session with DPoP authentication for secure PDS communication
func (s *communityService) SubscribeToCommunity(ctx context.Context, session *oauth.ClientSessionData, communityIdentifier string, contentVisibility int, favorite *bool) (*Subscription, error) {
	if session == nil {
		return nil, NewValidationError("session", "required")
	}

	userDID := session.AccountDID.String()

	// 0 means "omitted" (only the handler produces it). Out-of-range values
	// that reach the service anyway are treated as the default.
	supplied := contentVisibility != 0
	if contentVisibility <= 0 || contentVisibility > 5 {
		contentVisibility = DefaultContentVisibility
	}

	// Resolve community identifier to DID
	communityDID, err := s.ResolveCommunityIdentifier(ctx, communityIdentifier)
	if err != nil {
		return nil, fmt.Errorf("subscribe: %w", err)
	}

	// Verify community exists
	community, err := s.repo.GetByDID(ctx, communityDID)
	if err != nil {
		return nil, err
	}

	// Check visibility - can't subscribe to private communities without invitation (TODO)
	if community.Visibility == "private" {
		return nil, ErrUnauthorized
	}

	// A community under an instance removal takes no new subscriptions;
	// existing subscription rows are left in place.
	if community.Status == CommunityStatusRemoved {
		return nil, ErrCommunityRemoved
	}

	// Create PDS client for this session (DPoP authentication)
	pdsClient, err := s.getPDSClient(ctx, session)
	if err != nil {
		return nil, fmt.Errorf("failed to create PDS client: %w", err)
	}

	// The existing-record decision reads the viewer's own PDS, never the
	// index: the index lags the firehose, so a repeated subscribe would
	// otherwise create a second record.
	existing, err := findSubscriptionRecord(ctx, pdsClient, communityDID)
	if err != nil {
		if pds.IsAuthError(err) {
			return nil, fmt.Errorf("%w: %w", ErrUnauthorized, err)
		}
		return nil, fmt.Errorf("failed to list subscriptions on PDS: %w", err)
	}

	if existing != nil {
		return subscribeExisting(ctx, pdsClient, existing, userDID, communityDID, contentVisibility, supplied, favorite)
	}

	// Generate TID for record key
	tid := syntax.NewTIDNow(0)

	// Build subscription record
	// CRITICAL: Collection is social.coves.community.subscription (RECORD TYPE), not social.coves.community.subscribe (XRPC procedure)
	// This record will be created in the USER's repository: at://user_did/social.coves.community.subscription/{tid}
	// Following atProto conventions, we use "subject" field to reference the community
	subRecord := map[string]interface{}{
		"$type":             "social.coves.community.subscription",
		"subject":           communityDID, // atProto convention: "subject" for entity references
		"createdAt":         time.Now().Format(time.RFC3339),
		"contentVisibility": contentVisibility,
	}
	if favorite != nil {
		subRecord["favorite"] = *favorite
	}

	// Write-forward: create subscription record in user's repo using DPoP-authenticated client
	recordURI, recordCID, err := pdsClient.CreateRecord(ctx, "social.coves.community.subscription", tid.String(), subRecord)
	if err != nil {
		if pds.IsAuthError(err) {
			return nil, fmt.Errorf("%w: %w", ErrUnauthorized, err)
		}
		return nil, fmt.Errorf("failed to create subscription on PDS: %w", err)
	}

	// Return subscription representation
	subscription := &Subscription{
		UserDID:           userDID,
		CommunityDID:      communityDID,
		ContentVisibility: contentVisibility,
		SubscribedAt:      time.Now(),
		RecordURI:         recordURI,
		RecordCID:         recordCID,
		Favorite:          favorite != nil && *favorite,
	}

	return subscription, nil
}

// subscriptionRecord is a subscription record listed from the viewer's PDS.
type subscriptionRecord struct {
	entry pds.RecordEntry
	rkey  string
}

// maxSubscriptionListPages caps how many listRecords pages (of 100) the
// subscribe path reads, so a PDS that never ends its cursor cannot keep the
// request paging.
const maxSubscriptionListPages = 50

// findSubscriptionRecord lists every social.coves.community.subscription
// record on the viewer's PDS and returns the one whose subject is
// communityDID. Of several (legacy duplicates), the greatest rkey (newest TID)
// wins. Returns nil when none matches. Hitting maxSubscriptionListPages is an
// error even after a match: the newest matching rkey could be on a later page.
func findSubscriptionRecord(ctx context.Context, pdsClient pds.Client, communityDID string) (*subscriptionRecord, error) {
	var match *subscriptionRecord
	cursor := ""
	for range maxSubscriptionListPages {
		page, err := pdsClient.ListRecords(ctx, "social.coves.community.subscription", 100, cursor)
		if err != nil {
			return nil, err
		}
		for _, entry := range page.Records {
			if subject, _ := entry.Value["subject"].(string); subject != communityDID {
				continue
			}
			uri, parseErr := syntax.ParseATURI(entry.URI)
			if parseErr != nil {
				continue
			}
			rkey := uri.RecordKey().String()
			if match == nil || rkey > match.rkey {
				match = &subscriptionRecord{entry: entry, rkey: rkey}
			}
		}
		if page.Cursor == "" || page.Cursor == cursor {
			return match, nil
		}
		cursor = page.Cursor
	}
	return nil, fmt.Errorf("subscription listing did not end within %d pages", maxSubscriptionListPages)
}

// maxSubscriptionRewriteAttempts bounds how many swap-guarded putRecord calls
// one subscribe makes when another writer keeps changing the record between
// our listing and our write. Past it the call reports ErrSubscriptionConflict.
const maxSubscriptionRewriteAttempts = 3

// subscribeExisting handles subscribe when the viewer's PDS already holds a
// subscription record for the community. Any supplied setting (contentVisibility
// when contentVisibilitySupplied, favorite when non-nil) rewrites the record in
// place; each omitted setting is carried over from the listed record. With
// nothing supplied it writes nothing and reports the listed record.
//
// The rewrite is guarded by the listed record's CID (swapRecord). When another
// writer changed the record first, it re-lists and rebuilds from the fresh
// record with the same rkey, up to maxSubscriptionRewriteAttempts; a record
// gone or replaced by a different rkey on re-list, or attempts exhausted, is
// ErrSubscriptionConflict.
func subscribeExisting(ctx context.Context, pdsClient pds.Client, existing *subscriptionRecord, userDID, communityDID string, contentVisibility int, contentVisibilitySupplied bool, favorite *bool) (*Subscription, error) {
	for attempt := 1; ; attempt++ {
		effectiveVisibility := contentVisibility
		if !contentVisibilitySupplied {
			effectiveVisibility = ContentVisibilityFromRecord(existing.entry.Value["contentVisibility"])
		}
		listedFavorite, listedHasFavorite := existing.entry.Value["favorite"].(bool)
		effectiveFavorite := listedFavorite
		if favorite != nil {
			effectiveFavorite = *favorite
		}

		subscription := &Subscription{
			UserDID:           userDID,
			CommunityDID:      communityDID,
			SubscribedAt:      time.Now(),
			RecordURI:         existing.entry.URI,
			RecordCID:         existing.entry.CID,
			Existing:          true,
			ContentVisibility: effectiveVisibility,
			Favorite:          effectiveFavorite,
		}
		if !contentVisibilitySupplied && favorite == nil {
			return subscription, nil
		}

		createdAt, ok := existing.entry.Value["createdAt"].(string)
		if !ok {
			createdAt = time.Now().Format(time.RFC3339)
		}
		record := map[string]interface{}{
			"$type":             "social.coves.community.subscription",
			"subject":           communityDID,
			"createdAt":         createdAt,
			"contentVisibility": effectiveVisibility,
		}
		if favorite != nil || listedHasFavorite {
			record["favorite"] = effectiveFavorite
		}
		_, recordCID, err := pdsClient.PutRecord(ctx, "social.coves.community.subscription", existing.rkey, record, existing.entry.CID)
		if err == nil {
			subscription.RecordCID = recordCID
			return subscription, nil
		}
		if pds.IsAuthError(err) {
			return nil, fmt.Errorf("%w: %w", ErrUnauthorized, err)
		}
		if !errors.Is(err, pds.ErrSwapConflict) {
			return nil, fmt.Errorf("failed to update subscription on PDS: %w", err)
		}
		if attempt == maxSubscriptionRewriteAttempts {
			return nil, fmt.Errorf("%w: rewrite lost the swap %d times: %w", ErrSubscriptionConflict, attempt, err)
		}

		targetRkey := existing.rkey
		existing, err = findSubscriptionRecord(ctx, pdsClient, communityDID)
		if err != nil {
			if pds.IsAuthError(err) {
				return nil, fmt.Errorf("%w: %w", ErrUnauthorized, err)
			}
			return nil, fmt.Errorf("failed to re-list subscriptions on PDS: %w", err)
		}
		if existing == nil {
			return nil, fmt.Errorf("%w: subscription record removed during rewrite", ErrSubscriptionConflict)
		}
		if existing.rkey != targetRkey {
			return nil, fmt.Errorf("%w: subscription record replaced during rewrite", ErrSubscriptionConflict)
		}
	}
}

// UnsubscribeFromCommunity removes a subscription via PDS delete
// Uses OAuth session with DPoP authentication for secure PDS communication
func (s *communityService) UnsubscribeFromCommunity(ctx context.Context, session *oauth.ClientSessionData, communityIdentifier string) error {
	if session == nil {
		return NewValidationError("session", "required")
	}

	userDID := session.AccountDID.String()

	// Resolve community identifier
	communityDID, err := s.ResolveCommunityIdentifier(ctx, communityIdentifier)
	if err != nil {
		return fmt.Errorf("unsubscribe: %w", err)
	}

	// Get the subscription from AppView to find the record key
	subscription, err := s.repo.GetSubscription(ctx, userDID, communityDID)
	if err != nil {
		return err
	}

	// Extract rkey from record URI (at://did/collection/rkey)
	rkey := utils.ExtractRKeyFromURI(subscription.RecordURI)
	if rkey == "" {
		return fmt.Errorf("invalid subscription record URI")
	}

	// Create PDS client for this session (DPoP authentication)
	pdsClient, err := s.getPDSClient(ctx, session)
	if err != nil {
		return fmt.Errorf("failed to create PDS client: %w", err)
	}

	// Write-forward: delete record from PDS using DPoP-authenticated client
	// CRITICAL: Delete from social.coves.community.subscription (RECORD TYPE), not social.coves.community.unsubscribe
	if err := pdsClient.DeleteRecord(ctx, "social.coves.community.subscription", rkey); err != nil {
		if pds.IsAuthError(err) {
			return fmt.Errorf("%w: %w", ErrUnauthorized, err)
		}
		return fmt.Errorf("failed to delete subscription on PDS: %w", err)
	}

	return nil
}

// GetUserSubscriptions queries AppView DB for user's subscriptions
func (s *communityService) GetUserSubscriptions(ctx context.Context, userDID string, limit, offset int) ([]*Subscription, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	return s.repo.ListSubscriptions(ctx, userDID, limit, offset)
}

// GetCommunitySubscribers queries AppView DB for community subscribers
func (s *communityService) GetCommunitySubscribers(ctx context.Context, communityIdentifier string, limit, offset int) ([]*Subscription, error) {
	communityDID, err := s.ResolveCommunityIdentifier(ctx, communityIdentifier)
	if err != nil {
		return nil, err
	}

	if limit <= 0 || limit > 100 {
		limit = 50
	}

	return s.repo.ListSubscribers(ctx, communityDID, limit, offset)
}

// GetMembership retrieves membership info from AppView DB
func (s *communityService) GetMembership(ctx context.Context, userDID, communityIdentifier string) (*Membership, error) {
	communityDID, err := s.ResolveCommunityIdentifier(ctx, communityIdentifier)
	if err != nil {
		return nil, err
	}

	return s.repo.GetMembership(ctx, userDID, communityDID)
}

// ListCommunityMembers queries AppView DB for members
func (s *communityService) ListCommunityMembers(ctx context.Context, communityIdentifier string, limit, offset int) ([]*Membership, error) {
	communityDID, err := s.ResolveCommunityIdentifier(ctx, communityIdentifier)
	if err != nil {
		return nil, err
	}

	if limit <= 0 || limit > 100 {
		limit = 50
	}

	return s.repo.ListMembers(ctx, communityDID, limit, offset)
}

// BlockCommunity blocks a community via write-forward to PDS
// Uses OAuth session with DPoP authentication for secure PDS communication
func (s *communityService) BlockCommunity(ctx context.Context, session *oauth.ClientSessionData, communityIdentifier string) (*CommunityBlock, error) {
	if session == nil {
		return nil, NewValidationError("session", "required")
	}
	if !hasCommunityBlockOAuthScope(session) {
		return nil, ErrCommunityBlockScopeRequired
	}

	userDID := session.AccountDID.String()

	// Resolve community identifier (also verifies community exists)
	communityDID, err := s.ResolveCommunityIdentifier(ctx, communityIdentifier)
	if err != nil {
		return nil, fmt.Errorf("block: %w", err)
	}

	// Create PDS client for this session (DPoP authentication)
	pdsClient, err := s.getPDSClient(ctx, session)
	if err != nil {
		return nil, fmt.Errorf("block: failed to create PDS client: %w", err)
	}

	// Generate TID for record key
	tid := syntax.NewTIDNow(0)

	// Build block record
	// CRITICAL: Collection is social.coves.community.block (RECORD TYPE)
	// This record will be created in the USER's repository: at://user_did/social.coves.community.block/{tid}
	// Following atProto conventions and Bluesky's app.bsky.graph.block pattern
	blockRecord := map[string]interface{}{
		"$type":     "social.coves.community.block",
		"subject":   communityDID, // DID of community being blocked
		"createdAt": time.Now().Format(time.RFC3339),
	}

	// Write-forward: create block record in user's repo using DPoP-authenticated client
	// Note: We don't check for existing blocks first because:
	// 1. The PDS may reject duplicates (depending on implementation)
	// 2. The repository layer handles idempotency with ON CONFLICT DO NOTHING
	// 3. This avoids a race condition where two concurrent requests both pass the check
	recordURI, recordCID, err := pdsClient.CreateRecord(ctx, "social.coves.community.block", tid.String(), blockRecord)
	if err != nil {
		// Check for auth errors first
		if pds.IsAuthError(err) {
			return nil, fmt.Errorf("%w: %w", ErrUnauthorized, err)
		}

		// Check if this is a duplicate/conflict error from PDS
		if pds.IsConflictError(err) {
			// Fetch and return existing block from our indexed view
			existingBlock, getErr := s.repo.GetBlock(ctx, userDID, communityDID)
			if getErr == nil {
				// Block exists in our index - return it
				return existingBlock, nil
			}
			// Only treat as "already exists" if the error is ErrBlockNotFound (race condition)
			// Any other error (DB outage, connection failure, etc.) should bubble up
			if errors.Is(getErr, ErrBlockNotFound) {
				// Race condition: PDS has the block but Jetstream hasn't indexed it yet
				// Return typed conflict error so handler can return 409 instead of 500
				// This is normal in eventually-consistent systems
				return nil, ErrBlockAlreadyExists
			}
			// Real datastore error - bubble it up so operators see the failure
			return nil, fmt.Errorf("PDS reported duplicate block but failed to fetch from index: %w", getErr)
		}
		return nil, fmt.Errorf("failed to create block on PDS: %w", err)
	}

	// Return block representation
	block := &CommunityBlock{
		UserDID:      userDID,
		CommunityDID: communityDID,
		BlockedAt:    time.Now(),
		RecordURI:    recordURI,
		RecordCID:    recordCID,
	}

	return block, nil
}

// UnblockCommunity removes a block via PDS delete
// Uses OAuth session with DPoP authentication for secure PDS communication
func (s *communityService) UnblockCommunity(ctx context.Context, session *oauth.ClientSessionData, communityIdentifier string) error {
	if session == nil {
		return NewValidationError("session", "required")
	}
	if !hasCommunityBlockOAuthScope(session) {
		return ErrCommunityBlockScopeRequired
	}

	userDID := session.AccountDID.String()

	// Resolve community identifier
	communityDID, err := s.ResolveCommunityIdentifier(ctx, communityIdentifier)
	if err != nil {
		return fmt.Errorf("unblock: %w", err)
	}

	// Get the block from AppView to find the record key
	block, err := s.repo.GetBlock(ctx, userDID, communityDID)
	if err != nil {
		return err
	}

	// Extract rkey from record URI (at://did/collection/rkey)
	rkey := utils.ExtractRKeyFromURI(block.RecordURI)
	if rkey == "" {
		return fmt.Errorf("invalid block record URI")
	}

	// Create PDS client for this session (DPoP authentication)
	pdsClient, err := s.getPDSClient(ctx, session)
	if err != nil {
		return fmt.Errorf("failed to create PDS client: %w", err)
	}

	// Write-forward: delete record from PDS using DPoP-authenticated client
	if err := pdsClient.DeleteRecord(ctx, "social.coves.community.block", rkey); err != nil {
		if pds.IsAuthError(err) {
			return fmt.Errorf("%w: %w", ErrUnauthorized, err)
		}
		return fmt.Errorf("failed to delete block on PDS: %w", err)
	}

	return nil
}

// hasCommunityBlockOAuthScope distinguishes sessions minted before community
// blocking was added from a PDS authorization failure. OAuth scope tokens are
// opaque strings, so the grant must match exactly rather than by substring.
func hasCommunityBlockOAuthScope(session *oauth.ClientSessionData) bool {
	if session == nil {
		return false
	}
	for _, scope := range session.Scopes {
		if scope == CommunityBlockOAuthScope {
			return true
		}
	}
	return false
}

// GetBlockedCommunities queries AppView DB for user's blocks
func (s *communityService) GetBlockedCommunities(ctx context.Context, userDID string, limit, offset int) ([]*CommunityBlock, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	return s.repo.ListBlockedCommunities(ctx, userDID, limit, offset)
}

// IsBlocked checks if a user has blocked a community
func (s *communityService) IsBlocked(ctx context.Context, userDID, communityIdentifier string) (bool, error) {
	communityDID, err := s.ResolveCommunityIdentifier(ctx, communityIdentifier)
	if err != nil {
		return false, err
	}

	return s.repo.IsBlocked(ctx, userDID, communityDID)
}

// ValidateHandle checks whether handle satisfies the community handle rules.
func ValidateHandle(handle string) error {
	if handle == "" {
		return NewValidationError("handle", "required")
	}

	if !communityHandleRegex.MatchString(handle) {
		return ErrInvalidHandle
	}

	return nil
}

// ValidateHandle checks if a community handle is valid
func (s *communityService) ValidateHandle(handle string) error {
	return ValidateHandle(handle)
}

// ResolveCommunityIdentifier converts a community identifier to a DID
// Following Bluesky's pattern with Coves extensions:
//
// Accepts (like Bluesky's at-identifier):
//  1. DID: did:plc:abc123 (pass through)
//  2. Canonical handle: gardening.community.coves.social (atProto standard)
//  3. At-identifier: @gardening.community.coves.social (strip @ prefix)
//
// Coves-specific extensions:
//  4. Scoped format: !gardening@coves.social (parse and resolve)
//  5. Prefix-free scoped format: gardening@coves.social, comicstrips@lemmy.world
//     (a remote origin resolves against the stored (name, origin) pair)
//  6. Bare name: gardening (a community on this instance)
//
// Returns: DID string
func (s *communityService) ResolveCommunityIdentifier(ctx context.Context, identifier string) (string, error) {
	identifier = strings.TrimSpace(identifier)

	if identifier == "" {
		return "", ErrInvalidInput
	}

	// 1. DID - verify it exists and return (Bluesky standard)
	if strings.HasPrefix(identifier, "did:") {
		exists, err := s.repo.ExistsByDID(ctx, identifier)
		if err != nil {
			return "", fmt.Errorf("failed to verify community DID %s: %w", identifier, err)
		}
		if !exists {
			return "", fmt.Errorf("community not found for DID %s: %w", identifier, ErrCommunityNotFound)
		}
		return identifier, nil
	}

	// 2. Scoped format: !name@instance (Coves-specific)
	if strings.HasPrefix(identifier, "!") {
		return s.resolveScopedIdentifier(ctx, identifier)
	}

	// 3. At-identifier format: @handle (Bluesky standard - strip @ prefix)
	identifier = strings.TrimPrefix(identifier, "@")

	// 4. Prefix-free scoped format: name@origin (what web URLs carry)
	if strings.Contains(identifier, "@") {
		return s.resolveScopedIdentifier(ctx, identifier)
	}

	// 5. Canonical handle: name.community.instance.com (Bluesky standard)
	if strings.Contains(identifier, ".") {
		did, err := LookupDIDByHandle(ctx, s.repo, identifier)
		if err == nil {
			return did, nil
		}
		if !IsNotFound(err) {
			return "", fmt.Errorf("failed to look up community handle %s: %w", identifier, err)
		}
		return "", fmt.Errorf("community not found for handle %s: %w", identifier, err)
	}

	// 6. Bare name: a community on this instance (/c/gaming)
	return s.resolveScopedIdentifier(ctx, identifier+"@"+s.instanceDomain)
}

// resolveScopedIdentifier handles the Coves-specific name@origin form, with or
// without the leading "!" clients display.
//
// Formats accepted:
//
//	!gardening@coves.social   -> the local row gardening.coves.social
//	                             (or the legacy c-gardening.coves.social)
//	gardening@coves.social    -> the same
//	comicstrips@lemmy.world   -> the bridged row stored with (name, origin)
//
// A local origin keeps the handle fast path: the handle is determined by the
// name and the instance domain, so {name}.{domain} is looked up directly,
// falling back to the legacy c- form. A name starting with "c-" never takes a
// handle path: no Coves community can hold one, and its handle would be the
// legacy handle of the different community named after the prefix. Any other origin is resolved against the (name, origin) pair
// the community consumer validated at ingest, which is what lets a bridged
// community be addressed by the instance it was bridged FROM rather than by
// its lossy DNS handle.
func (s *communityService) resolveScopedIdentifier(ctx context.Context, scoped string) (string, error) {
	// Remove ! prefix
	scoped = strings.TrimPrefix(scoped, "!")

	// Parse name@origin
	if !strings.Contains(scoped, "@") {
		return "", NewValidationError("identifier", "scoped identifier must include @ symbol (!name@instance)")
	}

	parts := strings.SplitN(scoped, "@", 2)
	name := strings.TrimSpace(parts[0])
	origin := strings.TrimSpace(parts[1])

	// Validate name format
	if name == "" {
		return "", NewValidationError("identifier", "community name cannot be empty")
	}

	// Validate name is a valid DNS label (RFC 1035)
	// Must be 1-63 chars, alphanumeric + hyphen, can't start/end with hyphen
	if !isValidDNSLabel(name) {
		return "", NewValidationError("identifier", "community name must be valid DNS label (alphanumeric and hyphens only, 1-63 chars, cannot start or end with hyphen)")
	}

	// Validate origin format. The local instance is matched before the stricter
	// public-hostname normalisation so a single-label dev instance domain keeps
	// resolving its own communities.
	if !isValidDomain(origin) {
		return "", NewValidationError("identifier", "invalid instance domain format")
	}

	// Normalize to lowercase (DNS is case-insensitive). This is what lets
	// !gardening@Coves.social find the row stored for coves.social.
	name = strings.ToLower(name)
	origin = strings.ToLower(origin)
	reservedName := strings.HasPrefix(name, communityHandlePrefix)

	if s.isLocalInstance(origin) {
		if reservedName {
			return "", fmt.Errorf("community not found for scoped identifier !%s@%s: %w", name, origin, ErrCommunityNotFound)
		}
		// The local community's handle: {name}.{instanceDomain}, or the legacy
		// c-{name}.{instanceDomain} that LookupDIDByHandle falls back to.
		did, err := LookupDIDByHandle(ctx, s.repo, fmt.Sprintf("%s.%s", name, origin))
		if err != nil {
			if IsNotFound(err) {
				return "", fmt.Errorf("community not found for scoped identifier !%s@%s: %w", name, origin, err)
			}
			return "", fmt.Errorf("failed to look up community !%s@%s: %w", name, origin, err)
		}
		return did, nil
	}

	// A remote origin must be a real public hostname: it is compared against
	// the value the consumer admitted from the community record, which went
	// through the same normalisation.
	normalizedOrigin, err := validation.NormalizeDomain(origin)
	if err != nil {
		return "", NewValidationError("identifier", "invalid instance domain format")
	}

	did, err := s.repo.GetDIDByNameAndOrigin(ctx, name, normalizedOrigin)
	if err == nil {
		return did, nil
	}
	if IsAmbiguous(err) {
		return "", fmt.Errorf("resolving scoped identifier !%s@%s: %w", name, normalizedOrigin, err)
	}
	if !IsNotFound(err) {
		return "", fmt.Errorf("failed to look up community !%s@%s: %w", name, normalizedOrigin, err)
	}

	// No stored pair. A federated Coves community indexed without an origin
	// still follows the {name}.{origin} (or legacy c-{name}.{origin}) handle
	// convention, and EffectiveOrigin advertises that origin to clients — so
	// the identifier the API hands out has to resolve here too.
	if reservedName {
		return "", fmt.Errorf("community not found for scoped identifier !%s@%s: %w", name, normalizedOrigin, ErrCommunityNotFound)
	}
	did, err = LookupDIDByHandle(ctx, s.repo, fmt.Sprintf("%s.%s", name, normalizedOrigin))
	if err != nil {
		if IsNotFound(err) {
			return "", fmt.Errorf("community not found for scoped identifier !%s@%s: %w", name, normalizedOrigin, err)
		}
		return "", fmt.Errorf("failed to look up community !%s@%s: %w", name, normalizedOrigin, err)
	}
	return did, nil
}

// isLocalInstance checks if the provided domain matches this instance
func (s *communityService) isLocalInstance(domain string) bool {
	// Normalize both domains
	domain = strings.ToLower(strings.TrimSpace(domain))
	instanceDomain := strings.ToLower(s.instanceDomain)

	// Direct match
	return domain == instanceDomain
}

// Validation helpers

// isValidDNSLabel validates that a string is a valid DNS label per RFC 1035
// - 1-63 characters
// - Alphanumeric and hyphens only
// - Cannot start or end with hyphen
func isValidDNSLabel(label string) bool {
	return dnsLabelRegex.MatchString(label)
}

// isValidDomain validates that a string is a valid domain name
// Simplified validation - checks basic DNS hostname structure
func isValidDomain(domain string) bool {
	if domain == "" || len(domain) > 253 {
		return false
	}
	return domainRegex.MatchString(domain)
}

// pdsHandleLabelMaxLength is the longest first handle label the stock PDS
// accepts for an account it hosts.
const pdsHandleLabelMaxLength = 18

// pdsHandleLabelMinLength is the shortest first handle label the stock PDS
// accepts for an account it hosts.
const pdsHandleLabelMinLength = 3

// minCommunityNameLength and maxCommunityNameLength bound a name so that its
// handle label, the name itself ({name}.{instanceDomain}), fits the PDS limits.
const (
	minCommunityNameLength = pdsHandleLabelMinLength
	maxCommunityNameLength = pdsHandleLabelMaxLength
)

func (s *communityService) validateCreateRequest(req CreateCommunityRequest) error {
	if req.Name == "" {
		return NewValidationError("name", "required")
	}

	// The community handle is "<name>.<instanceDomain>", and the PDS bounds
	// that first label.
	if len(req.Name) > maxCommunityNameLength {
		return NewValidationError("name", fmt.Sprintf("must be %d characters or less (PDS handle label limit)", maxCommunityNameLength))
	}
	if len(req.Name) < minCommunityNameLength {
		return NewValidationError("name", fmt.Sprintf("must be at least %d characters (PDS handle label limit)", minCommunityNameLength))
	}

	// Name can only contain alphanumeric and hyphens
	// Must start and end with alphanumeric (not hyphen)
	nameRegex := regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	if !nameRegex.MatchString(req.Name) {
		return NewValidationError("name", "must contain only alphanumeric characters and hyphens")
	}

	// The "c-" prefix stays reserved: legacy communities hold c-{name} handles,
	// and clients strip exactly one leading "c-" to derive the name they
	// display and link to. A community named "c-sharp" would provision
	// c-sharp.coves.social — the stored handle of the legacy community named
	// "sharp". Reserving the prefix keeps that derivation unambiguous.
	if strings.HasPrefix(strings.ToLower(req.Name), communityHandlePrefix) {
		return NewValidationError("name", `must not start with "c-" (reserved prefix for community handles)`)
	}

	if isDeniedCommunityName(req.Name) {
		return NewValidationError("name", "is not available as a community name")
	}

	// A name on the PDS's reserved list becomes a handle only through the admin
	// route: created on a random placeholder, then renamed. That needs the
	// admin password. The placeholder does not derive from the name, so the
	// normal length limits above are the only ones.
	if needsPlaceholderRoute(req.Name) {
		if s.provisioner == nil || !s.provisioner.CanProvisionReservedNames() {
			return NewValidationError("name", "is reserved on this instance's PDS")
		}
	}

	if err := validateDescription(req.Description); err != nil {
		return err
	}

	// Visibility should already be set with default in CreateCommunity
	if err := validateVisibility(req.Visibility); err != nil {
		return err
	}

	if req.CreatedByDID == "" {
		return NewValidationError("createdByDid", "required")
	}

	// hostedByDID is auto-populated by the service layer, no validation needed
	// The handler ensures clients cannot provide this field

	return nil
}

// Description limits from the social.coves.community.profile, create and update lexicons.
const (
	maxDescriptionGraphemes = 1000
	maxDescriptionBytes     = 10000
)

// validateDescription enforces the lexicon's description limits, shared by create and update.
func validateDescription(description string) error {
	if len(description) > maxDescriptionBytes || uniseg.GraphemeClusterCount(description) > maxDescriptionGraphemes {
		return NewValidationError("description", "must be 1000 characters (10000 bytes) or less")
	}
	return nil
}

// validateVisibility accepts only the values the communities table's CHECK constraint allows.
func validateVisibility(visibility string) error {
	switch visibility {
	case "public", "unlisted", "private":
		return nil
	}
	return ErrInvalidVisibility
}

// validateModerationType accepts only the values the communities table's CHECK constraint allows.
func validateModerationType(moderationType string) error {
	switch moderationType {
	case "moderator", "sortition":
		return nil
	}
	return NewValidationError("moderationType", "must be one of: moderator, sortition")
}

// validateUpdateRequest checks the client-supplied fields of an update before
// anything is written to the PDS; a value the consumer cannot store would
// otherwise reach the record and dead-letter on the database constraints.
func validateUpdateRequest(req UpdateCommunityRequest) error {
	if req.Description != nil {
		if err := validateDescription(*req.Description); err != nil {
			return err
		}
	}
	if req.Visibility != nil {
		if err := validateVisibility(*req.Visibility); err != nil {
			return err
		}
	}
	if req.ModerationType != nil {
		if err := validateModerationType(*req.ModerationType); err != nil {
			return err
		}
	}
	return nil
}

// PDS write-forward helpers

// createRecordOnPDSAs creates a record with a specific access token (for V2 community auth)
func (s *communityService) createRecordOnPDSAs(ctx context.Context, repoDID, collection, rkey string, record map[string]interface{}, accessToken string) (string, string, error) {
	endpoint := fmt.Sprintf("%s/xrpc/com.atproto.repo.createRecord", strings.TrimSuffix(s.pdsURL, "/"))

	payload := map[string]interface{}{
		"repo":       repoDID,
		"collection": collection,
		"record":     record,
	}

	if rkey != "" {
		payload["rkey"] = rkey
	}

	return s.callPDSWithAuth(ctx, "POST", endpoint, payload, accessToken)
}

// getRecordOnPDSAs reads a record with the community's access token.
func (s *communityService) getRecordOnPDSAs(ctx context.Context, repoDID, collection, rkey, accessToken string) (map[string]interface{}, error) {
	parameters := url.Values{"repo": {repoDID}, "collection": {collection}, "rkey": {rkey}}
	endpoint := strings.TrimSuffix(s.pdsURL, "/") + "/xrpc/com.atproto.repo.getRecord?" + parameters.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	client := &http.Client{Timeout: 10 * time.Second} // coves:allow-bare-client: builds from s.pdsURL, the AppView's own configured PDS, not a caller-supplied endpoint
	resp, err := client.Do(req)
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
		return nil, fmt.Errorf("PDS returned status %d: %s", resp.StatusCode, string(body))
	}
	var result struct {
		Value map[string]interface{} `json:"value"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("failed to parse PDS response: %w", err)
	}
	if result.Value == nil {
		return nil, fmt.Errorf("PDS response missing record value")
	}
	return result.Value, nil
}

// putRecordOnPDSAs updates a record with a specific access token (for V2 community auth)
func (s *communityService) putRecordOnPDSAs(ctx context.Context, repoDID, collection, rkey string, record map[string]interface{}, accessToken string) (string, string, error) {
	endpoint := fmt.Sprintf("%s/xrpc/com.atproto.repo.putRecord", strings.TrimSuffix(s.pdsURL, "/"))

	payload := map[string]interface{}{
		"repo":       repoDID,
		"collection": collection,
		"rkey":       rkey,
		"record":     record,
	}

	return s.callPDSWithAuth(ctx, "POST", endpoint, payload, accessToken)
}

// callPDSWithAuth makes a PDS call with a specific access token (V2: for community authentication)
func (s *communityService) callPDSWithAuth(ctx context.Context, method, endpoint string, payload map[string]interface{}, accessToken string) (string, string, error) {
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", "", fmt.Errorf("failed to marshal payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewBuffer(jsonData))
	if err != nil {
		return "", "", fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	// Add authentication with provided access token
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}

	// Dynamic timeout based on operation type
	// Write operations (createAccount, createRecord, putRecord) are slower due to:
	// - Keypair generation
	// - DID PLC registration
	// - Database writes on PDS
	timeout := 10 * time.Second // Default for read operations
	if strings.Contains(endpoint, "createAccount") ||
		strings.Contains(endpoint, "createRecord") ||
		strings.Contains(endpoint, "putRecord") {
		timeout = 30 * time.Second // Extended timeout for write operations
	}

	client := &http.Client{Timeout: timeout} // coves:allow-bare-client: builds from s.pdsURL, the AppView's own configured PDS, not a caller-supplied endpoint
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("failed to call PDS: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Printf("Failed to close response body: %v", closeErr)
		}
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", "", fmt.Errorf("PDS returned status %d: %s", resp.StatusCode, string(body))
	}

	// Parse response to extract URI and CID
	var result struct {
		URI string `json:"uri"`
		CID string `json:"cid"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		// For delete operations, there might not be a response body
		if method == "POST" && strings.Contains(endpoint, "deleteRecord") {
			return "", "", nil
		}
		return "", "", fmt.Errorf("failed to parse PDS response: %w", err)
	}

	return result.URI, result.CID, nil
}

// Helper functions
