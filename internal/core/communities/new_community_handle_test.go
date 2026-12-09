package communities_test

import (
	"testing"

	"Coves/internal/core/communities"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The PDS refuses reserved words (nba, tech, news...) as the label in front
// of the service domain, so a community with such a name keeps the legacy c-
// handle while every other new community gets the bare one.
func TestNewCommunityHandle(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"gardening", "gardening.coves.social"},
		{"Gardening", "gardening.coves.social"},
		{"nba", "c-nba.coves.social"},
		{"Tech", "c-tech.coves.social"},
		{"news", "c-news.coves.social"},
	} {
		assert.Equal(t, tc.want, communities.NewCommunityHandle(tc.name, "coves.social"), tc.name)
	}
}

func TestPrepareCommunityAccount_ReservedNameGetsLegacyHandle(t *testing.T) {
	provisioner := communities.NewPDSAccountProvisioner("coves.social", "https://pds.example")

	reserved, err := provisioner.PrepareCommunityAccount("tech")
	require.NoError(t, err)
	assert.Equal(t, "c-tech.coves.social", reserved.Handle)
	assert.Equal(t, "tech", reserved.Name, "the name, which links use, stays bare")

	plain, err := provisioner.PrepareCommunityAccount("gardening")
	require.NoError(t, err)
	assert.Equal(t, "gardening.coves.social", plain.Handle)
}
