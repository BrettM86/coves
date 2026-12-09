//go:build integration

package communities_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"testing"

	"Coves/internal/core/communities"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

// Community names on the PDS's reserved list, against the real PDS and
// Postgres. The derived PDS image's createAccount skips the reserved list, so a
// reserved community is created directly on <name>.<domain> and stored with
// that handle. These tests use fixed names from the reserved list, so they
// delete the accounts those names leave on the shared PDS before they start (a
// crashed earlier run) and when they finish. Such an account is found by the
// email the provisioner gives every community account, c-<name>@<domain>.

// reservedNameFixture claims a reserved name for one test: it removes the PDS
// accounts this suite's provisioner left for the name, now and again when the
// test ends. The PDS is shared, so an account with another email is never
// deleted; when one holds the name's bare or legacy c- handle, the test fails
// instead.
func reservedNameFixture(t *testing.T, pdsServer *testkit.PDS, name string) string {
	t.Helper()
	removeReservedNameAccounts(t, pdsServer, name)
	t.Cleanup(func() { removeReservedNameAccounts(t, pdsServer, name) })
	return name
}

func removeReservedNameAccounts(t *testing.T, pdsServer *testkit.PDS, name string) {
	t.Helper()
	ctx := context.Background()
	// The provisioner gives every community account the email
	// c-<name>@<instance domain>; any other account is not ours to delete.
	suiteEmail := "c-" + name + "@" + instanceDomain
	for _, label := range []string{name, "c-" + name} {
		did, found := resolveOnPDS(t, pdsServer, label+"."+instanceDomain)
		if !found {
			continue
		}
		var info struct {
			Email string `json:"email"`
		}
		require.NoError(t, pdsServer.AdminClient().Query(ctx, "com.atproto.admin.getAccountInfo",
			url.Values{"did": {did}}, &info), "reading the account that holds %s.%s", label, instanceDomain)
		if info.Email != suiteEmail {
			t.Fatalf("%s.%s is held by %s, whose email is not this suite's community email %q; "+
				"it is a foreign account on the shared PDS and will not be deleted", label, instanceDomain, did, suiteEmail)
		}
	}
	for _, did := range pdsAccountsWithEmail(t, pdsServer, suiteEmail) {
		require.NoError(t, pdsServer.AdminClient().Procedure(ctx, "com.atproto.admin.deleteAccount",
			map[string]string{"did": did}, nil), "deleting %s, the account with email %s", did, suiteEmail)
	}
}

// pdsAccountsWithEmail returns the DIDs of the PDS accounts whose email is
// email. The PDS has no admin lookup by email (admin.searchAccounts is proxied
// to a moderation service the test PDS does not have), so it lists every repo
// with sync.listRepos and reads their emails with admin.getAccountInfos.
func pdsAccountsWithEmail(t *testing.T, pdsServer *testkit.PDS, email string) []string {
	t.Helper()
	ctx := context.Background()
	var dids []string
	cursor := ""
	for {
		params := url.Values{"limit": {"1000"}}
		if cursor != "" {
			params.Set("cursor", cursor)
		}
		var page struct {
			Cursor string `json:"cursor"`
			Repos  []struct {
				DID string `json:"did"`
			} `json:"repos"`
		}
		require.NoError(t, pdsServer.Anon.Query(ctx, "com.atproto.sync.listRepos", params, &page), "listing the PDS repos")
		for _, repo := range page.Repos {
			dids = append(dids, repo.DID)
		}
		if page.Cursor == "" || len(page.Repos) == 0 {
			break
		}
		cursor = page.Cursor
	}

	const batchSize = 200
	var mu sync.Mutex
	var matches []string
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(8)
	for start := 0; start < len(dids); start += batchSize {
		batch := dids[start:min(start+batchSize, len(dids))]
		group.Go(func() error {
			var infos struct {
				Infos []struct {
					DID   string `json:"did"`
					Email string `json:"email"`
				} `json:"infos"`
			}
			if err := pdsServer.AdminClient().Query(groupCtx, "com.atproto.admin.getAccountInfos",
				url.Values{"dids": batch}, &infos); err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			for _, info := range infos.Infos {
				if info.Email == email {
					matches = append(matches, info.DID)
				}
			}
			return nil
		})
	}
	require.NoError(t, group.Wait(), "reading account emails on the PDS")
	return matches
}

