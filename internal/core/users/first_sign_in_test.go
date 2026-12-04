package users

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// TestShouldShowFirstSignIn_Rule pins the rule: the flow is shown only to an
// eligible user who has not completed or skipped it.
func TestShouldShowFirstSignIn_Rule(t *testing.T) {
	const did = "did:plc:firstsigninrule"
	completedAt := time.Date(2026, time.November, 1, 9, 30, 0, 0, time.UTC)

	tests := []struct {
		name  string
		state FirstSignInState
		want  bool
	}{
		{name: "eligible, never completed", state: FirstSignInState{Eligible: true}, want: true},
		{name: "eligible, completed", state: FirstSignInState{Eligible: true, CompletedAt: &completedAt}, want: false},
		{name: "not eligible, never completed", state: FirstSignInState{Eligible: false}, want: false},
		{name: "not eligible, completed", state: FirstSignInState{Eligible: false, CompletedAt: &completedAt}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRepo := new(MockUserRepository)
			mockRepo.On("GetFirstSignInState", mock.Anything, did).Return(tt.state, nil).Once()
			service := NewUserService(mockRepo, new(MockIdentityResolver), "https://default.pds", nil, "")

			show, err := service.ShouldShowFirstSignIn(context.Background(), did)

			require.NoError(t, err)
			assert.Equal(t, tt.want, show)
			mockRepo.AssertExpectations(t)
		})
	}
}

func TestShouldShowFirstSignIn_PropagatesRepositoryError(t *testing.T) {
	const did = "did:plc:firstsigninmissing"
	mockRepo := new(MockUserRepository)
	mockRepo.On("GetFirstSignInState", mock.Anything, did).Return(FirstSignInState{}, ErrUserNotFound).Once()
	service := NewUserService(mockRepo, new(MockIdentityResolver), "https://default.pds", nil, "")

	show, err := service.ShouldShowFirstSignIn(context.Background(), did)

	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrUserNotFound), "got %v", err)
	assert.False(t, show)
	mockRepo.AssertExpectations(t)
}

// TestGetProfile_HasNoFirstSignInState guards that the first-sign-in state
// stays private UI state: the profile view of a fully populated user carries
// no key naming it.
func TestGetProfile_HasNoFirstSignInState(t *testing.T) {
	const did = "did:plc:profilefirstsignin"
	mockRepo := new(MockUserRepository)
	mockRepo.On("GetByDID", mock.Anything, did).Return(&User{
		DID:            did,
		Handle:         "erin.coves.social",
		PDSURL:         "https://test.pds",
		DisplayName:    "Erin",
		Description:    "Hello",
		AvatarCID:      "bafkreiabc123avatar",
		BannerCID:      "bafkreixyz789banner",
		Origin:         "lemmy.example",
		OriginUsername: "erin",
		OriginURL:      "https://lemmy.example/u/erin",
		OriginSoftware: "lemmy",
		IndexSource:    IndexSourceAccount,
		CreatedAt:      time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC),
		UpdatedAt:      time.Date(2026, time.November, 2, 0, 0, 0, 0, time.UTC),
	}, nil)
	mockRepo.On("GetProfileStats", mock.Anything, did).Return(&ProfileStats{
		PostCount: 1, CommentCount: 2, CommunityCount: 3, MembershipCount: 4, Reputation: 5,
	}, nil)
	service := NewUserService(mockRepo, new(MockIdentityResolver), "https://default.pds", nil, "")

	profile, err := service.GetProfile(context.Background(), did)
	require.NoError(t, err)
	body, err := json.Marshal(profile)
	require.NoError(t, err)

	assert.NotRegexp(t, `(?i)"[^"]*first.?sign.?in[^"]*"\s*:`, string(body),
		"the profile view must not carry the first-sign-in state")
}
