package communities_test

import (
	"context"
	"fmt"
	"testing"

	"Coves/internal/core/communities"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community names the stock PDS's createAccount refuses: names on its reserved
// list (news, nba, ...) and names longer than its 18-character label cap.
//
// The derived PDS image (docker/pds) raises the everyday label cap to 24 for
// every caller, and lets createAccount skip the reserved list and take labels
// up to 63 characters only for a request that carries the PDS admin
// credentials (basic auth admin:<PDS admin password>). With an admin
// password the provisioner sends them on createAccount, so every community,
// whatever its name, is created directly on its bare handle <name>.<domain>
// with one createAccount. There is no placeholder handle and no
// com.atproto.admin.updateAccountHandle call. Without an admin password the
// service refuses PDS-reserved names before provisioning (see
// service_validation_test.go); any other name of 3 to 24 characters still takes
// one createAccount on its bare handle, with no Authorization header.

const (
	reservedTestAdminPassword = "pds-admin-secret"
	reservedTestInviteCode    = "coves-invite-1"
	reservedTestCommunityDID  = "did:plc:reservedcommunity1"
)

// reservedTestAdminAuthorization is the Authorization header for basic auth
// admin:pds-admin-secret.
const reservedTestAdminAuthorization = "Basic YWRtaW46cGRzLWFkbWluLXNlY3JldA=="

func newReservedTestProvisioner(pdsURL, adminPassword string) *communities.PDSAccountProvisioner {
	opts := communities.PrivateHostOptions(true)
	if adminPassword != "" {
		opts = append(opts, communities.WithPDSAdminPassword(adminPassword))
	}
	return communities.NewPDSAccountProvisioner("coves.social", pdsURL, opts...)
}

func TestProvisioner_EveryNameTakesItsBareHandleInOneCreateAccount(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		password string
		// options make the fake answer a provisioner without an admin
		// password, which cannot mint an invite.
		options           []fakePDSOption
		wantAuthorization string
	}{
		{"news", reservedTestAdminPassword, nil, reservedTestAdminAuthorization},                             // on the PDS reserved list
		{"abcdefghijklmnopqr", reservedTestAdminPassword, nil, reservedTestAdminAuthorization},               // 18 characters
		{"abcdefghijklmnopqrs", reservedTestAdminPassword, nil, reservedTestAdminAuthorization},              // 19 characters
		{"abcdefghijklmnopqrstuvwxyz012345", reservedTestAdminPassword, nil, reservedTestAdminAuthorization}, // 32 characters
		{"abcdefghijklmnopqr", "", []fakePDSOption{withInvitesNotRequired()}, ""},                            // 18 characters
		{"gardeningandflowers", "", []fakePDSOption{withInvitesNotRequired()}, ""},                           // 19 characters
		{"abcdefghijklmnopqrstuvwx", "", []fakePDSOption{withInvitesNotRequired()}, ""},                      // 24 characters
		{"abcdefghijklmnopqrstuvwx", reservedTestAdminPassword, nil, reservedTestAdminAuthorization},         // 24 characters
	} {
		row := "with an admin password"
		if tc.password == "" {
			row = "without an admin password"
		}
		t.Run(fmt.Sprintf("%s (%d characters) %s", tc.name, len(tc.name), row), func(t *testing.T) {
			t.Parallel()
			pds := newInviteRequiredFakePDS(t, reservedTestAdminPassword, reservedTestInviteCode, reservedTestCommunityDID,
				tc.options...)
			provisioner := newReservedTestProvisioner(pds.server.URL, tc.password)

			account, err := provisioner.ProvisionCommunityAccount(context.Background(), tc.name)

			require.NoError(t, err)
			require.NotNil(t, account)
			bareHandle := tc.name + ".coves.social"
			assert.Equal(t, bareHandle, account.Handle)
			assert.Equal(t, reservedTestCommunityDID, account.DID)
			assert.Equal(t, []string{bareHandle}, pds.createdHandles(), "createAccount handles")
			assert.Equal(t, []string{tc.wantAuthorization}, pds.createAuthorizations(),
				"createAccount Authorization headers: the derived PDS relaxes its handle rules only for the admin credentials")
			assert.Empty(t, pds.handleUpdates(), "updateAccountHandle requests")
		})
	}
}

// Provisioning rows written before communities took bare handles carry the
// legacy c-<name>.<domain> as their handle. Creating the account for one uses
// the bare handle derived from the name, not c-<name> and not c-c-<name>, in
// one createAccount.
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
	assert.Equal(t, []string{"news.coves.social"}, pds.createdHandles(), "createAccount handles")
	assert.Empty(t, pds.handleUpdates(), "updateAccountHandle requests")
	assert.Equal(t, "news.coves.social", account.Handle)
}

// SetReservedHandle (the admin rename cmd/rename-community-handles uses for
// legacy c- handles) sends the admin password, so it goes only to the
// configured PDS and never along a redirect.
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
