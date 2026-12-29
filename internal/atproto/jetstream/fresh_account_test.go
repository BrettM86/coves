package jetstream

import (
	"context"
	"errors"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/users"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type authorRows struct {
	users.UserRepository
	rows map[string]users.User
}

func (r *authorRows) GetByDID(_ context.Context, did string) (*users.User, error) {
	row, ok := r.rows[did]
	if !ok {
		return nil, users.ErrUserNotFound
	}
	return &row, nil
}

func (r *authorRows) Create(_ context.Context, row *users.User) (*users.User, error) {
	r.rows[row.DID] = *row
	return row, nil
}

func TestFreshAccountAuthorHydration(t *testing.T) {
	const did = debouncedUserDID
	for _, scenario := range []string{"wrong subject", "negative cache", "stale pair"} {
		t.Run(scenario, func(t *testing.T) {
			old := &identity.Identity{DID: did, Handle: bridgedHandle, PDSURL: trustedBridgePDS}
			cached := &mockIdentityResolverForUser{identities: map[string]*identity.Identity{did: old}}
			switch scenario {
			case "wrong subject":
				old.DID = "did:plc:somebodyelse"
			case "negative cache":
				cached.resolveErr = &identity.ErrNotFound{Identifier: did}
			}
			fresh := &mockIdentityResolverForUser{identities: map[string]*identity.Identity{did: {DID: did, Handle: "current.example.com", PDSURL: untrustedPDS}}}
			repo := &authorRows{rows: make(map[string]users.User)}
			service := users.NewUserService(repo, cached, "", nil, "", users.WithUncachedIdentityResolver(fresh))
			consumer := PostEventConsumer{userService: service, identityResolver: cached}
			consumer.hydrateAuthorOpportunistically(context.Background(), did)
			require.Len(t, repo.rows, 1)
			row := repo.rows[did]
			assert.Equal(t, users.IndexSourceAuthorHydration, row.IndexSource)
			assert.Equal(t, "current.example.com", row.Handle)
			assert.Equal(t, untrustedPDS, row.PDSURL)
		})
	}
}

type independentDocument struct {
	*mockIdentityResolverForUser
	document    identity.DeclaredIdentity
	documentErr error
}

func (r independentDocument) ResolveDeclaredIdentity(context.Context, string) (*identity.DeclaredIdentity, error) {
	if r.documentErr != nil {
		return nil, r.documentErr
	}
	return &r.document, nil
}

func freshBridgeAnswers() independentDocument {
	return independentDocument{
		mockIdentityResolverForUser: &mockIdentityResolverForUser{identities: map[string]*identity.Identity{debouncedUserDID: {DID: debouncedUserDID, Handle: bridgedHandle, PDSURL: trustedBridgePDS}}},
		document:                    identity.DeclaredIdentity{DID: debouncedUserDID, DeclaredHandle: bridgedHandle, PDSURL: trustedBridgePDS},
	}
}

func TestFreshAccountBridgeDiscovery(t *testing.T) {
	for _, scenario := range []string{"negative cache", "moved off bridge", "unverified handle", "document outage", "origin with different handle", "origin with different endpoint"} {
		t.Run(scenario, func(t *testing.T) {
			event := originProfileEvent("create")
			event.Commit.Record["pdsUrl"] = untrustedPDS
			cached := freshBridgeAnswers().mockIdentityResolverForUser
			fresh := freshBridgeAnswers()
			verified := fresh.identities[event.Did]
			switch scenario {
			case "origin with different handle":
				fresh.document.DeclaredHandle = "another.tdpl.io"
			case "origin with different endpoint":
				fresh.document.PDSURL = "https://second.tdpl.io"
			default:
				event.Commit.Record = map[string]any{"displayName": "Profile", "pdsUrl": untrustedPDS}
				switch scenario {
				case "negative cache":
					cached.resolveErr = &identity.ErrNotFound{Identifier: event.Did}
				case "moved off bridge":
					fresh.document.PDSURL = untrustedPDS
					verified.PDSURL = untrustedPDS
				case "unverified handle":
					verified.Handle = "handle.invalid"
				case "document outage":
					fresh.documentErr = context.DeadlineExceeded
				}
			}
			service := newMockUserService()
			trust := NewBridgeTrust([]string{trustedBridgePDS, "https://second.tdpl.io"})
			consumer := NewUserEventConsumer(service, cached, WithUserBridgeTrust(trust), WithUserUncachedIdentityResolver(fresh))
			err := consumer.HandleEvent(context.Background(), event)
			if scenario == "negative cache" {
				require.NoError(t, err)
				row := service.users[event.Did]
				require.NotNil(t, row)
				assert.Equal(t, bridgedHandle, row.Handle)
				assert.Equal(t, trustedBridgePDS, row.PDSURL)
				assert.Equal(t, "Profile", row.DisplayName)
				return
			}
			if scenario == "document outage" {
				assert.ErrorIs(t, err, ErrUnresolvedReference)
			}
			if scenario == "moved off bridge" || scenario == "unverified handle" {
				assert.NoError(t, err)
			}
			assert.Empty(t, service.users, "cached or split bridge evidence admitted a profile")
		})
	}
}

