package moderation

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"Coves/internal/core/moderation"

	"github.com/stretchr/testify/require"
)

func TestParseServerBanTarget(t *testing.T) {
	t.Parallel()
	const did = "did:plc:abcdefghijklmnopqrstuvwx"
	for _, tc := range []struct {
		host, actor, wantHost string
	}{
		{"PeopleAndPlanet.ID.", "", "peopleandplanet.id"},
		{"Lemmy.ML", "", "lemmy.ml"},
		{"localhost", "", "localhost"},
		{"", did, ""},
	} {
		query := url.Values{}
		if tc.host != "" {
			query.Set("hostname", tc.host)
		} else {
			query.Set("actor", tc.actor)
		}
		host, actor, err := parseServerBanTarget(query)
		require.NoError(t, err)
		require.Equal(t, tc.wantHost, host)
		require.Equal(t, tc.actor, actor)
	}
	for _, query := range []url.Values{
		{},
		{"actor": {did}, "hostname": {"example.org"}},
		{"actor": {"alice.example.org"}},
		{"actor": {""}},
		{"hostname": {""}},
		{"actor": {did, did}},
		{"hostname": {"example.org", "other.org"}},
		{"kind": {"pds"}, "hostname": {"example.org"}},
		{"kind": {"activitypub"}, "actor": {did}},
		{"kind": {""}, "hostname": {"example.org"}},
		{"kind": {"unknown"}, "hostname": {"example.org"}},
		{"hostname": {"*.example.org"}},
		{"hostname": {"example.org/path"}},
		{"hostname": {"example.org.."}},
		{"hostname": {"example..org"}},
	} {
		_, _, err := parseServerBanTarget(query)
		require.Errorf(t, err, "invalid server target %v", query)
	}
}

func TestPreviewServerBanRejectsKind(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"pds", "activitypub", ""} {
		t.Run(kind, func(t *testing.T) {
			called := false
			preview := PreviewServerBan(func(_ context.Context, _, _ string) (moderation.ServerBanPreview, error) {
				called = true
				return moderation.ServerBanPreview{}, nil
			})
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/?hostname=example.org&kind="+kind, nil)
			preview.HandlePreviewServerBan(recorder, request)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Contains(t, recorder.Body.String(), "InvalidRequest")
			require.False(t, called, "rejected kind must not reach preview")
		})
	}
}
