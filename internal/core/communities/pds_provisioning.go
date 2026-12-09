package communities

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"Coves/internal/core/users"

	"github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/xrpc" //nolint:staticcheck // SA1019: atclient changes error formatting and URL handling; migration tracked separately
)

// CommunityPDSAccount represents PDS account credentials for a community
type CommunityPDSAccount struct {
	DID            string // Community's DID (owns the repository)
	Handle         string // Community's handle (e.g., gaming.community.coves.social)
	Email          string // System email for PDS account
	Password       string // Cleartext password (MUST be encrypted before database storage)
	AccessToken    string // JWT for making API calls as the community
	RefreshToken   string // For refreshing sessions
	PDSURL         string // PDS hosting this community
	RotationKeyPEM string // PEM-encoded rotation key (for portability)
	SigningKeyPEM  string // PEM-encoded signing key (for atproto operations)
}

// GetPDSURL implements blobs.BlobOwner interface.
// Returns the community's PDS URL for blob uploads.
func (c *CommunityPDSAccount) GetPDSURL() string {
	return c.PDSURL
}

// GetPDSAccessToken implements blobs.BlobOwner interface.
// Returns the community's PDS access token for blob upload authentication.
func (c *CommunityPDSAccount) GetPDSAccessToken() string {
	return c.AccessToken
}

// PDSAccountProvisioner creates PDS accounts for communities with PDS-managed DIDs
type PDSAccountProvisioner struct {
	instanceDomain string
	pdsURL         string // URL to call PDS (e.g., http://localhost:3001)

	// httpClient is the SSRF-guarded client createAccount goes through, built
	// ONCE at construction. Per blobs/service.go's fetchClient: the guard's whole
	// property is that it resolves the host and dials only the address it vetted,
	// so a client assembled per call would be the same code with a per-call chance
	// of being assembled wrongly.
	httpClient *http.Client

	// pdsAdminPassword, when set, mints a single-use invite before each
	// createAccount and moves reserved-name communities to their bare handle.
	// Never logged.
	pdsAdminPassword string

	// adminHTTPClient is httpClient without redirects, for the calls that
	// carry the admin password; see newPDSAdminHTTPClient.
	adminHTTPClient *http.Client
}

// NewPDSAccountProvisioner creates a new provisioner for V2.0 (PDS-managed keys)
//
// THE CLIENT IT BUILDS IS GUARDED UNLESS THE CALLER SAYS OTHERWISE, so that
// forgetting is safe: NewPDSAccountProvisioner with no options is what the next
// caller will write. cmd/server and cmd/rematerialize-posts pass
// PrivateHostOptions(cfg.IsDevEnv); tests that drive a PDS on loopback pass
// PrivateHostOptions(true), because loopback is exactly what the guard refuses.
func NewPDSAccountProvisioner(instanceDomain, pdsURL string, opts ...PDSClientOption) *PDSAccountProvisioner {
	cfg := &pdsClientConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	return &PDSAccountProvisioner{
		instanceDomain:   instanceDomain,
		pdsURL:           pdsURL,
		httpClient:       newPDSHTTPClient(opts...),
		pdsAdminPassword: cfg.pdsAdminPassword,
		adminHTTPClient:  newPDSAdminHTTPClient(opts...),
	}
}

// PreparedCommunityAccount is a community PDS account before createAccount:
// the handle and system email derived from the community name and a freshly
// generated password. CreateCommunity persists it before creating the account,
// so the password is known even if the createAccount response is lost.
type PreparedCommunityAccount struct {
	Name     string // Community name the handle and email derive from
	Handle   string // e.g., gaming.coves.social
	Email    string // System email for PDS account management
	Password string // Cleartext password (MUST be encrypted before database storage)
	PDSURL   string // PDS the account is created on
}

// PrepareCommunityAccount generates the handle, system email and password for a
// community's PDS account without contacting the PDS.
func (p *PDSAccountProvisioner) PrepareCommunityAccount(communityName string) (*PreparedCommunityAccount, error) {
	if communityName == "" {
		return nil, fmt.Errorf("community name is required")
	}

	// 1. Generate unique handle for the community
	// Format: {name}.{instance-domain}
	// Example: "gaming.coves.social"
	// Communities and users share the instance's handle namespace: whichever
	// account takes a name first holds it, and the PDS refuses the other.
	// Communities created before this carry the legacy c-{name} handle; see
	// communityHandlePrefix.
	handle := fmt.Sprintf("%s.%s", strings.ToLower(communityName), p.instanceDomain)

	// 2. Generate system email for PDS account management
	// This email is used for account operations, not for user communication
	email := fmt.Sprintf("c-%s@%s", strings.ToLower(communityName), p.instanceDomain)

	// 3. Generate secure random password (32 characters)
	// This password is never shown to users - it's for Coves to authenticate as the community
	password, err := generateSecurePassword(32)
	if err != nil {
		return nil, fmt.Errorf("failed to generate password: %w", err)
	}

	return &PreparedCommunityAccount{
		Name:     communityName,
		Handle:   handle,
		Email:    email,
		Password: password,
		PDSURL:   p.pdsURL,
	}, nil
}

