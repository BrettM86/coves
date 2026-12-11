package communities_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/communities"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	hostingCreateAccountPath = "/xrpc/com.atproto.server.createAccount"
	hostingCreateRecordPath  = "/xrpc/com.atproto.repo.createRecord"
	hostingPutRecordPath     = "/xrpc/com.atproto.repo.putRecord"
)

// newHostingCreateHarness is the media harness ready for a create of the
// seeded community's name.
func newHostingCreateHarness(t *testing.T) *communityMediaHarness {
	t.Helper()
	h := newCommunityMediaHarness(t)
	h.authz.roles.rows = nil
	h.prepareCreate()
	return h
}

// requireHostingPutBeforeProfile asserts that the ordered log holds the server
// hosting put after the community's createAccount (when the create made one)
// and before the community's first profile write.
func requireHostingPutBeforeProfile(t *testing.T, h *communityMediaHarness, wantAccountCreated bool) {
	t.Helper()
	hostingPut := h.eventIndex(serverPutRecordPath, func(r mediaPDSRequest) bool {
		return r.body["collection"] == "social.coves.community.hosting"
	})
	require.GreaterOrEqual(t, hostingPut, 0, "the hosting record must be put in the server's repo")
	isProfile := func(r mediaPDSRequest) bool { return r.body["collection"] == "social.coves.community.profile" }
	profile := h.eventIndex(hostingCreateRecordPath, isProfile)
	if put := h.eventIndex(hostingPutRecordPath, isProfile); profile < 0 || (put >= 0 && put < profile) {
		profile = put
	}
	require.GreaterOrEqual(t, profile, 0, "the profile must be written")
	assert.Less(t, hostingPut, profile, "the hosting record must be written before the profile")
	if wantAccountCreated {
		account := h.eventIndex(hostingCreateAccountPath, nil)
		require.GreaterOrEqual(t, account, 0)
		assert.Less(t, account, hostingPut, "the hosting record is written once the community account exists")
	}
}

// B5: a fresh create puts one hosting record, keyed by the community DID, in
// the server's repo after the account is created and before the profile.
func TestCreateCommunity_WritesTheHostingRecordBeforeTheProfile(t *testing.T) {
	h := newHostingCreateHarness(t)

	created, err := h.service.CreateCommunity(context.Background(), aValidCreateRequest())
	require.NoError(t, err)
	require.NotNil(t, created)

	puts := h.hostingPuts()
	require.Len(t, puts, 1, "a fresh create puts exactly one hosting record")
	assert.Equal(t, "social.coves.community.hosting", puts[0].collection)
	assert.Equal(t, "did:plc:mediafixturecommunity", puts[0].rkey)
	assert.Equal(t, "social.coves.community.hosting", puts[0].recordType)
	assert.Equal(t, "did:plc:mediafixturecommunity", puts[0].community)
	_, err = time.Parse(time.RFC3339, puts[0].createdAt)
	assert.NoError(t, err, "createdAt must be RFC 3339, got %q", puts[0].createdAt)
	requireHostingPutBeforeProfile(t, h, true)
}

// B6: a create whose hosting record cannot be written fails as unavailable
// before the profile, persists nothing, and the creator's retry resumes the
// account and completes once the server repo works.
func TestCreateCommunity_HostingRecordFailureFailsTheCreateAndTheRetryCompletes(t *testing.T) {
	for _, test := range []struct {
		name         string
		failServer   func(h *communityMediaHarness, t *testing.T)
		repairServer func(h *communityMediaHarness, t *testing.T)
	}{
		{
			name: "no server record login configured",
			failServer: func(h *communityMediaHarness, t *testing.T) {
				h.omitServerLogin = true
				h.rebuildService(t)
			},
			repairServer: func(h *communityMediaHarness, t *testing.T) {
				h.omitServerLogin = false
				h.rebuildService(t)
			},
		},
		{
			name: "server login fails",
			failServer: func(h *communityMediaHarness, _ *testing.T) {
				h.serverLoginErr = fmt.Errorf("createSession: %w", pds.ErrUnauthorized)
			},
			repairServer: func(h *communityMediaHarness, _ *testing.T) { h.serverLoginErr = nil },
		},
		{
			name: "hosting record read fails",
			failServer: func(h *communityMediaHarness, _ *testing.T) {
				h.serverGetErr = fmt.Errorf("getRecord: %w", pds.ErrServerError)
			},
			repairServer: func(h *communityMediaHarness, _ *testing.T) { h.serverGetErr = nil },
		},
		{
			name: "hosting record write fails",
			failServer: func(h *communityMediaHarness, _ *testing.T) {
				h.serverPutErr = fmt.Errorf("putRecord: %w", pds.ErrServerError)
			},
			repairServer: func(h *communityMediaHarness, _ *testing.T) { h.serverPutErr = nil },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHostingCreateHarness(t)
			test.failServer(h, t)

			created, err := h.service.CreateCommunity(context.Background(), aValidCreateRequest())

			require.True(t, errors.Is(err, communities.ErrHostingRecordUnavailable),
				"a create without its hosting record must fail as hosting-record unavailable, got %v", err)
			assert.Nil(t, created)
			assert.Empty(t, h.writesTo("social.coves.community.profile"), "no profile without a hosting record")
			assert.Empty(t, h.writesTo("social.coves.community.moderator"), "no owner record without a hosting record")
			assert.Empty(t, h.repo.callsTo("Create"), "no community persisted without a hosting record")

			test.repairServer(h, t)
			created, err = h.service.CreateCommunity(context.Background(), aValidCreateRequest())

			require.NoError(t, err, "the creator's retry completes once the server repo works")
			require.NotNil(t, created)
			assert.Len(t, h.requestsAt(hostingCreateAccountPath), 1,
				"the retry resumes the account the failed create made")
			requireHostingPutBeforeProfile(t, h, false)
		})
	}
}

// B7: a resumed create whose hosting record already names the community
// leaves it alone and completes.
func TestCreateCommunity_ResumedCreateLeavesAnExistingHostingRecord(t *testing.T) {
	h := newHostingCreateHarness(t)
	h.repo.seedProvisioningAccount(&communities.ProvisioningAccount{
		Handle: "gardening." + fakeInstanceDomain, Name: "gardening",
		CreatedByDID: ownerAuthorityCreator, HostedByDID: fakeInstanceDID,
		PDSURL: h.pdsURL, PDSEmail: "community-gardening@coves.example", PDSPassword: "saved-provisioning-password",
	})
	h.seedHostingRecord("did:plc:mediafixturecommunity", "did:plc:mediafixturecommunity", "2026-12-01T00:00:00Z")

	created, err := h.service.CreateCommunity(context.Background(), aValidCreateRequest())
	require.NoError(t, err)
	require.NotNil(t, created)

	assert.Empty(t, h.requestsAt(hostingCreateAccountPath), "the interrupted create's account is resumed")
	assert.Empty(t, h.hostingPuts(), "an existing hosting record for the community is not rewritten")
}
