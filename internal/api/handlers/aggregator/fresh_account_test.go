package aggregator

import (
	"context"
	"net/http"
	"testing"

	"Coves/internal/atproto/identity"

	"github.com/stretchr/testify/require"
)

type registrationDirectory struct{ *fakeIdentityResolver }

func (r registrationDirectory) ResolveDeclaredIdentity(ctx context.Context, did string) (*identity.DeclaredIdentity, error) {
	answer, err := r.Resolve(ctx, did)
	if err != nil {
		return nil, err
	}
	return &identity.DeclaredIdentity{DID: answer.DID, DeclaredHandle: answer.Handle, PDSURL: answer.PDSURL}, nil
}

func TestFreshAccountRegistrationProof(t *testing.T) {
	for _, scenario := range []string{"former domain", "negative cache", "wrong subject"} {
		t.Run(scenario, func(t *testing.T) {
			f := newRegisterFixture(t, wellKnownServing(registrantDID))
			answer := &identity.Identity{DID: registrantDID, Handle: f.domain, PDSURL: "https://new.example.com"}
			switch scenario {
			case "former domain":
				answer.Handle = "moved.example.com"
			case "negative cache":
				delete(f.resolver.identities, registrantDID)
			case "wrong subject":
				answer.DID = "did:plc:differentregistrant"
			}
			fresh := registrationDirectory{&fakeIdentityResolver{identities: map[string]*identity.Identity{registrantDID: answer}}}
			WithUncachedIdentityResolver(fresh)(f.handler)
			response := f.register(t, registrantDID, f.domain)
			if scenario != "negative cache" {
				require.Empty(t, f.users.registered, "well-known and stale handle cannot establish ownership")
				require.GreaterOrEqual(t, response.Code, http.StatusBadRequest)
				return
			}
			require.Equal(t, http.StatusOK, response.Code)
			row := f.users.registered[registrantDID]
			require.NotNil(t, row)
			require.Equal(t, registrantHandle, row.Handle)
			require.Equal(t, "https://new.example.com", row.PDSURL)
		})
	}
}