// ProvisionCommunityAccount prepares and creates a community PDS account in one
// step. CreateCommunity does not use it: it persists the prepared credentials
// between the two steps.
func (p *PDSAccountProvisioner) ProvisionCommunityAccount(
	ctx context.Context,
	communityName string,
) (*CommunityPDSAccount, error) {
	prepared, err := p.PrepareCommunityAccount(communityName)
	if err != nil {
		return nil, err
	}
	return p.CreatePreparedCommunityAccount(ctx, prepared)
}

// CreatePreparedCommunityAccount creates a real PDS account for a community with
// PDS-managed keys, using the prepared handle, email and password.
//
// V2.0 Architecture (PDS-Managed Keys):
// 1. Calls com.atproto.server.createAccount (PDS generates DID and keys)
// 2. Returns credentials for storage
//
// V2.0 Design Philosophy:
// - PDS manages ALL cryptographic keys (signing + rotation)
// - Communities can migrate between Coves-controlled PDSs using standard atProto migration
// - Simpler, faster, ships immediately
// - Migration uses com.atproto.server.getServiceAuth + standard migration endpoints
//
// Future V2.1 (Optional Portability Enhancement):
// - Add Coves-controlled rotation key alongside PDS rotation key
// - Enables migration to non-Coves PDSs
// - Implement when actual external migration is needed
//
// SECURITY: The returned credentials MUST be encrypted before database storage
func (p *PDSAccountProvisioner) CreatePreparedCommunityAccount(
	ctx context.Context,
	prepared *PreparedCommunityAccount,
) (*CommunityPDSAccount, error) {
	// Create PDS account - let PDS generate DID and all keys
	// The PDS will:
	//   1. Generate a signing keypair (stored in PDS, never exported)
	//   2. Generate rotation keys (stored in PDS)
	//   3. Create a DID (did:plc:xxx)
	//   4. Register DID with PLC directory
	//   5. Return credentials (DID, handle, tokens)
	// Client is set EXPLICITLY. Leaving it nil makes indigo's getClient()
	// substitute util.RobustHTTPClient() — no address guard — on a POST carrying
	// this community's generated password and system email. See newPDSHTTPClient.
	client := &xrpc.Client{
		Client: p.httpClient,
		Host:   prepared.PDSURL,
	}

	emailStr := prepared.Email
	passwordStr := prepared.Password

	// createAccount refuses a name on the PDS's reserved list, so such a
	// community is created on a random placeholder handle and then moved to its
	// bare handle with the admin route; see needsPlaceholderRoute.
	// The bare handle derives from the name, not from prepared.Handle:
	// provisioning rows written before reserved names took their bare handle
	// carry the legacy c-<name> placeholder there.
	reserved := needsPlaceholderRoute(prepared.Name)
	createHandle := prepared.Handle
	bareHandle := reservedBareHandle(prepared.Name, p.instanceDomain)
	if reserved {
		if !p.CanProvisionReservedNames() {
			return nil, fmt.Errorf("community name %s is reserved on the PDS and no PDS admin password is configured", prepared.Name)
		}
		// The admin rename would only fail late, after the account was made
		// on the placeholder, if another account already holds the bare
		// handle, so ask first and create nothing when it is held.
		holder, err := p.resolveHandle(ctx, bareHandle)
		if err != nil {
			return nil, fmt.Errorf("community %s: %w: %w", prepared.Name, errReservedHandleCheckFailed, err)
		}
		if holder != "" {
			return nil, fmt.Errorf("community %s: %s is held by %s: %w", prepared.Name, bareHandle, holder, ErrHandleTaken)
		}
		label, err := generatePlaceholderLabel()
		if err != nil {
			return nil, fmt.Errorf("community %s: failed to generate a placeholder handle: %w", prepared.Name, err)
		}
		createHandle = label + "." + p.instanceDomain
	}

	input := &atproto.ServerCreateAccount_Input{
		Handle:   createHandle,
		Email:    &emailStr,
		Password: &passwordStr,
		// No Did parameter - let PDS generate it
		// No RecoveryKey - PDS manages rotation keys
	}

	// An invite-required PDS rejects createAccount without a code, so mint a
	// single-use one with the admin password when it is configured.
	if p.pdsAdminPassword != "" {
		// The admin password only goes to the configured PDS. A persisted
		// resume can carry a different URL, and an invite minted on one PDS
		// cannot be redeemed on another.
		if strings.TrimSuffix(prepared.PDSURL, "/") != strings.TrimSuffix(p.pdsURL, "/") {
			return nil, fmt.Errorf("community %s targets PDS %s, not the configured PDS; refusing to send the admin password", prepared.Name, prepared.PDSURL)
		}
		inviteCode, err := p.mintInviteCode(ctx, p.pdsURL)
		if err != nil {
			return nil, fmt.Errorf("invite code mint failed for community %s: %w", prepared.Name, err)
		}
		input.InviteCode = &inviteCode
	}

	output, err := atproto.ServerCreateAccount(ctx, client, input)
	if err != nil {
		return nil, fmt.Errorf("PDS account creation failed for community %s: %w", prepared.Name, err)
	}

	handle := output.Handle
	if reserved {
		// The account exists on the placeholder. A failure here leaves it
		// there; the caller keeps the provisioning account, and a retry
		// resumes it and finishes the rename.
		if err := p.SetReservedHandle(ctx, prepared.PDSURL, output.Did, bareHandle); err != nil {
			return nil, fmt.Errorf("community %s: %w: %w", prepared.Name, ErrReservedHandleUpdateFailed, err)
		}
		handle = bareHandle
	}

	// Return account credentials with cleartext password
	// CRITICAL: The password MUST be encrypted (not hashed) before database storage
	// We need to recover the plaintext password to call com.atproto.server.createSession
	// when access/refresh tokens expire (90-day window on refresh tokens)
	// The repository layer seals it with the application credential cipher.
	return &CommunityPDSAccount{
		DID:            output.Did,        // The community's DID (PDS-generated)
		Handle:         handle,            // e.g., gaming.coves.social
		Email:          prepared.Email,    // community-gaming@community.coves.social
		Password:       prepared.Password, // Cleartext - will be encrypted by repository
		AccessToken:    output.AccessJwt,  // JWT for making API calls
		RefreshToken:   output.RefreshJwt, // For refreshing sessions
		PDSURL:         prepared.PDSURL,   // PDS hosting this community
		RotationKeyPEM: "",                // Empty - PDS manages keys (V2.1: add Coves rotation key)
		SigningKeyPEM:  "",                // Empty - PDS manages keys
	}, nil
}

