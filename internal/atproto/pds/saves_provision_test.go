package pds_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/oauth"
	"Coves/internal/atproto/pds"
	"Coves/internal/core/saves"
)

func TestProvisionSendErrors(t *testing.T) {
	for _, want := range []error{oauth.ErrSavesResourceDenied, oauth.ErrRefreshRejected, oauth.ErrSavesNotAuthorized, saves.ErrScopeRetry} {
		err := pds.CreateSavesSpace(t.Context(), "https://provider.example", discoveryOwner, func(*http.Request) (*http.Response, error) {
			return nil, errors.Join(want, errors.New(discoveryLeak))
		})
		require.ErrorIs(t, err, want)
		require.NotContains(t, err.Error(), discoveryLeak)
	}
}

func TestProvisionPersonalSpace(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"created", 200, `{"space":"` + discoverySpace + `"}`, nil},
		{"competitor won", 400, `{"error":"SpaceAlreadyExists"}`, nil},
		{"wrong key", 200, `{"space":"at:space/` + discoveryOwner + `/social.coves.feed.saves/other"}`, pds.ErrSavesDiscoveryRejected},
		{"truncated", 200, `{"space":`, saves.ErrOutcomeUnknown},
		{"unsupported", 400, `{"error":"UnsupportedPolicy"}`, saves.ErrSpacesUnsupported},
		{"denied", 403, `{"message":"` + discoveryLeak + `"}`, oauth.ErrSavesResourceDenied},
		{"rate limited", 429, discoveryLeak, saves.ErrScopeRetry},
		{"uncertain", 502, discoveryLeak, saves.ErrOutcomeUnknown},
		{"lost acknowledgement", 0, "", saves.ErrOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dispatched := false
			err := pds.CreateSavesSpace(t.Context(), "https://provider.example", discoveryOwner, func(req *http.Request) (*http.Response, error) {
				require.False(t, dispatched, "do not resend a create")
				dispatched = true
				require.Equal(t, http.MethodPost, req.Method)
				require.Equal(t, "https://provider.example/xrpc/com.atproto.space.createSpace", req.URL.String())
				require.Equal(t, "application/json", req.Header.Get("Content-Type"))
				body, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				require.JSONEq(t, `{"spaceType":"social.coves.feed.saves","skey":"self","policy":{"$type":"com.atproto.personalspace.policy"}}`, string(body))
				if tc.status == 0 {
					return nil, errors.New(discoveryLeak)
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			require.True(t, dispatched, "missing private createSpace request")
			require.ErrorIs(t, err, tc.want)
			if err != nil {
				require.NotContains(t, err.Error(), discoveryLeak)
			}
		})
	}
}