type failingAccountRows struct {
	authorRows
	users.ErasureMarkerStore
	err error
}

func (r *failingAccountRows) IsAccountDeleted(context.Context, string) (bool, error) {
	return false, nil
}

func (r *failingAccountRows) PromoteHydratedAuthor(context.Context, string, string, string) error {
	return r.err
}

func (r *failingAccountRows) Create(context.Context, *users.User) (*users.User, error) {
	return nil, r.err
}

type boundedDocument struct {
	independentDocument
	t             *testing.T
	reads         int
	firstDeadline time.Time
}

func (r *boundedDocument) ResolveDeclaredIdentity(ctx context.Context, did string) (*identity.DeclaredIdentity, error) {
	r.reads++
	deadline, ok := ctx.Deadline()
	assert.True(r.t, ok && time.Until(deadline) <= identityResolveTimeout, "document read %d must be bounded", r.reads)
	if r.reads == 1 {
		r.firstDeadline = deadline
	} else {
		assert.False(r.t, deadline.After(r.firstDeadline), "profile lookups must share one budget")
	}
	return r.independentDocument.ResolveDeclaredIdentity(ctx, did)
}

func TestFreshAccountProfileIndexRetry(t *testing.T) {
	for _, scenario := range []string{"discovery", "promotion"} {
		t.Run(scenario, func(t *testing.T) {
			fresh := &boundedDocument{independentDocument: freshBridgeAnswers(), t: t}
			repo := &failingAccountRows{err: errors.New("database unavailable")}
			wantReads := 2
			if scenario == "promotion" {
				repo.rows = map[string]users.User{debouncedUserDID: {DID: debouncedUserDID, IndexSource: users.IndexSourceAuthorHydration, Handle: bridgedHandle, PDSURL: trustedBridgePDS}}
				wantReads = 1
			}
			service := users.NewUserService(repo, fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh))
			consumer := NewUserEventConsumer(service, fresh, WithUserBridgeTrust(NewBridgeTrust([]string{trustedBridgePDS})), WithUserUncachedIdentityResolver(fresh))
			err := consumer.HandleEvent(context.Background(), originProfileEvent("create"))
			assert.Equal(t, wantReads, fresh.reads)
			assert.ErrorIs(t, err, repo.err)
			assert.NotErrorIs(t, err, ErrUnresolvedReference)
			assert.NotErrorIs(t, err, ErrPermanentEvent)
		})
	}
}

func TestFreshAccountNoPDSRefresh(t *testing.T) {
	for _, scenario := range []string{"subject", "declaration", "outage", "endpoint"} {
		t.Run(scenario, func(t *testing.T) {
			fresh := freshBridgeAnswers()
			fresh.identities[debouncedUserDID].PDSURL = ""
			fresh.document.PDSURL = ""
			switch scenario {
			case "subject":
				fresh.document.DID = "did:plc:other"
			case "declaration":
				fresh.document.DeclaredHandle = "other.tdpl.io"
			case "outage":
				fresh.documentErr = context.DeadlineExceeded
			case "endpoint":
				fresh.document.PDSURL = trustedBridgePDS
			}
			fixture := newDebouncedUserConsumer(fresh)
			assert.Error(t, fixture.consumer.HandleEvent(t.Context(), debounceIdentityEvent()))
			assert.Empty(t, fixture.service.updatedHandles)
		})
	}
}

func TestFreshAccountRefreshChecksDocument(t *testing.T) {
	for _, scenario := range []string{"other subject", "document outage", "different endpoint"} {
		t.Run(scenario, func(t *testing.T) {
			fresh := freshBridgeAnswers()
			switch scenario {
			case "other subject":
				fresh.document.DID = "did:plc:unrelated"
			case "document outage":
				fresh.documentErr = context.DeadlineExceeded
			case "different endpoint":
				fresh.document.PDSURL = untrustedPDS
			}
			fixture := newDebouncedUserConsumer(fresh)
			err := fixture.consumer.HandleEvent(context.Background(), debounceIdentityEvent())
			if scenario == "document outage" {
				assert.ErrorIs(t, err, ErrUnresolvedReference)
			}
			assert.Empty(t, fixture.service.updatedHandles, "identity event wrote a handle without matching document evidence")
		})
	}
}
