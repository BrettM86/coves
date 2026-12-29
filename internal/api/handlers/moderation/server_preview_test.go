package moderation

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseServerBanTarget(t *testing.T) {
	t.Parallel()
	const did = "did:plc:abcdefghijklmnopqrstuvwx"
	for _, tc := range []struct {
		kind, host, actor, wantHost string
	}{
		{"pds", "PeopleAndPlanet.ID.", "", "peopleandplanet.id"},
		{"activitypub", "Lemmy.ML", "", "lemmy.ml"},
		{"pds", "", did, ""},
		{"activitypub", "", did, ""},
	} {
		query := url.Values{"kind": {tc.kind}}
		if tc.host != "" {
			query.Set("hostname", tc.host)
		} else {
			query.Set("actor", tc.actor)
		}
		kind, host, actor, err := parseServerBanTarget(query)
		require.NoError(t, err)
		require.Equal(t, tc.kind, kind)
		require.Equal(t, tc.wantHost, host)
		require.Equal(t, tc.actor, actor)
	}
	for _, query := range []url.Values{
		{"kind": {"pds"}},
		{"kind": {"pds"}, "actor": {did}, "hostname": {"example.org"}},
		{"kind": {"activitypub"}, "actor": {"alice.example.org"}},
		{"kind": {"unknown"}, "hostname": {"example.org"}},
		{"kind": {"pds"}, "hostname": {"*.example.org"}},
		{"kind": {"pds"}, "hostname": {"example.org/path"}},
		{"kind": {"activitypub"}, "hostname": {"example.org.."}},
		{"kind": {"activitypub"}, "hostname": {"example..org"}},
	} {
		_, _, _, err := parseServerBanTarget(query)
		require.Errorf(t, err, "invalid server target %v", query)
	}
}
