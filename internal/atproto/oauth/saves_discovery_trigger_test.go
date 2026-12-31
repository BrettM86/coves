package oauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func (s *fakeSavesStore) discoveryCandidates(ctx context.Context, origin string) ([]SavesAuthorization, error) {
	return s.SavesGrantChecks(ctx, origin)
}

func (s *fakeSavesStore) recordSavesSpace(context.Context, SavesGrantWork, func(SavesAuthorization) bool) error {
	panic("catalogue persistence requires the PostgreSQL harness")
}

func TestDiscoveryGrantRejectsForeignDestinationAndAuthority(t *testing.T) {
	f := newSavesFixture(t)
	resource := installDiscoveryResource(f, false)
	discoveryGrant(t, f, f.Session(savesOwnerDID, "web", true), "access")
	work, err := f.Handler.SavesDiscoveryWork(t.Context())
	require.NoError(t, err)
	require.Len(t, work, 1)
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("foreign provider reached") }))
	defer other.Close()
	for _, foreign := range []bool{true, false} {
		err := f.Handler.WithSavesGrant(t.Context(), work[0], func(ctx context.Context, host string, send SavesResourceRequest) error {
			target := host + strings.Replace(discoveryGetSpace, savesOwnerDID, savesModeratorDID, 1)
			if foreign {
				target = other.URL + discoveryGetSpace
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			require.NoError(t, err)
			resp, err := send(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			return err
		})
		require.ErrorIs(t, err, ErrSavesNotAuthorized)
	}
	require.Empty(t, resource.calls())
}