// resolveOnPDS resolves handle on the PDS; found is false when the PDS has no
// account with it.
func resolveOnPDS(t *testing.T, pdsServer *testkit.PDS, handle string) (did string, found bool) {
	t.Helper()
	var resolved struct {
		DID string `json:"did"`
	}
	err := pdsServer.Anon.Query(context.Background(), "com.atproto.identity.resolveHandle",
		url.Values{"handle": {handle}}, &resolved)
	var statusErr *testkit.StatusError
	if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusBadRequest {
		return "", false
	}
	require.NoError(t, err, "resolving %s on the PDS", handle)
	return resolved.DID, true
}

func TestService_CreateWithAReservedNameTakesTheBareHandle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testkit.DB(t)
	pdsServer := testkit.NewPDS(t)
	name := reservedNameFixture(t, pdsServer, "gadgets")
	service, repo := buildCommunityService(t, db, pdsServer)

	community, err := service.CreateCommunity(ctx, recoveryRequest(name, "did:plc:reservedaccept"))
	require.NoError(t, err, "a reserved name must be created on its bare handle")

	assert.Equal(t, "gadgets.coves.social", community.Handle)
	stored := requireHostedWithWorkingCredentials(t, db, repo, pdsServer, community.DID)
	assert.Equal(t, "gadgets.coves.social", stored.Handle)
	did, found := resolveOnPDS(t, pdsServer, "gadgets.coves.social")
	require.True(t, found, "the PDS does not resolve gadgets.coves.social")
	assert.Equal(t, community.DID, did, "the PDS resolves gadgets.coves.social to a different DID")
	var provisioningRows int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM community_provisioning_accounts WHERE name = $1`, name).Scan(&provisioningRows))
	assert.Equal(t, 0, provisioningRows, "a finished create must leave no provisioning row")
}

// A create interrupted before communities took bare handles saved its
// provisioning row under the legacy c-<name>.<domain> handle, and its account
// exists on the PDS on that handle. A retry by the same creator resumes that
// account as it is: the saved credentials open a session, no createAccount and
// no com.atproto.admin.updateAccountHandle reach the PDS (the provisioner's PDS
// refuses both here, so either would fail the create), and the community keeps
// the c- handle. The finished create deletes the c- keyed row.
func TestService_CreateResumingALegacyProvisioningRowKeepsItsHandle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testkit.DB(t)
	pdsServer := testkit.NewPDS(t)
	name := recoveryName(t, "leg")
	legacyHandle := "c-" + name + "." + instanceDomain
	legacyEmail := "c-" + name + "@" + instanceDomain
	const creator = "did:plc:legacyresume"
	const password = "legacy-provisioning-password-0123"
	refusingPDS := refusingPDSProxy(t, pdsServer,
		"com.atproto.server.createAccount", "com.atproto.admin.updateAccountHandle")
	service, repo := buildCommunityService(t, db, pdsServer, withProvisionerPDSURL(refusingPDS))

	legacyAccount := pdsServer.CreateAccount(t,
		testkit.WithHandle(legacyHandle),
		testkit.WithEmail(legacyEmail),
		testkit.WithPassword(password))
	require.NoError(t, repo.SaveProvisioningAccount(ctx, &communities.ProvisioningAccount{
		Handle:       legacyHandle,
		Name:         name,
		CreatedByDID: creator,
		HostedByDID:  instanceDID,
		PDSURL:       refusingPDS,
		PDSEmail:     legacyEmail,
		PDSPassword:  password,
	}))

	community, err := service.CreateCommunity(ctx, recoveryRequest(name, creator))
	require.NoError(t, err, "the creator of the legacy provisioning row must be able to finish the community")
	assert.Equal(t, legacyAccount.DID, community.DID, "the create must resume the legacy account, not make a second one")
	assert.Equal(t, legacyHandle, community.Handle, "the resumed account keeps its c- handle")

	stored := requireHostedWithWorkingCredentials(t, db, repo, pdsServer, community.DID)
	assert.Equal(t, legacyHandle, stored.Handle)
	did, found := resolveOnPDS(t, pdsServer, legacyHandle)
	require.True(t, found, "the PDS no longer resolves %s", legacyHandle)
	assert.Equal(t, legacyAccount.DID, did)
	_, found = resolveOnPDS(t, pdsServer, name+"."+instanceDomain)
	assert.False(t, found, "the resume must not give the account, or a second one, the bare handle")
	_, err = repo.GetProvisioningAccountByHandle(ctx, legacyHandle)
	assert.ErrorIs(t, err, communities.ErrProvisioningAccountNotFound,
		"a finished create must delete the legacy c- provisioning row it resumed")
}
