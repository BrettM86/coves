package communities_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"Coves/internal/core/communities"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A viewer's creation allowance is read from the creates counted against them
// on this instance over the rolling 7 days: how many of the per-account limit
// are left, and when the next one frees up. Instance admins and an instance
// with no per-account limit are unlimited.

const (
	allowanceViewerA = "did:plc:allowancevieweraaaaaaaa"
	allowanceViewerB = "did:plc:allowanceviewerbbbbbbbb"
	allowanceAdmin   = "did:plc:allowanceadmin000000000"
)

var (
	allowanceT1 = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	allowanceT2 = time.Date(2026, 11, 21, 11, 0, 0, 0, time.UTC)
	allowanceT3 = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	allowanceT4 = time.Date(2026, 11, 23, 13, 0, 0, 0, time.UTC)
	allowanceT5 = time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	allowanceT6 = time.Date(2026, 11, 25, 15, 0, 0, 0, time.UTC)
)

func allowanceTime(value time.Time) *time.Time { return &value }

func TestCreationAllowance_LimitedViewer(t *testing.T) {
	for _, test := range []struct {
		name         string
		perAccount   int
		viewerATimes []time.Time
		want         communities.CreationAllowance
	}{
		{
			name:         "one create of four",
			perAccount:   4,
			viewerATimes: []time.Time{allowanceT1},
			want: communities.CreationAllowance{
				Limited: true, Limit: 4, Remaining: 3,
				NextAvailableAt: allowanceTime(time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)),
			},
		},
		{
			name:         "two creates of four frees the oldest first",
			perAccount:   4,
			viewerATimes: []time.Time{allowanceT1, allowanceT2},
			want: communities.CreationAllowance{
				Limited: true, Limit: 4, Remaining: 2,
				NextAvailableAt: allowanceTime(time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)),
			},
		},
		{
			name:         "at the limit",
			perAccount:   4,
			viewerATimes: []time.Time{allowanceT1, allowanceT2, allowanceT3, allowanceT4},
			want: communities.CreationAllowance{
				Limited: true, Limit: 4, Remaining: 0,
				NextAvailableAt: allowanceTime(time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)),
			},
		},
		{
			name:         "over the limit is never negative and waits for the count to drop below it",
			perAccount:   4,
			viewerATimes: []time.Time{allowanceT1, allowanceT2, allowanceT3, allowanceT4, allowanceT5, allowanceT6},
			want: communities.CreationAllowance{
				Limited: true, Limit: 4, Remaining: 0,
				NextAvailableAt: allowanceTime(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)),
			},
		},
		{
			name:         "no creates has no next time",
			perAccount:   4,
			viewerATimes: nil,
			want:         communities.CreationAllowance{Limited: true, Limit: 4, Remaining: 4},
		},
		{
			name:         "configured limit of two",
			perAccount:   2,
			viewerATimes: []time.Time{allowanceT1},
			want: communities.CreationAllowance{
				Limited: true, Limit: 2, Remaining: 1,
				NextAvailableAt: allowanceTime(time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)),
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newCommunityMediaHarness(t,
				communities.WithCreationLimits(communities.CreationLimits{PerAccountPerWeek: test.perAccount, InstancePerHour: 41}),
				communities.WithCreationLimitExemption(fakeInstanceAdmins{allowanceAdmin: true}))
			// Viewer B is over the limit, so an answer built from B's creates
			// cannot pass for A's.
			h.repo.recentCreateTimes = map[string][]time.Time{
				allowanceViewerA: test.viewerATimes,
				allowanceViewerB: {allowanceT1, allowanceT2, allowanceT3, allowanceT4, allowanceT5},
			}

			allowance, err := h.service.CreationAllowance(context.Background(), allowanceViewerA)

			require.NoError(t, err)
			assert.Equal(t, test.want, allowance)
			call, err := h.repo.onlyCallTo("ListRecentCommunityCreateTimes")
			require.NoError(t, err)
			assert.Equal(t, []any{allowanceViewerA, "did:web:coves.example"}, call.args,
				"the count must be the viewer's creates hosted by this instance")
		})
	}
}

func TestCreationAllowance_Unlimited(t *testing.T) {
	for _, test := range []struct {
		name       string
		perAccount int
		viewer     string
	}{
		{name: "instance admin", perAccount: 4, viewer: allowanceAdmin},
		{name: "no per-account limit", perAccount: 0, viewer: allowanceViewerA},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newCommunityMediaHarness(t,
				communities.WithCreationLimits(communities.CreationLimits{PerAccountPerWeek: test.perAccount, InstancePerHour: 41}),
				communities.WithCreationLimitExemption(fakeInstanceAdmins{allowanceAdmin: true}))
			// An unlimited viewer's allowance does not depend on the
			// repository, so a failing one must not fail it.
			h.repo.err = errors.New("repository must not be needed")

			allowance, err := h.service.CreationAllowance(context.Background(), test.viewer)

			require.NoError(t, err)
			assert.Equal(t, communities.CreationAllowance{Limited: false}, allowance)
		})
	}
}

func TestCreationAllowance_RepositoryErrorIsReturned(t *testing.T) {
	h := newCommunityMediaHarness(t,
		communities.WithCreationLimits(communities.CreationLimits{PerAccountPerWeek: 4, InstancePerHour: 41}))
	repositoryFailure := errors.New("creation allowance repository failure")
	h.repo.err = repositoryFailure

	_, err := h.service.CreationAllowance(context.Background(), allowanceViewerA)

	require.ErrorIs(t, err, repositoryFailure)
}
