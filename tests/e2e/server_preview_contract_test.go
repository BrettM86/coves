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
	params := url.Values{"actor": {local.DID}}
	_ = requireXRPCRefusal(t, p.AppView.Query(ctx, method, params, nil), http.StatusUnauthorized, "AuthRequired", "anonymous preview")
	_ = requireXRPCRefusal(t, viewer.Query(ctx, method, params, nil), http.StatusForbidden, "Forbidden", "ordinary account preview")

	remote := testkit.NewFederatedPDS(t)
	actor := remoteActor(t, remote, "sba")
	requireRemoteHost(t, remote, actor.DID)
	actor.PutRecord(t, profileCollection, "self", map[string]any{
		"$type": profileCollection, "displayName": "bridge preview",
		"origin": "lemmy.world", "originUsername": "writer",
		"createdAt": time.Now().UTC().Format(time.RFC3339),
	})
	p.Await(t, "the bridge account to be indexed", func() (bool, error) {
		profile, err := p.Profile(ctx, actor.DID)
		if err != nil {
			return testkit.PendingIfNotFound(err)
		}
		return profile.DisplayName == "bridge preview", nil
	})

	for _, tc := range []struct {
		actor, hostname string
		shared          bool
	}{
		{local.DID, "localhost", false},
		{actor.DID, "lemmy.world", false},
		{"", "pds2.test", true},
	} {
		queries := []url.Values{{"hostname": {tc.hostname}}}
		if tc.actor != "" {
			queries = append(queries, url.Values{"actor": {tc.actor}})
		}
		for _, query := range queries {
			var got struct {
				PDSAccountCount         *int   `json:"pdsAccountCount"`
				ActivityPubAccountCount *int   `json:"activityPubAccountCount"`
				Hostname                string `json:"hostname"`
				Scope                   string `json:"scope"`
				KnownAccountCount       int    `json:"knownAccountCount"`
				SharedBridge            bool   `json:"sharedBridge"`
			}
			require.NoError(t, admin.Query(ctx, method, query, &got))
			require.Equal(t, tc.hostname, got.Hostname)
			require.Equal(t, "instance", got.Scope)
			require.NotNil(t, got.PDSAccountCount)
			require.NotNil(t, got.ActivityPubAccountCount)
			if tc.actor == actor.DID {
				require.Positive(t, *got.ActivityPubAccountCount)
			} else {
				require.Positive(t, *got.PDSAccountCount)
			}
			// The total counts each account once, even if both sources match.
			require.GreaterOrEqual(t, got.KnownAccountCount, max(*got.PDSAccountCount, *got.ActivityPubAccountCount))
			require.LessOrEqual(t, got.KnownAccountCount, *got.PDSAccountCount+*got.ActivityPubAccountCount)
			require.Equal(t, tc.shared, got.SharedBridge)
		}
	}
}
