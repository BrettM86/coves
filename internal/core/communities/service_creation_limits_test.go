package communities_test

import (
	"context"
	"testing"

	"Coves/internal/core/communities"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Community creation limits are checked by the repository when it reserves the
// provisioning account, so a refusal stops a create before any PDS account
// exists. A resumed create already holds its account and is never refused.

const creationLimitCreateAccountPath = "/xrpc/com.atproto.server.createAccount"

func newCreationLimitHarness(t *testing.T, options ...communities.PDSClientOption) *communityMediaHarness {
	t.Helper()
	options = append([]communities.PDSClientOption{
		communities.WithCreationLimits(communities.CreationLimits{PerAccountPerWeek: 7, InstancePerHour: 41}),
	}, options...)
	h := newCommunityMediaHarness(t, options...)
	h.authz.roles.rows = nil
	h.prepareCreate()
	return h
}

func TestCreateCommunity_CreationLimitRefusesBeforeCreateAccount(t *testing.T) {
	for _, test := range []struct {
		name     string
		refusal  *communities.CreationLimitError
		wantCode communities.CreationLimitCode
	}{
		{
			name:     "per-account weekly limit",
			refusal:  &communities.CreationLimitError{Code: communities.CreationLimitAccountWeekly, Limit: 7},
			wantCode: "account-weekly",
		},
		{
			name:     "instance hourly limit",
			refusal:  &communities.CreationLimitError{Code: communities.CreationLimitInstanceHourly, Limit: 41},
			wantCode: "instance-hourly",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newCreationLimitHarness(t)
			h.repo.reserveErr = test.refusal

			created, err := h.service.CreateCommunity(context.Background(), aValidCreateRequest())

			var limitErr *communities.CreationLimitError
			require.ErrorAs(t, err, &limitErr, "a reached creation limit must refuse the create")
			assert.Equal(t, test.wantCode, limitErr.Code)
			assert.Nil(t, created)
			assert.Empty(t, h.requestsAt(creationLimitCreateAccountPath), "a refused create must not reach createAccount")

			call, err := h.repo.onlyCallTo("ReserveProvisioningAccount")
			require.NoError(t, err)
			account, ok := call.args[0].(*communities.ProvisioningAccount)
			require.True(t, ok, "reservation received %T", call.args[0])
			assert.Equal(t, "did:plc:creator00000000000000", account.CreatedByDID)
			assert.Equal(t, "did:web:coves.example", account.HostedByDID)
			assert.Equal(t, communities.CreationLimits{PerAccountPerWeek: 7, InstancePerHour: 41}, call.args[1])
		})
	}
}

func TestCreateCommunity_ResumingAnInterruptedCreateIsNeverRefusedByCreationLimits(t *testing.T) {
	for _, test := range []struct {
		name              string
		refuseSessions    bool
		wantCreateAccount int
	}{
		{name: "stored credentials open a session", refuseSessions: false, wantCreateAccount: 0},
		{name: "stored credentials refused, account created now", refuseSessions: true, wantCreateAccount: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newCreationLimitHarness(t)
			h.repo.reserveErr = &communities.CreationLimitError{Code: communities.CreationLimitAccountWeekly, Limit: 7}
			h.repo.seedProvisioningAccount(&communities.ProvisioningAccount{
				Handle: "c-gardening." + fakeInstanceDomain, Name: "gardening",
				CreatedByDID: ownerAuthorityCreator, HostedByDID: fakeInstanceDID,
				PDSURL: h.pdsURL, PDSEmail: "community-gardening@coves.example", PDSPassword: "saved-provisioning-password",
			})
			h.refuseSessions = test.refuseSessions

			created, err := h.service.CreateCommunity(context.Background(), aValidCreateRequest())

			require.NoError(t, err, "resuming an interrupted create must not be refused by a creation limit")
			require.NotNil(t, created)
			assert.Empty(t, h.repo.callsTo("ReserveProvisioningAccount"), "a resumed create must not reserve")
			assert.Len(t, h.requestsAt(creationLimitCreateAccountPath), test.wantCreateAccount)
		})
	}
}

func TestCreateCommunity_InstanceAdminsAreExemptFromCreationLimits(t *testing.T) {
	for _, test := range []struct {
		name        string
		creator     string
		wantRefused bool
	}{
		{name: "instance admin creates despite a reached limit", creator: "did:plc:creator00000000000000", wantRefused: false},
		{name: "non-admin is refused", creator: "did:plc:notaninstanceadmin0000", wantRefused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newCreationLimitHarness(t, communities.WithCreationLimitExemption(
				fakeInstanceAdmins{"did:plc:creator00000000000000": true}))
			h.repo.reserveErr = &communities.CreationLimitError{Code: communities.CreationLimitAccountWeekly, Limit: 7}
			req := aValidCreateRequest()
			req.CreatedByDID = test.creator

			created, err := h.service.CreateCommunity(context.Background(), req)

			if test.wantRefused {
				var limitErr *communities.CreationLimitError
				require.ErrorAs(t, err, &limitErr, "a non-admin must be refused at a reached creation limit")
				assert.Equal(t, communities.CreationLimitCode("account-weekly"), limitErr.Code)
				assert.Nil(t, created)
				assert.Empty(t, h.requestsAt(creationLimitCreateAccountPath))
				return
			}
			require.NoError(t, err, "an instance admin must not be refused by a creation limit")
			require.NotNil(t, created)
			assert.Empty(t, h.repo.callsTo("ReserveProvisioningAccount"), "an instance admin's create must not reserve")
		})
	}
}
