package communities_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"Coves/internal/core/communities"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community provisioning against a PDS that requires invite codes.
//
// The production PDS has invites required, so createAccount without an
// inviteCode fails with "InvalidInviteCode: No invite code provided". With an
// admin password configured, the provisioner mints a single-use invite via
// com.atproto.server.createInviteCode (basic auth admin:<password>, useCount 1)
// and passes the returned code to createAccount. A mint failure aborts
// provisioning before createAccount is attempted.
func TestProvisioner_MintsInviteCodeForInviteRequiredPDS(t *testing.T) {
	t.Parallel()

	const (
		adminPassword = "pds-admin-secret"
		inviteCode    = "coves-invite-1"
		communityDID  = "did:plc:invitecommunity1"
	)

	tests := []struct {
		name                   string
		configuredPassword     string
		wantErr                bool
		wantDID                string
		wantCreateAccountCalls int64
	}{
		{
			name:                   "correct admin password mints an invite and creates the account",
			configuredPassword:     adminPassword,
			wantDID:                communityDID,
			wantCreateAccountCalls: 1,
		},
		{
			name:                   "wrong admin password fails before createAccount",
			configuredPassword:     "wrong-password",
			wantErr:                true,
			wantCreateAccountCalls: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			pds := newInviteRequiredFakePDS(t, adminPassword, inviteCode, communityDID)

			opts := append(communities.PrivateHostOptions(true), communities.WithPDSAdminPassword(tt.configuredPassword))
			provisioner := communities.NewPDSAccountProvisioner("coves.social", pds.server.URL, opts...)

			account, err := provisioner.ProvisionCommunityAccount(context.Background(), "invitetest")

			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, account)
			} else {
				require.NoError(t, err)
				require.NotNil(t, account)
				assert.Equal(t, tt.wantDID, account.DID)
				assert.Equal(t, "invitetest.coves.social", account.Handle)
			}
			assert.Equal(t, int64(1), pds.createInviteCalls.Load(), "createInviteCode calls")
			assert.Equal(t, tt.wantCreateAccountCalls, pds.createAccountCalls.Load(), "createAccount calls")
		})
	}
}

// inviteRequiredFakePDS is an httptest PDS that requires invite codes. It
// counts createInviteCode calls, createAccount calls, every request, and every
// request that carries an Authorization header. It records the handle and the
// Authorization header of each createAccount, and each
// com.atproto.admin.updateAccountHandle request.
type inviteRequiredFakePDS struct {
	server             *httptest.Server
	createInviteCalls  atomic.Int64
	createAccountCalls atomic.Int64
	authorizedRequests atomic.Int64
	totalRequests      atomic.Int64

	mu                          sync.Mutex
	createAccountHandles        []string
	createAccountAuthorizations []string
	adminHandleUpdates          []adminHandleUpdate
}

// adminHandleUpdate is one com.atproto.admin.updateAccountHandle request as
// the fake PDS saw it. AdminAuth is true when it carried basic auth
// admin:<the fake's admin password>.
type adminHandleUpdate struct {
	DID       string
	Handle    string
	AdminAuth bool
}

// fakePDSBehavior changes how the fake answers createAccount,
// updateAccountHandle and createInviteCode. It is fixed before the server
// starts, so handlers read it without locking. resolveHandle answers every
// handle with 400 HandleNotFound.
type fakePDSBehavior struct {
	updateHandleRedirectTo  string // non-empty: answer updateAccountHandle with a 307 to this base URL
	createInviteRedirectTo  string // non-empty: answer createInviteCode with a 307 to this base URL
	createAccountRedirectTo string // non-empty: answer createAccount with a 307 to this base URL
	invitesNotRequired      bool   // createAccount succeeds without an invite code
}

type fakePDSOption func(*fakePDSBehavior)

func withUpdateHandleRedirectTo(baseURL string) fakePDSOption {
	return func(b *fakePDSBehavior) { b.updateHandleRedirectTo = baseURL }
}

func withCreateInviteRedirectTo(baseURL string) fakePDSOption {
	return func(b *fakePDSBehavior) { b.createInviteRedirectTo = baseURL }
}

func withCreateAccountRedirectTo(baseURL string) fakePDSOption {
	return func(b *fakePDSBehavior) { b.createAccountRedirectTo = baseURL }
}

// withInvitesNotRequired makes createAccount succeed without an invite code,
// as on a PDS with invites off.
func withInvitesNotRequired() fakePDSOption {
	return func(b *fakePDSBehavior) { b.invitesNotRequired = true }
}

