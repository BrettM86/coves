package pds_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"

	"Coves/internal/atproto/oauth"
	"Coves/internal/atproto/pds"
	"Coves/internal/core/saves"
)

const (
	discoveryOwner = "did:plc:ownerownerownerownerowne"
	discoverySpace = "at:space/" + discoveryOwner + "/social.coves.feed.saves/self"
	discoveryLeak  = "provider-detail-3f9c"
)

type discoveryRequest struct {
	Method string
	Path   string
	Query  url.Values
}

// discoveryProvider answers every request with one fixed response and
// records what reached it.
type discoveryProvider struct {
	mu       sync.Mutex
	requests []discoveryRequest
	server   *httptest.Server
}

func newDiscoveryProvider(t *testing.T, status int, header http.Header, body string) *discoveryProvider {
	t.Helper()
	p := &discoveryProvider{}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.requests = append(p.requests, discoveryRequest{r.Method, r.URL.Path, r.URL.Query()})
		p.mu.Unlock()
		for key, values := range header {
			w.Header()[key] = values
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(p.server.Close)
	return p
}

// send stands in for the private grant's dispatch, which does not follow
// redirects.
func (p *discoveryProvider) send(r *http.Request) (*http.Response, error) {
	client := *p.server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client.Do(r)
}

func (p *discoveryProvider) assertOnlyGetSpace(t *testing.T) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	assert.Equal(t, []discoveryRequest{{http.MethodGet, "/xrpc/com.atproto.space.getSpace", url.Values{"space": {discoverySpace}}}}, p.requests,
		"one getSpace for the owner's saves Space: no list, create, fallback or other authority")
}

func TestDiscoveryPreservesScopedCutoff(t *testing.T) {
	_, err := pds.DiscoverSavesSpace(t.Context(), "https://provider.invalid", discoveryOwner, func(*http.Request) (*http.Response, error) {
		return nil, errors.Join(oauth.ErrSavesNotAuthorized, saves.ErrScopeRetry)
	})
	assert.ErrorIs(t, err, saves.ErrScopeRetry)
}

func TestDiscoveryAcceptsOnlyTheOwnersPersonalSavesSpace(t *testing.T) {
	owner := syntax.DID(discoveryOwner)
	personal := `{"$type":"com.atproto.personalspace.policy"}`
	body := func(space, policy string) string { return `{"space":"` + space + `","policy":` + policy + `}` }
	cases := []struct {
		name   string
		status int
		header http.Header
		body   string
		found  bool
	}{
		{"the owner's personal saves Space", http.StatusOK, nil, body(discoverySpace, personal), true},
		{"case alias", 200, nil, `{"space":"foreign","Space":"` + discoverySpace + `","policy":` + personal + `}`, false},
		{"shadowed alias", 200, nil, `{"Space":"foreign","space":"` + discoverySpace + `","policy":` + personal + `}`, false},
		{"duplicate space", 200, nil, `{"space":"foreign","space":"` + discoverySpace + `","policy":` + personal + `}`, false},
		{"duplicate policy", 200, nil, `{"space":"` + discoverySpace + `","policy":{},"policy":` + personal + `}`, false},
		{"policy alias", 200, nil, body(discoverySpace, `{"$type":"com.atproto.memberspace.policy","$TYPE":"com.atproto.personalspace.policy"}`), false},
		{"duplicate type", 200, nil, body(discoverySpace, `{"$type":"com.atproto.memberspace.policy","$type":"com.atproto.personalspace.policy"}`), false},
		{"another authority's saves Space", http.StatusOK, nil, body("at:space/did:plc:otherotherotherotherothe/social.coves.feed.saves/self", personal), false},
		{"another Space type", http.StatusOK, nil, body("at:space/"+discoveryOwner+"/social.coves.feed.bookmark/self", personal), false},
		{"another Space key", http.StatusOK, nil, body("at:space/"+discoveryOwner+"/social.coves.feed.saves/other", personal), false},
		{"a record URI instead of a Space", http.StatusOK, nil, body("at://"+discoveryOwner+"/social.coves.feed.saves/self", personal), false},
		{"member policy", http.StatusOK, nil, body(discoverySpace, `{"$type":"com.atproto.memberspace.policy"}`), false},
		{"managed policy", http.StatusOK, nil, body(discoverySpace, `{"$type":"com.atproto.managedspace.policy"}`), false},
		{"policy without a type", http.StatusOK, nil, body(discoverySpace, `{}`), false},
		{"missing policy", http.StatusOK, nil, `{"space":"` + discoverySpace + `"}`, false},
		{"missing space", http.StatusOK, nil, `{"policy":` + personal + `}`, false},
		{"malformed JSON", http.StatusOK, nil, `{"space":"` + discoverySpace, false},
		{"redirect elsewhere", http.StatusFound, http.Header{"Location": {"/elsewhere"}}, ``, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newDiscoveryProvider(t, tc.status, tc.header, tc.body)
			got, err := pds.DiscoverSavesSpace(t.Context(), p.server.URL, owner, p.send)
			if tc.found {
				assert.NoError(t, err)
				assert.Equal(t, pds.SavesDiscovery{Outcome: pds.SavesSpaceFound, Space: pds.SavesSpace{
					URI: discoverySpace, Authority: owner, Writers: []syntax.DID{owner}, Collections: []string{"social.coves.feed.bookmark"},
				}}, got)
			} else {
				assert.ErrorIs(t, err, pds.ErrSavesDiscoveryRejected)
				assert.Equal(t, pds.SavesDiscovery{}, got)
			}
			p.assertOnlyGetSpace(t)
		})
	}
}

