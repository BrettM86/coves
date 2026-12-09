//go:build integration

package communities_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"

	"Coves/internal/core/communities"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

// Community names on the PDS's reserved list, against the real PDS.
//
// The stock PDS refuses a reserved name through createAccount; only
// com.atproto.admin.updateAccountHandle skips its list. A reserved community is
// created on a short random placeholder handle under the instance domain and
// moved to <name>.<domain> with the admin call. These tests use fixed names
// from the reserved list, so they delete the accounts those names leave on the
// shared PDS before they start (a crashed earlier run) and when they finish.
// Such an account may still be on its random placeholder, so it is found by the
// email the provisioner gives every community account, c-<name>@<domain>.

const adminUpdateAccountHandlePath = "/xrpc/com.atproto.admin.updateAccountHandle"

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
	require.NoError(t, err, "a reserved name must be created through the admin handle route")

	assert.Equal(t, "gadgets.coves.social", community.Handle)
	stored, err := repo.GetByDID(ctx, community.DID)
	require.NoError(t, err)
	assert.Equal(t, "gadgets.coves.social", stored.Handle)
	did, found := resolveOnPDS(t, pdsServer, "gadgets.coves.social")
	require.True(t, found, "the PDS does not resolve gadgets.coves.social")
	assert.Equal(t, community.DID, did, "the PDS resolves gadgets.coves.social to a different DID")
}

// reservedRenameProxy fronts the real PDS, counts createAccount calls and, while
// faulted is on, hands each admin.updateAccountHandle to fault instead of
// forwarding it.
type reservedRenameProxy struct {
	url            string
	createAccounts atomic.Int64
	faulted        atomic.Bool
}

func newReservedRenameProxy(t *testing.T, pdsServer *testkit.PDS,
	fault func(w http.ResponseWriter, forward func(http.ResponseWriter)),
) *reservedRenameProxy {
	t.Helper()
	target, err := url.Parse(pdsServer.URL())
	require.NoError(t, err)
	reverse := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
	proxy := &reservedRenameProxy{}
	proxy.faulted.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == createAccountPath:
			proxy.createAccounts.Add(1)
		case r.URL.Path == adminUpdateAccountHandlePath && proxy.faulted.Load():
			fault(w, func(to http.ResponseWriter) { reverse.ServeHTTP(to, r) })
			return
		}
		reverse.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	proxy.url = server.URL
	return proxy
}

