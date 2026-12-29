package users_test

import (
	"context"
	"testing"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/users"

	"github.com/stretchr/testify/assert"
)

func TestEndpointFallbackDeclarations(t *testing.T) {
	const did, h, j = "did:plc:observed", "alice.bridge.test", "other.bridge.test"
	const a, b = "https://bridge.test/old", "https://bridge.test/new"
	doc := func(handle, endpoint string) *identity.DeclaredIdentity {
		return &identity.DeclaredIdentity{DID: did, DeclaredHandle: handle, PDSURL: endpoint}
	}
	original, changed := doc(h, a), doc(j, a)
	wrong := &identity.DeclaredIdentity{DID: "did:plc:other", DeclaredHandle: h, PDSURL: a}
	for _, tc := range []struct {
		name                string
		first, latest, want *identity.DeclaredIdentity
		retain              bool
	}{
		{"returned", changed, original, original, false},
		{"removed then returned", doc("", a), original, original, false},
		{"renamed", original, changed, changed, false},
		{"case only", doc("Alice.Bridge.Test", a), original, original, true},
		{"moved", original, doc(h, b), doc(h, b), false},
		{"moved back", doc(h, b), original, original, false},
		{"incomplete first", doc(h, ""), original, original, true},
		{"changed on incomplete first", doc(j, ""), original, original, false},
		{"changed on incomplete last", original, doc(j, ""), original, false},
		{"failed first", nil, original, original, true},
		{"failed last", original, nil, original, true},
		{"wrong first", wrong, original, nil, false},
		{"wrong last", original, wrong, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route, retain := users.EndpointFallback(did, tc.first, tc.latest, nil, context.DeadlineExceeded)
			assert.Equal(t, tc.want, route)
			assert.Equal(t, tc.retain, retain, "permission to retain prior proof")
		})
	}
	rejected := &identity.Identity{DID: did, Handle: identity.InvalidHandle, PDSURL: a}
	route, retain := users.EndpointFallback(did, original, original, rejected, nil)
	assert.Equal(t, original, route)
	assert.False(t, retain)
}

func TestUnverifiedEndpoint(t *testing.T) {
	const did, handle, original = "did:plc:observed", "alice.bridge.test", "https://bridge.test/old"
	for _, tc := range []struct {
		name, subject, declared, url string
		paired, transient            bool
		wantURL                      string
		wantPair                     bool
	}{
		{"timeout", did, handle, original, true, true, original, true},
		{"unproven", did, handle, original, false, true, original, false},
		{"changed", did, "bob.bridge.test", original, true, true, original, false},
		{"removed", did, "", original, true, true, original, false},
		{"moved", did, handle, "https://bridge.test/new", true, true, "https://bridge.test/new", false},
		{"invalid handle", did, handle, original, true, false, original, false},
		{"wrong subject", "did:plc:other", handle, "https://other.test", true, true, "", false},
		{"missing endpoint", did, handle, "", true, true, "", false},
		{"invalid endpoint", did, handle, "https://bridge.test:99999", true, true, "", false},
		{"no document", "", "", "", true, true, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var doc *identity.DeclaredIdentity
			if tc.subject != "" {
				doc = &identity.DeclaredIdentity{DID: tc.subject, DeclaredHandle: tc.declared, PDSURL: tc.url}
			}
			// Empty means no observation: leave prior evidence untouched.
			url, pair := users.UnverifiedEndpoint(did, handle, original, tc.paired, tc.transient, doc)
			assert.Equal(t, tc.wantURL, url)
			assert.Equal(t, tc.wantPair, pair)
		})
	}
}
