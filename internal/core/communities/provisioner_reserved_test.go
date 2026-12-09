package communities_test

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"Coves/internal/core/communities"
	"Coves/internal/core/users"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community names on the PDS's reserved list (news, nba, ...).
//
// The stock PDS refuses a reserved name through createAccount and
// identity.updateHandle; only com.atproto.admin.updateAccountHandle skips the
// list. So with an admin password configured, a reserved community is created
// on a short random placeholder handle under the instance domain (about 12
// lowercase letters and digits, never on the reserved list, never starting
// with "c-") and then moved to <name>.<domain> with the admin call. Every other
// name is created on its bare handle in one createAccount, with no admin handle
// call. The placeholder is random, so tests assert its shape, never its value.

const (
	reservedTestAdminPassword = "pds-admin-secret"
	reservedTestInviteCode    = "coves-invite-1"
	reservedTestCommunityDID  = "did:plc:reservedcommunity1"
)

// placeholderHandlePattern is the shape of a reserved community's placeholder
// handle under coves.social: a short lowercase alphanumeric label, which also
// rules out the legacy "c-" prefix.
var placeholderHandlePattern = regexp.MustCompile(`^[a-z0-9]{10,16}\.coves\.social$`)

// requirePlaceholderHandle asserts that handle is a placeholder: the shape
// above, and a label the PDS does not reserve.
func requirePlaceholderHandle(t *testing.T, handle string) {
	t.Helper()
	require.Regexp(t, placeholderHandlePattern, handle,
		"a reserved community is created on a short random placeholder under the instance domain")
	label, _, _ := strings.Cut(handle, ".")
	require.False(t, users.IsPDSReservedHandleName(label), "the placeholder label %q is on the PDS reserved list", label)
}

// requireOnePlaceholderCreate asserts the fake saw exactly one createAccount,
// on a placeholder handle, and returns that handle.
func requireOnePlaceholderCreate(t *testing.T, pds *inviteRequiredFakePDS) string {
	t.Helper()
	created := pds.createdHandles()
	require.Len(t, created, 1, "createAccount requests")
	requirePlaceholderHandle(t, created[0])
	return created[0]
}

func newReservedTestProvisioner(pdsURL, adminPassword string) *communities.PDSAccountProvisioner {
	opts := communities.PrivateHostOptions(true)
	if adminPassword != "" {
		opts = append(opts, communities.WithPDSAdminPassword(adminPassword))
	}
	return communities.NewPDSAccountProvisioner("coves.social", pdsURL, opts...)
}

func TestProvisioner_ReservedNameTakesTheBareHandleThroughTheAdminRoute(t *testing.T) {
	t.Parallel()

	pds := newInviteRequiredFakePDS(t, reservedTestAdminPassword, reservedTestInviteCode, reservedTestCommunityDID)
	provisioner := newReservedTestProvisioner(pds.server.URL, reservedTestAdminPassword)

	account, err := provisioner.ProvisionCommunityAccount(context.Background(), "news")

	require.NoError(t, err)
	require.NotNil(t, account)
	// createAccount refuses the reserved bare handle, so the account is
	// created on a random placeholder.
	requireOnePlaceholderCreate(t, pds)
	assert.Equal(t, []adminHandleUpdate{
		{DID: reservedTestCommunityDID, Handle: "news.coves.social", AdminAuth: true},
	}, pds.handleUpdates(), "the placeholder is moved to the bare handle with admin.updateAccountHandle")
	assert.Equal(t, "news.coves.social", account.Handle)
	assert.Equal(t, reservedTestCommunityDID, account.DID)
}

// The placeholder is random, not derived from the name: two creations of the
// same reserved name use different placeholders.
func TestProvisioner_ReservedNamePlaceholderIsRandom(t *testing.T) {
	t.Parallel()

	pds := newInviteRequiredFakePDS(t, reservedTestAdminPassword, reservedTestInviteCode, reservedTestCommunityDID)
	provisioner := newReservedTestProvisioner(pds.server.URL, reservedTestAdminPassword)

	for range 2 {
		_, err := provisioner.ProvisionCommunityAccount(context.Background(), "news")
		require.NoError(t, err)
	}

	created := pds.createdHandles()
	require.Len(t, created, 2, "createAccount requests")
	requirePlaceholderHandle(t, created[0])
	requirePlaceholderHandle(t, created[1])
	assert.NotEqual(t, created[0], created[1], "two creations of news used the same placeholder")
}