func TestDiscoveryDistinguishesAbsenceUnsupportedAndFailure(t *testing.T) {
	owner := syntax.DID(discoveryOwner)
	cases := []struct {
		name        string
		status      int
		body        string
		unreachable bool
		outcome     pds.SavesDiscoveryOutcome
		err         error
	}{
		{"verified absence", http.StatusBadRequest, `{"error":"SpaceNotFound","message":"` + discoveryLeak + `"}`, false, pds.SavesSpaceAbsent, nil},
		{"absence with foreign space", 400, `{"error":"SpaceNotFound","space":"at:space/did:plc:foreign/social.coves.feed.saves/self"}`, false, "", pds.ErrSavesDiscoveryRejected},
		{"absence with member policy", 400, `{"error":"SpaceNotFound","policy":{"$type":"com.atproto.memberspace.policy"}}`, false, "", pds.ErrSavesDiscoveryRejected},
		{"Spaces unsupported", http.StatusBadRequest, `{"error":"InvalidRequest","message":"No service configured for com.atproto.space.getSpace"}`, false, pds.SavesSpacesUnsupported, nil},
		{"not implemented", 501, ``, false, pds.SavesSpacesUnsupported, nil},
		{"missing method", 404, `{"error":"MethodNotImplemented"}`, false, pds.SavesSpacesUnsupported, nil},
		{"unsupported method", 400, `{"error":"MethodNotImplemented"}`, false, pds.SavesSpacesUnsupported, nil},
		{"another invalid request", http.StatusBadRequest, `{"error":"InvalidRequest","message":"` + discoveryLeak + `"}`, false, "", pds.ErrSavesDiscoveryRejected},
		{"not authorized", http.StatusForbidden, `{"error":"NotAuthorized","message":"` + discoveryLeak + `"}`, false, "", pds.ErrSavesDiscoveryRejected},
		{"token rejected", http.StatusUnauthorized, `{"error":"InvalidToken","message":"` + discoveryLeak + `"}`, false, "", pds.ErrSavesDiscoveryRejected},
		{"not found page", http.StatusNotFound, `<html>` + discoveryLeak + `</html>`, false, "", pds.ErrSavesDiscoveryRejected},
		{"provider unavailable", http.StatusServiceUnavailable, `{"error":"ServiceUnavailable","message":"` + discoveryLeak + `"}`, false, "", pds.ErrSavesDiscoveryRetry},
		{"provider error", http.StatusInternalServerError, `{"error":"InternalServerError","message":"` + discoveryLeak + `"}`, false, "", pds.ErrSavesDiscoveryRetry},
		{"bad gateway", http.StatusBadGateway, discoveryLeak, false, "", pds.ErrSavesDiscoveryRetry},
		{"provider unreachable", 0, "", true, "", pds.ErrSavesDiscoveryRetry},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newDiscoveryProvider(t, max(tc.status, http.StatusOK), nil, tc.body)
			send := p.send
			if tc.unreachable {
				send = func(*http.Request) (*http.Response, error) {
					return nil, fmt.Errorf("dial %s for %s: %s", p.server.URL, discoveryOwner, discoveryLeak)
				}
			}
			got, err := pds.DiscoverSavesSpace(t.Context(), p.server.URL, owner, send)
			assert.Equal(t, pds.SavesDiscovery{Outcome: tc.outcome}, got)
			if tc.err == nil {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, tc.err)
				if err != nil {
					assert.NotContains(t, err.Error(), discoveryLeak, "no raw provider detail")
					assert.NotContains(t, err.Error(), discoveryOwner, "no owner identifier")
				}
			}
			if !tc.unreachable {
				p.assertOnlyGetSpace(t)
			}
		})
	}
}
