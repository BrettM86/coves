package users

import (
	"context"
	"testing"
	"time"

	"Coves/internal/core/accountbans"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// cannedAccountBan answers every ActiveBan with ban.
type cannedAccountBan struct{ ban *accountbans.Ban }

func (c cannedAccountBan) ActiveBan(context.Context, string) (*accountbans.Ban, error) {
	return c.ban, nil
}

func TestGetProfileForViewer_AggregatorFlag(t *testing.T) {
	const aggregatorDID = "did:plc:aggregatorprofile"
	aggregator := &User{
		DID:        aggregatorDID,
		Handle:     "aggregator.test",
		PDSURL:     "https://pds.example.com",
		CreatedAt:  time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
		Aggregator: true,
	}
	newService := func(opts ...UserServiceOption) UserService {
		repo := new(MockUserRepository)
		repo.On("GetByDID", mock.Anything, aggregatorDID).Return(aggregator, nil)
		repo.On("GetProfileStats", mock.Anything, aggregatorDID).Return(&ProfileStats{}, nil)
		return NewUserService(repo, new(MockIdentityResolver), "https://pds.example.com", nil, "", opts...)
	}

	t.Run("aggregator profile is flagged", func(t *testing.T) {
		profile, err := newService().GetProfileForViewer(context.Background(), aggregatorDID, "did:plc:viewer")
		require.NoError(t, err)
		assert.True(t, profile.Aggregator)
	})

	t.Run("suspended profile other viewers read is not flagged", func(t *testing.T) {
		banned := cannedAccountBan{ban: &accountbans.Ban{ActionID: "action", Reason: "spam"}}
		profile, err := newService(WithAccountBans(banned)).GetProfileForViewer(context.Background(), aggregatorDID, "did:plc:viewer")
		require.NoError(t, err)
		require.Equal(t, AccountStatusSuspended, profile.AccountStatus)
		assert.False(t, profile.Aggregator)
	})
}