// When the account exists but the admin rename fails, the error must say so
// with ErrReservedHandleUpdateFailed. The service maps a createAccount refusal
// (InvalidRequest and the like) to "not a valid handle"; the admin call can
// answer InvalidRequest too, and that must not be read as createAccount having
// refused the name, because the account is already there.
func TestProvisioner_ReservedNameAdminUpdateFailureIsDistinguishable(t *testing.T) {
	t.Parallel()

	pds := newInviteRequiredFakePDS(t, reservedTestAdminPassword, reservedTestInviteCode, reservedTestCommunityDID,
		withUpdateHandleStatus(http.StatusBadRequest))
	provisioner := newReservedTestProvisioner(pds.server.URL, reservedTestAdminPassword)

	_, err := provisioner.ProvisionCommunityAccount(context.Background(), "news")

	require.Error(t, err)
	assert.ErrorIs(t, err, communities.ErrReservedHandleUpdateFailed)
	requireOnePlaceholderCreate(t, pds)
}

func TestProvisioner_CanProvisionReservedNames(t *testing.T) {
	t.Parallel()

	assert.True(t, newReservedTestProvisioner("http://pds.example", reservedTestAdminPassword).CanProvisionReservedNames(),
		"an admin password makes the admin handle route available")
	assert.False(t, newReservedTestProvisioner("http://pds.example", "").CanProvisionReservedNames(),
		"without an admin password there is no route to a reserved handle")
}

// SetReservedHandle sends the admin password, so it goes only to the configured
// PDS and never along a redirect.
func TestProvisioner_SetReservedHandleGuardsTheAdminPassword(t *testing.T) {
	t.Parallel()

	t.Run("a PDS URL other than the configured one is refused before any request", func(t *testing.T) {
		t.Parallel()
		configured := newInviteRequiredFakePDS(t, reservedTestAdminPassword, reservedTestInviteCode, reservedTestCommunityDID)
		other := newInviteRequiredFakePDS(t, reservedTestAdminPassword, reservedTestInviteCode, reservedTestCommunityDID)
		provisioner := newReservedTestProvisioner(configured.server.URL, reservedTestAdminPassword)

		err := provisioner.SetReservedHandle(context.Background(), other.server.URL, reservedTestCommunityDID, "news.coves.social")

		assert.Error(t, err)
		assert.Equal(t, int64(0), other.authorizedRequests.Load(), "other host requests with an Authorization header")
		assert.Empty(t, other.handleUpdates(), "other host updateAccountHandle requests")
	})

	t.Run("the configured URL with a trailing slash is the configured PDS", func(t *testing.T) {
		t.Parallel()
		configured := newInviteRequiredFakePDS(t, reservedTestAdminPassword, reservedTestInviteCode, reservedTestCommunityDID)
		provisioner := newReservedTestProvisioner(configured.server.URL, reservedTestAdminPassword)

		err := provisioner.SetReservedHandle(context.Background(), configured.server.URL+"/", reservedTestCommunityDID, "news.coves.social")

		require.NoError(t, err)
		assert.Equal(t, []adminHandleUpdate{
			{DID: reservedTestCommunityDID, Handle: "news.coves.social", AdminAuth: true},
		}, configured.handleUpdates())
	})

	t.Run("a redirect from the configured PDS is not followed with the admin password", func(t *testing.T) {
		t.Parallel()
		target := newInviteRequiredFakePDS(t, reservedTestAdminPassword, reservedTestInviteCode, reservedTestCommunityDID)
		configured := newInviteRequiredFakePDS(t, reservedTestAdminPassword, reservedTestInviteCode, reservedTestCommunityDID,
			withUpdateHandleRedirectTo(target.server.URL))
		provisioner := newReservedTestProvisioner(configured.server.URL, reservedTestAdminPassword)

		err := provisioner.SetReservedHandle(context.Background(), configured.server.URL, reservedTestCommunityDID, "news.coves.social")

		assert.Error(t, err)
		assert.Equal(t, int64(0), target.authorizedRequests.Load(), "redirect target requests with an Authorization header")
		assert.Empty(t, target.handleUpdates(), "redirect target updateAccountHandle requests")
	})

	t.Run("no admin password is refused before any request", func(t *testing.T) {
		t.Parallel()
		configured := newInviteRequiredFakePDS(t, reservedTestAdminPassword, reservedTestInviteCode, reservedTestCommunityDID)
		provisioner := newReservedTestProvisioner(configured.server.URL, "")

		err := provisioner.SetReservedHandle(context.Background(), configured.server.URL, reservedTestCommunityDID, "news.coves.social")

		assert.Error(t, err)
		assert.Equal(t, int64(0), configured.totalRequests.Load(), "requests to the PDS")
	})
}

