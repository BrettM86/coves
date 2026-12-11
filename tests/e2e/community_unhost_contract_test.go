//go:build e2e

package e2e

import (
	"context"
	"net/url"
	"testing"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// communityListed reports whether social.coves.community.list serves the
// community with this DID on any page.
func communityListed(p *pipeline, communityDID string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()
	cursor := ""
	for {
		params := url.Values{"sort": {"new"}, "limit": {"100"}}
		if cursor != "" {
			params.Set("cursor", cursor)
		}
		var page struct {
			Communities []communityView `json:"communities"`
			Cursor      string          `json:"cursor"`
		}
		if err := p.AppView.Query(ctx, "social.coves.community.list", params, &page); err != nil {
			return false, err
		}
		for _, c := range page.Communities {
			if c.DID == communityDID {
				return true, nil
			}
		}
		if page.Cursor == "" || len(page.Communities) == 0 {
			return false, nil
		}
		cursor = page.Cursor
	}
}

// TestCommunityUnhostedWhenItsHostingRecordIsDeleted: deleting the server's
// social.coves.community.hosting record for a community it created takes the
// community out of name resolution and the community list while its DID stays
// readable; writing the record again brings both back.
func TestCommunityUnhostedWhenItsHostingRecordIsDeleted(t *testing.T) {
	p := newPipeline(t)
	creator := p.IndexedAccount(t, "uhc")
	creatorClient := p.AppView.As(p.AppView.SignIn(t, creator))
	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	name := testkit.UniqueIDWithPrefix(t, "uh")
	var created struct {
		DID string `json:"did"`
	}
	require.NoError(t, creatorClient.Procedure(ctx, "social.coves.community.create", map[string]any{
		"name": name, "description": "a community whose hosting record is deleted",
	}, &created))
	require.NotEmpty(t, created.DID)
	scoped := "!" + name + "@coves.social"

	// ---- hosted: listed and resolvable by name -------------------------------
	p.Await(t, "the created community to be served by social.coves.community.get "+scoped,
		func() (bool, error) {
			view, err := p.Community(context.Background(), scoped)
			if done, err := testkit.PendingIfNotFound(err); !done || err != nil {
				return done, err
			}
			return view.DID == created.DID, nil
		})
	listed, err := communityListed(p, created.DID)
	require.NoError(t, err)
	require.Truef(t, listed, "social.coves.community.list does not serve the hosted community %s", created.DID)

	p.Await(t, "the hosting record for "+created.DID+" to exist in the did:web:coves.social repo",
		func() (bool, error) {
			readCtx, readCancel := context.WithTimeout(context.Background(), contractBudget)
			defer readCancel()
			params := url.Values{
				"repo": {"did:web:coves.social"}, "collection": {"social.coves.community.hosting"}, "rkey": {created.DID},
			}
			return testkit.PendingIfNotFound(p.PDS.Anon.Query(readCtx, "com.atproto.repo.getRecord", params, nil))
		})

	// ---- the server deletes its hosting record -------------------------------
	server := serverAccount(t, p)
	server.DeleteExistingRecord(t, "social.coves.community.hosting", created.DID)

	p.Await(t, "social.coves.community.get "+scoped+" to answer not-found once the hosting record is deleted",
		func() (bool, error) {
			_, err := p.Community(context.Background(), scoped)
			if err == nil {
				return false, nil
			}
			if testkit.IsNotFound(err) {
				return true, nil
			}
			return false, err
		})
	listed, err = communityListed(p, created.DID)
	require.NoError(t, err)
	require.Falsef(t, listed, "social.coves.community.list still serves %s after its hosting record was deleted", created.DID)
	byDID, err := p.Community(context.Background(), created.DID)
	require.NoError(t, err, "social.coves.community.get by DID must still serve the unhosted community")
	require.Equal(t, created.DID, byDID.DID)

	// ---- the server writes its hosting record again --------------------------
	server.PutRecord(t, "social.coves.community.hosting", created.DID, map[string]any{
		"$type":     "social.coves.community.hosting",
		"community": created.DID,
		"createdAt": "2026-12-10T08:09:10Z",
	})

	p.Await(t, "social.coves.community.get "+scoped+" to serve the community again once the hosting record is restored",
		func() (bool, error) {
			view, err := p.Community(context.Background(), scoped)
			if done, err := testkit.PendingIfNotFound(err); !done || err != nil {
				return done, err
			}
			return view.DID == created.DID, nil
		})
	listed, err = communityListed(p, created.DID)
	require.NoError(t, err)
	require.Truef(t, listed, "social.coves.community.list does not serve %s after its hosting record was restored", created.DID)
}