// needsPlaceholderRoute reports whether a community name cannot be created on
// its bare handle with createAccount and so takes the placeholder route: the
// account is created on a random placeholder handle, then moved to
// <name>.<domain> with com.atproto.admin.updateAccountHandle. The trigger is
// known before any PDS call, from our mirror of the PDS reserved list; other
// createAccount failures never route here. Names longer than the PDS handle
// label limit will route here too once that limit is lifted for the admin
// rename.
func needsPlaceholderRoute(name string) bool {
	return users.IsPDSReservedHandleName(name)
}

const (
	// placeholderLabelLength is the length of a placeholder handle's label,
	// within the PDS's 3-18 character label limits.
	placeholderLabelLength = 12
	// placeholderLabelAlphabet has no hyphen, so a placeholder label never
	// starts with the legacy "c-" community prefix.
	placeholderLabelAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
)

// generatePlaceholderLabel returns a random placeholder handle label from
// crypto/rand that is not on the PDS reserved list, so createAccount accepts it.
func generatePlaceholderLabel() (string, error) {
	for {
		buf := make([]byte, placeholderLabelLength)
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("failed to generate random bytes: %w", err)
		}
		// 256 is not a multiple of 36, so the modulo is slightly biased;
		// the label only needs to be unpredictable enough not to collide.
		for i, b := range buf {
			buf[i] = placeholderLabelAlphabet[int(b)%len(placeholderLabelAlphabet)]
		}
		label := string(buf)
		if !users.IsPDSReservedHandleName(label) {
			return label, nil
		}
	}
}

// reservedBareHandle is the handle a community name takes: <name>.<domain>,
// lower-cased.
func reservedBareHandle(name, instanceDomain string) string {
	return strings.ToLower(name + "." + instanceDomain)
}