// The PDS's reserved list lets the admin rename move a reserved community onto
// a bare handle another account already holds only by failing late, after the
// account was created on the placeholder. So before anything is minted or
// created, the provisioner asks the configured PDS whether the bare handle
// resolves: when it does, the name is taken; when the PDS answers
// HandleNotFound, creation proceeds.
func TestProvisioner_ReservedNameAlreadyHeldOnThePDSIsTaken(t *testing.T) {
	t.Parallel()

	t.Run("the bare handle resolves to an account", func(t *testing.T) {
		t.Parallel()
		pds := newInviteRequiredFakePDS(t, reservedTestAdminPassword, reservedTestInviteCode, reservedTestCommunityDID,
			withResolvedHandle("news.coves.social", "did:plc:someoneelse0001"))
		provisioner := newReservedTestProvisioner(pds.server.URL, reservedTestAdminPassword)

		account, err := provisioner.ProvisionCommunityAccount(context.Background(), "news")

		require.Error(t, err)
		assert.ErrorIs(t, err, communities.ErrHandleTaken)
		assert.Nil(t, account)
		assert.Equal(t, int64(0), pds.createInviteCalls.Load(), "createInviteCode calls")
		assert.Equal(t, int64(0), pds.createAccountCalls.Load(), "createAccount calls")
		assert.Empty(t, pds.handleUpdates(), "updateAccountHandle requests")
	})

	t.Run("the PDS answers HandleNotFound", func(t *testing.T) {
		t.Parallel()
		pds := newInviteRequiredFakePDS(t, reservedTestAdminPassword, reservedTestInviteCode, reservedTestCommunityDID)
		provisioner := newReservedTestProvisioner(pds.server.URL, reservedTestAdminPassword)

		account, err := provisioner.ProvisionCommunityAccount(context.Background(), "news")

		require.NoError(t, err)
		require.NotNil(t, account)
		assert.Equal(t, "news.coves.social", account.Handle)
		requireOnePlaceholderCreate(t, pds)
	})
}

// Provisioning rows written before reserved names took their bare handle carry
// the legacy placeholder c-<name>.<domain> as their handle. Resuming one
// creates the account on a random placeholder like any reserved create (not on
// c-<name>, and not c-c-<name>) and moves it to <name>.<domain>.
func TestProvisioner_LegacyPlaceholderRowTakesTheBareHandle(t *testing.T) {
	t.Parallel()

	pds := newInviteRequiredFakePDS(t, reservedTestAdminPassword, reservedTestInviteCode, reservedTestCommunityDID)
	provisioner := newReservedTestProvisioner(pds.server.URL, reservedTestAdminPassword)

	account, err := provisioner.CreatePreparedCommunityAccount(context.Background(), &communities.PreparedCommunityAccount{
		Name:     "news",
		Handle:   "c-news.coves.social",
		Email:    "c-news@coves.social",
		Password: "legacy-row-password-0123456789ab",
		PDSURL:   pds.server.URL,
	})

	require.NoError(t, err)
	require.NotNil(t, account)
	requireOnePlaceholderCreate(t, pds)
	assert.Equal(t, []adminHandleUpdate{
		{DID: reservedTestCommunityDID, Handle: "news.coves.social", AdminAuth: true},
	}, pds.handleUpdates())
	assert.Equal(t, "news.coves.social", account.Handle)
}