func (f *inviteRequiredFakePDS) createdHandles() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.createAccountHandles...)
}

// createAuthorizations returns the Authorization header of each createAccount
// request, "" for a request without one.
func (f *inviteRequiredFakePDS) createAuthorizations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.createAccountAuthorizations...)
}

func (f *inviteRequiredFakePDS) handleUpdates() []adminHandleUpdate {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]adminHandleUpdate(nil), f.adminHandleUpdates...)
}

func newInviteRequiredFakePDS(t *testing.T, adminPassword, inviteCode, communityDID string, opts ...fakePDSOption) *inviteRequiredFakePDS {
	t.Helper()
	behavior := fakePDSBehavior{}
	for _, opt := range opts {
		opt(&behavior)
	}
	fake := &inviteRequiredFakePDS{}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.totalRequests.Add(1)
		if r.Header.Get("Authorization") != "" {
			fake.authorizedRequests.Add(1)
		}
		writeJSON := func(status int, body any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(body)
		}
		switch r.URL.Path {
		case "/xrpc/com.atproto.server.createInviteCode":
			fake.createInviteCalls.Add(1)
			if behavior.createInviteRedirectTo != "" {
				http.Redirect(w, r, behavior.createInviteRedirectTo+r.URL.Path, http.StatusTemporaryRedirect)
				return
			}
			if r.Method != http.MethodPost {
				writeJSON(http.StatusMethodNotAllowed, map[string]string{"error": "MethodNotAllowed"})
				return
			}
			user, pass, ok := r.BasicAuth()
			if !ok || user != "admin" || pass != adminPassword {
				writeJSON(http.StatusUnauthorized, map[string]string{"error": "AuthMissing", "message": "Authentication Required"})
				return
			}
			var body struct {
				UseCount int `json:"useCount"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.UseCount != 1 {
				writeJSON(http.StatusBadRequest, map[string]string{"error": "InvalidRequest", "message": "useCount must be 1"})
				return
			}
			writeJSON(http.StatusOK, map[string]string{"code": inviteCode})
		case "/xrpc/com.atproto.server.createAccount":
			fake.createAccountCalls.Add(1)
			if behavior.createAccountRedirectTo != "" {
				http.Redirect(w, r, behavior.createAccountRedirectTo+r.URL.Path, http.StatusTemporaryRedirect)
				return
			}
			var body struct {
				Handle     string `json:"handle"`
				InviteCode string `json:"inviteCode"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				writeJSON(http.StatusBadRequest, map[string]string{"error": "InvalidRequest", "message": err.Error()})
				return
			}
			fake.mu.Lock()
			fake.createAccountHandles = append(fake.createAccountHandles, body.Handle)
			fake.createAccountAuthorizations = append(fake.createAccountAuthorizations, r.Header.Get("Authorization"))
			fake.mu.Unlock()
			if body.InviteCode == "" && !behavior.invitesNotRequired {
				writeJSON(http.StatusBadRequest, map[string]string{"error": "InvalidInviteCode", "message": "No invite code provided"})
				return
			}
			if body.InviteCode != "" && body.InviteCode != inviteCode {
				writeJSON(http.StatusBadRequest, map[string]string{"error": "InvalidInviteCode", "message": "Provided invite code not available"})
				return
			}
			writeJSON(http.StatusOK, map[string]string{
				"did":        communityDID,
				"handle":     body.Handle,
				"accessJwt":  "access-jwt",
				"refreshJwt": "refresh-jwt",
			})
		case "/xrpc/com.atproto.admin.updateAccountHandle":
			if behavior.updateHandleRedirectTo != "" {
				http.Redirect(w, r, behavior.updateHandleRedirectTo+r.URL.Path, http.StatusTemporaryRedirect)
				return
			}
			if r.Method != http.MethodPost {
				writeJSON(http.StatusMethodNotAllowed, map[string]string{"error": "MethodNotAllowed"})
				return
			}
			user, pass, ok := r.BasicAuth()
			adminAuth := ok && user == "admin" && pass == adminPassword
			var body struct {
				DID    string `json:"did"`
				Handle string `json:"handle"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			fake.mu.Lock()
			fake.adminHandleUpdates = append(fake.adminHandleUpdates, adminHandleUpdate{DID: body.DID, Handle: body.Handle, AdminAuth: adminAuth})
			fake.mu.Unlock()
			if !adminAuth {
				writeJSON(http.StatusUnauthorized, map[string]string{"error": "AuthMissing", "message": "Authentication Required"})
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/xrpc/com.atproto.identity.resolveHandle":
			writeJSON(http.StatusBadRequest, map[string]string{"error": "HandleNotFound", "message": "Unable to resolve handle"})
		default:
			writeJSON(http.StatusNotFound, map[string]string{"error": "MethodNotImplemented"})
		}
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

// The PDS admin password is sent only to the provisioner's configured PDS. A
// prepared account whose PDSURL names another host (on retry it is read back
// from a persisted row) fails before anything is contacted: the other host gets
// no Authorization-bearing request and no createAccount, and the configured PDS
// mints no invite, since a code minted there could not be redeemed elsewhere.
func TestProvisioner_AdminPasswordOnlySentToConfiguredPDS(t *testing.T) {
	t.Parallel()

	configured := newInviteRequiredFakePDS(t, "pds-admin-secret", "coves-invite-1", "did:plc:invitecommunity1")
	other := newInviteRequiredFakePDS(t, "pds-admin-secret", "coves-invite-1", "did:plc:invitecommunity1")

	opts := append(communities.PrivateHostOptions(true), communities.WithPDSAdminPassword("pds-admin-secret"))
	provisioner := communities.NewPDSAccountProvisioner("coves.social", configured.server.URL, opts...)

	prepared, err := provisioner.PrepareCommunityAccount("invitetest")
	require.NoError(t, err)
	prepared.PDSURL = other.server.URL

	account, err := provisioner.CreatePreparedCommunityAccount(context.Background(), prepared)

	assert.Error(t, err)
	assert.Nil(t, account)
	assert.Equal(t, int64(0), other.authorizedRequests.Load(), "other host requests with an Authorization header")
	assert.Equal(t, int64(0), other.createAccountCalls.Load(), "other host createAccount calls")
	assert.Equal(t, int64(0), configured.createInviteCalls.Load(), "configured PDS createInviteCode calls")
}

// createInviteCode carries the admin password, so a redirect from the
// configured PDS is not followed: the redirect target (same host, another port,
// which Go would otherwise send the Authorization header to) gets no
// Authorization-bearing request, and provisioning fails.
func TestProvisioner_InviteMintDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()

	target := newInviteRequiredFakePDS(t, "pds-admin-secret", "coves-invite-1", "did:plc:invitecommunity1")
	configured := newInviteRequiredFakePDS(t, "pds-admin-secret", "coves-invite-1", "did:plc:invitecommunity1",
		withCreateInviteRedirectTo(target.server.URL))

	opts := append(communities.PrivateHostOptions(true), communities.WithPDSAdminPassword("pds-admin-secret"))
	provisioner := communities.NewPDSAccountProvisioner("coves.social", configured.server.URL, opts...)

	account, err := provisioner.ProvisionCommunityAccount(context.Background(), "invitetest")

	assert.Error(t, err, "a redirected invite mint must fail provisioning")
	assert.Nil(t, account)
	assert.Equal(t, int64(0), target.authorizedRequests.Load(), "redirect target requests with an Authorization header")
	assert.Equal(t, int64(0), target.createInviteCalls.Load(), "redirect target createInviteCode calls")
}

// createAccount carries the admin password too (it lets the derived PDS image
// take a reserved or long handle), so a createAccount redirect from the
// configured PDS is not followed: the redirect target gets no
// Authorization-bearing request and no createAccount, and provisioning fails.
func TestProvisioner_CreateAccountDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()

	target := newInviteRequiredFakePDS(t, "pds-admin-secret", "coves-invite-1", "did:plc:invitecommunity1")
	configured := newInviteRequiredFakePDS(t, "pds-admin-secret", "coves-invite-1", "did:plc:invitecommunity1",
		withCreateAccountRedirectTo(target.server.URL))

	opts := append(communities.PrivateHostOptions(true), communities.WithPDSAdminPassword("pds-admin-secret"))
	provisioner := communities.NewPDSAccountProvisioner("coves.social", configured.server.URL, opts...)

	account, err := provisioner.ProvisionCommunityAccount(context.Background(), "invitetest")

	assert.Error(t, err, "a redirected createAccount must fail provisioning")
	assert.Nil(t, account)
	assert.Equal(t, int64(0), target.authorizedRequests.Load(), "redirect target requests with an Authorization header")
	assert.Equal(t, int64(0), target.createAccountCalls.Load(), "redirect target createAccount calls")
}
