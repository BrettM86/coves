package communities_test

import (
	"context"
	"errors"
	"testing"

	"Coves/internal/core/communities"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// New communities get the bare handle {name}.{domain} and share the
// instance's handle namespace with users, while legacy communities keep
// c-{name}.{domain}. LocalNameTaken is the one answer to "does a community
// here hold this name", whichever shape holds it.
func TestLocalNameTaken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		desc      string
		community *communities.Community
		name      string
		want      bool
	}{
		{
			desc:      "a new community, by its (name, origin) pair",
			community: &communities.Community{DID: "did:plc:new", Handle: "gardening.coves.example", Name: "gardening", Origin: "coves.example"},
			name:      "gardening",
			want:      true,
		},
		{
			desc:      "a legacy community stored with an origin",
			community: &communities.Community{DID: "did:plc:legacy", Handle: "c-gardening.coves.example", Name: "gardening", Origin: "coves.example"},
			name:      "Gardening",
			want:      true,
		},
		{
			desc:      "a legacy community indexed before the origin column, by its c- handle",
			community: &communities.Community{DID: "did:plc:old", Handle: "c-gardening.coves.example", Name: "gardening"},
			name:      "gardening",
			want:      true,
		},
		{
			desc:      "a bare handle with no origin",
			community: &communities.Community{DID: "did:plc:bare", Handle: "gardening.coves.example", Name: "gardening"},
			name:      "gardening",
			want:      true,
		},
		{
			desc:      "the same name on another instance does not count",
			community: &communities.Community{DID: "did:plc:remote", Handle: "gardening.other.example", Name: "gardening", Origin: "other.example"},
			name:      "gardening",
			want:      false,
		},
		{
			desc:      "a different name",
			community: &communities.Community{DID: "did:plc:cats", Handle: "cats.coves.example", Name: "cats", Origin: "coves.example"},
			name:      "gardening",
			want:      false,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			repo := newFakeCommunityRepo()
			repo.seed(tc.community)

			taken, err := communities.LocalNameTaken(ctx, repo, tc.name, "coves.example")
			require.NoError(t, err)
			assert.Equal(t, tc.want, taken)
		})
	}

	t.Run("a repository failure is returned, never read as free", func(t *testing.T) {
		t.Parallel()
		repo := newFakeCommunityRepo()
		repo.err = errors.New("database is down")

		taken, err := communities.LocalNameTaken(ctx, repo, "gardening", "coves.example")
		require.Error(t, err)
		assert.False(t, taken)
	})

	t.Run("a failure on the handle lookup is returned, never read as free", func(t *testing.T) {
		t.Parallel()
		dbDown := errors.New("database is down")
		repo := &handleLookupFailingRepo{fakeCommunityRepo: newFakeCommunityRepo(), err: dbDown}

		taken, err := communities.LocalNameTaken(ctx, repo, "gardening", "coves.example")
		require.ErrorIs(t, err, dbDown)
		assert.False(t, taken)
	})

	t.Run("a repository that cannot count unhosted communities is an error, never read as free", func(t *testing.T) {
		t.Parallel()
		repo := struct{ communities.Repository }{newFakeCommunityRepo()}

		taken, err := communities.LocalNameTaken(ctx, repo, "gardening", "coves.example")
		require.Error(t, err)
		assert.False(t, taken)
	})

	t.Run("two communities sharing the (name, origin) pair hold the name", func(t *testing.T) {
		t.Parallel()
		repo := newFakeCommunityRepo()
		repo.seed(&communities.Community{DID: "did:plc:one", Handle: "gardening.coves.example", Name: "gardening", Origin: "coves.example"})
		repo.seed(&communities.Community{DID: "did:plc:two", Handle: "c-gardening.coves.example", Name: "gardening", Origin: "coves.example"})

		taken, err := communities.LocalNameTaken(ctx, repo, "gardening", "coves.example")
		require.NoError(t, err)
		assert.True(t, taken)
	})
}

// handleLookupFailingRepo answers the (name, origin) lookup normally and fails
// every handle lookup, the second step LocalNameTaken takes.
type handleLookupFailingRepo struct {
	*fakeCommunityRepo
	err error
}

func (r *handleLookupFailingRepo) GetDIDByHandle(context.Context, string) (string, error) {
	return "", r.err
}

func (r *handleLookupFailingRepo) GetDIDByHandleIncludingUnhosted(context.Context, string) (string, error) {
	return "", r.err
}

// A legacy community holds c-gardening, so the bare handle a new "gardening"
// would provision is free on the PDS. The create must still refuse the name:
// one instance, one community per name.
func TestCreateCommunity_RefusesTheNameOfALegacyCommunity(t *testing.T) {
	t.Parallel()
	service, repo := newValidationService(t)
	repo.seed(&communities.Community{
		DID: "did:plc:legacy", Handle: "c-gardening." + fakeInstanceDomain, Name: "gardening",
	})

	_, err := service.CreateCommunity(context.Background(), aValidCreateRequest())
	require.ErrorIs(t, err, communities.ErrHandleTaken)
	assert.NotContains(t, err.Error(), reachedProvisioning, "the PDS must not be asked for an account")
}
