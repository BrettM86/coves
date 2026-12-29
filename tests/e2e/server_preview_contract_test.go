//go:build e2e

package e2e

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

func TestModerationServerBanPreviewContract(t *testing.T) {
	const method = "social.coves.moderation.previewServerBan"
	ctx := t.Context()
	p := newPipeline(t)
	local := p.IndexedAccount(t, "sbp")
	viewer := p.AppView.As(p.AppView.SignIn(t, local))
	admin := p.AppView.As(p.AppView.SignIn(t, testkit.ModerationAdmin(t, 1)))
	params := url.Values{"kind": {"pds"}, "actor": {local.DID}}
	_ = requireXRPCRefusal(t, p.AppView.Query(ctx, method, params, nil), http.StatusUnauthorized, "AuthRequired", "anonymous preview")
	_ = requireXRPCRefusal(t, viewer.Query(ctx, method, params, nil), http.StatusForbidden, "Forbidden", "ordinary account preview")

	remote := testkit.NewFederatedPDS(t)
	actor := remoteActor(t, remote, "sba")
	requireRemoteHost(t, remote, actor.DID)
	actor.PutRecord(t, profileCollection, "self", map[string]any{
		"$type": profileCollection, "displayName": "bridge preview",
		"createdAt": time.Now().UTC().Format(time.RFC3339),
	})
	p.Await(t, "the bridge account to be indexed", func() (bool, error) {
		_, err := p.Profile(ctx, actor.DID)
		return testkit.PendingIfNotFound(err)
	})

	for _, tc := range []struct {
		actor, hostname string
		shared          bool
	}{
		{local.DID, "localhost", false},
		{actor.DID, "pds2.test", true},
	} {
		for _, query := range []url.Values{
			{"kind": {"pds"}, "actor": {tc.actor}},
			{"kind": {"pds"}, "hostname": {tc.hostname}},
		} {
			var got struct {
				Kind              string `json:"kind"`
				Hostname          string `json:"hostname"`
				Scope             string `json:"scope"`
				KnownAccountCount int    `json:"knownAccountCount"`
				SharedBridge      bool   `json:"sharedBridge"`
			}
			require.NoError(t, admin.Query(ctx, method, query, &got))
			require.Equal(t, "pds", got.Kind)
			require.Equal(t, tc.hostname, got.Hostname)
			require.Equal(t, "instance", got.Scope)
			// Other tests also create users on these hosts. T1 checks exact counts.
			require.Positive(t, got.KnownAccountCount)
			require.Equal(t, tc.shared, got.SharedBridge)
		}
	}
}
