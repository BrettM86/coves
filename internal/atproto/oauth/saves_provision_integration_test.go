//go:build integration

package oauth

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"Coves/internal/core/saves"
	"Coves/tests/testkit"
)

func TestProvisionSingleRequestConnection(t *testing.T) {
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	resource := installDiscoveryResource(f, false)
	in := newSavesCycleInstance(t, f, testkit.DB(t))
	web := in.session(t, savesOwnerDID, "web")
	in.grant(t, web)
	in.Ordinary.db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	work, err := in.Handler.SavesReadGrant(ctx, web.DID, web.SessionID)
	require.NoError(t, err)
	err = in.Handler.WithSavesProvision(ctx, work, web.SessionID, func(ctx context.Context, host string, send SavesResourceRequest) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"/xrpc/com.atproto.space.createSpace", strings.NewReader(SavesProvisionBody))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := send(req)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	})
	require.NoError(t, err, "provider calls: %d", len(resource.calls()))
	require.Len(t, resource.calls(), 1)
}

func knownSpaceDiscovery(h *OAuthHandler) func(string) *saves.Discovery {
	return func(string) *saves.Discovery {
		return &saves.Discovery{Catalogue: h, Lookup: func(context.Context, saves.GrantWork) (string, error) { return discoverySpaceURI, nil }}
	}
}

func TestProvisionCatalogue(t *testing.T) {
	ctx := t.Context()
	db := testkit.DB(t)
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	in := newSavesCycleInstance(t, f, db)
	web := in.session(t, savesOwnerDID, "web")
	peer := in.session(t, savesOwnerDID, "peer")
	webGrant, peerGrant := in.grant(t, web), in.grant(t, peer)
	p := saves.Provisioner{
		Access:    in.Handler,
		Visible:   func(context.Context, string, string) (bool, error) { return true, nil },
		Discovery: knownSpaceDiscovery(in.Handler),
	}
	const subject = "at://did:web:posts.example/social.coves.community.postv2/one"
	prepare := func(session string) (saves.GrantWork, error) { return p.Prepare(ctx, web.DID, session, subject) }
	var a, b saves.GrantWork
	var first, second error
	start := make(chan struct{})
	savesCycleTogether(func(<-chan struct{}) { close(start) }, func() { <-start; a, first = prepare(web.SessionID) }, func() { <-start; b, second = prepare(peer.SessionID) })
	require.NoError(t, first)
	require.NoError(t, second)
	require.Equal(t, 1, discoveryRetained(t, db))
	require.Equal(t, []SavesSpaceEntry{{OwnerDID: withdrawalOwner, Space: discoverySpaceURI}}, discoveryCatalogue(t, in))
	require.Equal(t, webGrant, a.GrantSessionID)
	require.Equal(t, peerGrant, b.GrantSessionID)
}

func TestProvisionLateResult(t *testing.T) {
	for _, action := range []string{"withdraw", "replace"} {
		t.Run(action, func(t *testing.T) {
			db := testkit.DB(t)
			f := newSavesFixture(t)
			installSavesCycleProvider(t, f)
			in := newSavesCycleInstance(t, f, db)
			web := in.session(t, savesOwnerDID, "web")
			in.grant(t, web)
			withdrawn := false
			lookup := func(context.Context, saves.GrantWork) (string, error) {
				require.NoError(t, withdrawalConfirm(t.Context(), in))
				withdrawn = true
				if action == "replace" {
					in.grant(t, in.session(t, savesOwnerDID, "fresh"))
				}
				return discoverySpaceURI, nil
			}
			p := saves.Provisioner{
				Access:    in.Handler,
				Visible:   func(context.Context, string, string) (bool, error) { return true, nil },
				Discovery: func(string) *saves.Discovery { return &saves.Discovery{Catalogue: in.Handler, Lookup: lookup} },
			}
			got, err := p.Prepare(t.Context(), web.DID, web.SessionID, "at://did:web:posts.example/social.coves.community.postv2/one")
			require.Error(t, err)
			require.True(t, withdrawn)
			require.Zero(t, got)
			require.Zero(t, discoveryRetained(t, db))
		})
	}
}