// requireInterruptedReservedCreate asserts what a create interrupted at the
// admin rename leaves: the provisioning row and its credentials, which open an
// existing account, and no community row or profile record. It returns that
// account's session, whose Handle is the handle the account is on.
func requireInterruptedReservedCreate(
	t *testing.T, db *sql.DB, repo communities.Repository, pdsServer *testkit.PDS, name string,
) *testkit.Account {
	t.Helper()
	ctx := context.Background()
	var provisioningHandle string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT handle FROM community_provisioning_accounts WHERE name = $1`, name).Scan(&provisioningHandle),
		"the failed create must keep its provisioning row so a retry can resume the account")
	provisioning, err := repo.GetProvisioningAccountByHandle(ctx, provisioningHandle)
	require.NoError(t, err)
	session := pdsServer.Login(t, provisioning.PDSEmail, provisioning.PDSPassword)

	_, err = repo.GetByDID(ctx, session.DID)
	assert.ErrorIs(t, err, communities.ErrCommunityNotFound, "an interrupted reserved create must not write a community row")
	assert.NotContains(t, hostedDIDs(t, db), session.DID)
	_, _, err = readProfileRecord(ctx, pdsServer, session.DID)
	assert.Error(t, err, "an interrupted reserved create must not write a profile record")
	return session
}

func TestService_CreateWithAReservedNameResumesAfterTheAdminRenameFails(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		communityName string
		// fault answers an admin.updateAccountHandle while the fault is on.
		fault func(w http.ResponseWriter, forward func(http.ResponseWriter))
		// renameApplied: after the failed create the account is already on
		// the bare handle; otherwise it is still on its placeholder.
		renameApplied bool
		// retryWhileFaulted retries once more before the fault is released.
		retryWhileFaulted bool
	}{
		{
			name:          "rename refused",
			communityName: "widgets",
			fault: func(w http.ResponseWriter, _ func(http.ResponseWriter)) {
				http.Error(w, `{"error":"InvalidRequest","message":"fault"}`, http.StatusBadRequest)
			},
			retryWhileFaulted: true,
		},
		{
			// createAccount's InvalidHandle means "drop the provisioning row";
			// the same error from the admin rename must not orphan the account.
			name:          "rename refused as an invalid handle",
			communityName: "spreadsheets",
			fault: func(w http.ResponseWriter, _ func(http.ResponseWriter)) {
				http.Error(w, `{"error":"InvalidHandle","message":"fault"}`, http.StatusBadRequest)
			},
			retryWhileFaulted: true,
		},
		{
			name:          "rename applied but its response lost",
			communityName: "toolbars",
			fault: func(w http.ResponseWriter, forward func(http.ResponseWriter)) {
				forward(httptest.NewRecorder())
				http.Error(w, `{"error":"BadGateway","message":"fault"}`, http.StatusBadGateway)
			},
			renameApplied: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			db := testkit.DB(t)
			pdsServer := testkit.NewPDS(t)
			name := reservedNameFixture(t, pdsServer, tc.communityName)
			proxy := newReservedRenameProxy(t, pdsServer, tc.fault)
			req := recoveryRequest(name, "did:plc:reservedresume")

			service, repo := buildCommunityService(t, db, pdsServer, withProvisionerPDSURL(proxy.url))
			_, err := service.CreateCommunity(ctx, req)
			require.Error(t, err, "a create whose admin rename failed must report the failure")
			interrupted := requireInterruptedReservedCreate(t, db, repo, pdsServer, name)
			firstDID := interrupted.DID
			if tc.renameApplied {
				assert.Equal(t, name+"."+instanceDomain, interrupted.Handle)
			} else {
				assert.NotEqual(t, name+"."+instanceDomain, interrupted.Handle,
					"the rename failed, so the account must not be on the bare handle")
				requirePlaceholderHandle(t, interrupted.Handle)
			}

			if tc.retryWhileFaulted {
				_, err = service.CreateCommunity(ctx, req)
				require.Error(t, err, "a retry whose admin rename still fails must report the failure")
				retried := requireInterruptedReservedCreate(t, db, repo, pdsServer, name)
				assert.Equal(t, firstDID, retried.DID, "the saved credentials open a different account after the retry")
			}

			proxy.faulted.Store(false)
			community, err := service.CreateCommunity(ctx, req)
			require.NoError(t, err, "a retry by the same creator must resume the account and finish the rename")
			assert.Equal(t, firstDID, community.DID, "the retry must reuse the account the failed create made")
			assert.Equal(t, name+"."+instanceDomain, community.Handle)
			stored := requireHostedWithWorkingCredentials(t, db, repo, pdsServer, firstDID)
			assert.Equal(t, name+"."+instanceDomain, stored.Handle)
			record, _, err := readProfileRecord(ctx, pdsServer, firstDID)
			require.NoError(t, err)
			assert.Equal(t, name+"."+instanceDomain, record["handle"])
			did, found := resolveOnPDS(t, pdsServer, name+"."+instanceDomain)
			require.True(t, found, "the PDS does not resolve the bare handle")
			assert.Equal(t, firstDID, did)
			assert.Equal(t, int64(1), proxy.createAccounts.Load(), "the retries must not create a second account")
		})
	}
}

// A create interrupted before communities took bare handles saved its
// provisioning row under the legacy c-<name>.<domain> handle, with the account
// on that handle. A retry by the same creator resumes the account, renames it to
// the bare handle, and must then delete that c- keyed row: a finished create
// leaves no provisioning row under either handle.
func TestService_CreateResumingALegacyReservedProvisioningRowDeletesIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testkit.DB(t)
	pdsServer := testkit.NewPDS(t)
	name := reservedNameFixture(t, pdsServer, "catalogs")
	service, repo := buildCommunityService(t, db, pdsServer)
	const creator = "did:plc:reservedlegacy"
	const password = "legacy-provisioning-password-0123"

	legacyAccount := pdsServer.CreateAccount(t,
		testkit.WithHandle("c-catalogs.coves.social"),
		testkit.WithEmail("c-catalogs@coves.social"),
		testkit.WithPassword(password))
	require.NoError(t, repo.SaveProvisioningAccount(ctx, &communities.ProvisioningAccount{
		Handle:       "c-catalogs.coves.social",
		Name:         name,
		CreatedByDID: creator,
		HostedByDID:  instanceDID,
		PDSURL:       pdsServer.URL(),
		PDSEmail:     "c-catalogs@coves.social",
		PDSPassword:  password,
	}))

	community, err := service.CreateCommunity(ctx, recoveryRequest(name, creator))
	require.NoError(t, err, "the creator of the legacy provisioning row must be able to finish the community")
	assert.Equal(t, legacyAccount.DID, community.DID, "the create must resume the legacy account, not make a second one")
	assert.Equal(t, "catalogs.coves.social", community.Handle)

	_, err = repo.GetProvisioningAccountByHandle(ctx, "c-catalogs.coves.social")
	assert.ErrorIs(t, err, communities.ErrProvisioningAccountNotFound,
		"a finished create must delete the legacy c- provisioning row it resumed")
	_, err = repo.GetProvisioningAccountByHandle(ctx, "catalogs.coves.social")
	assert.ErrorIs(t, err, communities.ErrProvisioningAccountNotFound,
		"a finished create must leave no provisioning row under the bare handle")
}