// resolveHandle asks the configured PDS which DID holds handle. HandleNotFound
// is "" with no error; any other failure is an error.
func (p *PDSAccountProvisioner) resolveHandle(ctx context.Context, handle string) (string, error) {
	client := &xrpc.Client{Client: p.httpClient, Host: p.pdsURL}
	out, err := atproto.IdentityResolveHandle(ctx, client, handle)
	if err != nil {
		var xrpcErr *xrpc.Error
		var body *xrpc.XRPCError
		if errors.As(err, &xrpcErr) && xrpcErr.StatusCode == http.StatusBadRequest &&
			errors.As(xrpcErr.Wrapped, &body) && body.ErrStr == "HandleNotFound" {
			return "", nil
		}
		return "", fmt.Errorf("resolveHandle %s: %w", handle, err)
	}
	if out.Did == "" {
		return "", fmt.Errorf("the PDS resolved %s to an empty DID", handle)
	}
	return out.Did, nil
}

// mintInviteCode calls com.atproto.server.createInviteCode with useCount 1.
// indigo sends AdminToken as basic auth admin:<password> for this method, so
// the client is p.adminHTTPClient: guarded like p.httpClient, and it does not
// follow redirects, so the password reaches only the configured PDS.
func (p *PDSAccountProvisioner) mintInviteCode(ctx context.Context, pdsURL string) (string, error) {
	adminPassword := p.pdsAdminPassword
	client := &xrpc.Client{
		Client:     p.adminHTTPClient,
		Host:       pdsURL,
		AdminToken: &adminPassword,
	}
	output, err := atproto.ServerCreateInviteCode(ctx, client, &atproto.ServerCreateInviteCode_Input{UseCount: 1})
	if err != nil {
		return "", err
	}
	if output.Code == "" {
		return "", fmt.Errorf("PDS returned an empty invite code")
	}
	return output.Code, nil
}

// generateSecurePassword creates a cryptographically secure random password
// Uses crypto/rand for security-critical randomness
func generateSecurePassword(length int) (string, error) {
	if length < 8 {
		return "", fmt.Errorf("password length must be at least 8 characters")
	}

	// Generate random bytes
	bytes := make([]byte, length)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("failed to generate random bytes: %w", err)
	}

	// Encode as base64 URL-safe (no special chars that need escaping)
	password := base64.URLEncoding.EncodeToString(bytes)

	// Trim to exact length
	if len(password) > length {
		password = password[:length]
	}

	return password, nil
}

// FetchPDSDID queries the PDS to get its DID via com.atproto.server.describeServer
// This is the proper way to get the PDS DID rather than hardcoding it
// Works in both development (did:web:localhost) and production (did:web:pds.example.com)
//
// It takes the options rather than a client because it is a standalone function
// with no construction to hang one off. Omitting them yields the GUARDED client,
// which is the branch a caller that forgets lands on.
func FetchPDSDID(ctx context.Context, pdsURL string, opts ...PDSClientOption) (string, error) {
	client := &xrpc.Client{
		Client: newPDSHTTPClient(opts...),
		Host:   pdsURL,
	}

	resp, err := atproto.ServerDescribeServer(ctx, client)
	if err != nil {
		return "", fmt.Errorf("failed to describe server at %s: %w", pdsURL, err)
	}

	if resp.Did == "" {
		return "", fmt.Errorf("PDS at %s did not return a DID", pdsURL)
	}

	return resp.Did, nil
}

// errReservedHandleCheckFailed marks a reserved-name community whose bare
// handle could not be checked on the PDS. Nothing was created, and the failure
// is not a createAccount refusal.
var errReservedHandleCheckFailed = errors.New("reserved handle check failed")

// CanProvisionReservedNames reports whether reserved names can be provisioned
// through the admin handle route, which needs the PDS admin password.
func (p *PDSAccountProvisioner) CanProvisionReservedNames() bool {
	return p.pdsAdminPassword != ""
}

// SetReservedHandle moves an account to handle with
// com.atproto.admin.updateAccountHandle, the one route the PDS lets past its
// reserved-name list. It sends the admin password, so it refuses, before any
// request, a pdsURL other than the configured PDS, and it does not follow
// redirects.
func (p *PDSAccountProvisioner) SetReservedHandle(ctx context.Context, pdsURL, did, handle string) error {
	if !p.CanProvisionReservedNames() {
		return errors.New("no PDS admin password is configured")
	}
	if strings.TrimSuffix(pdsURL, "/") != strings.TrimSuffix(p.pdsURL, "/") {
		return fmt.Errorf("account %s is on PDS %s, not the configured PDS; refusing to send the admin password", did, pdsURL)
	}
	adminPassword := p.pdsAdminPassword
	client := &xrpc.Client{
		Client:     p.adminHTTPClient,
		Host:       p.pdsURL,
		AdminToken: &adminPassword,
	}
	if err := atproto.AdminUpdateAccountHandle(ctx, client, &atproto.AdminUpdateAccountHandle_Input{Did: did, Handle: handle}); err != nil {
		return fmt.Errorf("admin.updateAccountHandle %s to %s: %w", did, handle, err)
	}
	return nil
}
