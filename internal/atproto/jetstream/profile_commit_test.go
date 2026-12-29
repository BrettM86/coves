package jetstream

import (
	"context"
	"testing"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/users"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

type promotionProjection struct {
	recoveryProjection
	version  int64
	writeErr error
}

func (p *promotionProjection) ProfileProgress(context.Context, string) (users.ProfileProgress, error) {
	return users.ProfileProgress{}, nil
}

func (p *promotionProjection) AccountSnapshot(context.Context, string) (users.AccountSnapshot, error) {
	return users.AccountSnapshot{DID: debouncedUserDID, Handle: bridgedHandle, HasUser: true, Version: p.version}, nil
}

func (p *promotionProjection) RecordEndpoint(_ context.Context, doc *identity.DeclaredIdentity, _ bool) error {
	if p.writeErr != nil {
		return p.writeErr
	}
	p.version++
	p.user.PDSURL = doc.PDSURL
	return nil
}

func (p *promotionProjection) UpdateProfile(ctx context.Context, did string, input users.UpdateProfileInput) (*users.User, error) {
	before, _ := users.LookupSnapshot(ctx)
	if before.Version != p.version {
		return nil, users.ErrIdentityChanged
	}
	if pending, ok := users.PendingProfile(ctx); ok && pending.RejectedDocument != nil {
		p.version++
	}
	return p.recoveryProjection.UpdateProfile(ctx, did, input)
}

func TestProfilePromotionRejection(t *testing.T) {
	for _, scenario := range []string{"native", "off domain", "unresolved bridge", "missing service", "wrong subject", "timeout", "cancelled", "lost version", "lost lifetime", "route conflict"} {
		t.Run(scenario, func(t *testing.T) {
			repo := &promotionProjection{version: 1}
			repo.user = users.User{DID: debouncedUserDID, Handle: bridgedHandle, PDSURL: trustedBridgePDS, IndexSource: users.IndexSourceAuthorHydration, DisplayName: "prior"}
			fresh := freshBridgeAnswers()
			fresh.document.PDSURL = untrustedPDS
			fresh.identities[debouncedUserDID].Handle = identity.InvalidHandle
			switch scenario {
			case "off domain":
				fresh.document.PDSURL, fresh.document.DeclaredHandle = trustedBridgePDS, "outside.example.org"
			case "unresolved bridge":
				fresh.document.PDSURL = trustedBridgePDS
			case "missing service":
				fresh.document.PDSURL = ""
			case "wrong subject":
				fresh.document.DID = "did:plc:other"
			case "timeout":
				fresh.resolveErr = context.DeadlineExceeded
			case "cancelled":
				fresh.resolveErr = context.Canceled
			case "lost version":
				repo.writeErr = users.ErrIdentityChanged
			case "lost lifetime":
				repo.writeErr = users.ErrLifetimeChanged
			case "route conflict":
				repo.writeErr = users.ErrHandleAlreadyTaken
			}
			fresh.identities[debouncedUserDID].PDSURL = fresh.document.PDSURL
			service := users.NewUserService(repo, fresh, "", nil, "", users.WithUncachedIdentityResolver(fresh))
			feed := NewUserEventConsumer(service, fresh, WithUserRevGate(NewRevGate(nil)), WithUserUncachedIdentityResolver(fresh), WithUserBridgeTrust(NewBridgeTrust([]string{trustedBridgePDS})))
			event := originProfileEvent("update")
			event.Commit.Rev = testkit.TID()
			err := feed.HandleEvent(t.Context(), event)
			if scenario == "native" || scenario == "off domain" {
				require.NoError(t, err)
				require.Equal(t, "Bridge Name", repo.user.DisplayName)
				require.Equal(t, int64(2), repo.version, "one observation cannot advance the fence twice")
			} else {
				require.ErrorIs(t, err, ErrUnresolvedReference)
				require.Equal(t, "prior", repo.user.DisplayName)
				if scenario == "wrong subject" || scenario == "missing service" || repo.writeErr != nil {
					require.Equal(t, int64(1), repo.version)
					require.Equal(t, trustedBridgePDS, repo.user.PDSURL)
				}
			}
			require.Empty(t, repo.user.Origin)
		})
	}
}

type rejectedProfileService struct {
	*mockUserService
	accountOwner
	discoveries int
}

func (s *rejectedProfileService) BeginDiscovery(ctx context.Context, _ string) (context.Context, func(), error) {
	s.discoveries++
	return ctx, nil, users.ErrLifetimeChanged
}

func TestOrderedProfileEnvelope(t *testing.T) {
	for _, invalid := range []string{"did", "collection", "key", "empty key", "revision", "operation"} {
		t.Run(invalid, func(t *testing.T) {
			event := originProfileEvent("create")
			event.Commit.Rev = testkit.TID()
			switch invalid {
			case "did":
				event.Did = "did:plc:bad/path"
			case "collection":
				event.Commit.Collection = "app.bsky.actor.profile"
			case "key":
				event.Commit.RKey = "Self"
			case "empty key":
				event.Commit.RKey = ""
			case "revision":
				event.Commit.Rev = "zzzzzzzzzzzzz"
			case "operation":
				event.Commit.Operation = "replace"
			}
			service := &rejectedProfileService{mockUserService: newMockUserService()}
			fresh := freshBridgeAnswers()
			consumer := NewUserEventConsumer(service, fresh, WithUserUncachedIdentityResolver(fresh))
			_ = consumer.HandleEvent(t.Context(), event)
			require.Zero(t, service.discoveries)
			require.Zero(t, fresh.calls)
			require.Empty(t, service.updatedCalls)
		})
	}
}

func TestOrderedProfileSnapshot(t *testing.T) {
	service := newMockUserService()
	row := &users.User{DID: debouncedUserDID, PDSURL: untrustedPDS, DisplayName: "old", Description: "previous", AvatarCID: "old", BannerCID: "previous"}
	service.users[row.DID] = row
	event := originProfileEvent("update")
	event.Commit.Rev = testkit.TID()
	event.Commit.Record = map[string]any{"$type": CovesProfileCollection, "avatar": map[string]any{"ref": map[string]any{"$link": "invalid"}}}
	require.NoError(t, NewUserEventConsumer(service, freshBridgeAnswers()).HandleEvent(t.Context(), event))
	require.Empty(t, row.DisplayName)
	require.Empty(t, row.Description)
	require.Empty(t, row.AvatarCID)
	require.Empty(t, row.BannerCID)
	require.Len(t, service.updatedCalls, 1)
	input := service.updatedCalls[0]
	for _, field := range []*string{input.Origin, input.OriginUsername, input.OriginSoftware, input.OriginURL} {
		require.NotNil(t, field)
		require.Empty(t, *field)
	}
}
