package discover

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// nonHostedRun returns count non-hosted posts n01, n02, ... each in its own
// community, ranked 100, 99, ... so every one outranks the low hosted posts
// used below even after repetition penalties.
func nonHostedRun(count int) []DiscoverHotCandidate {
	result := make([]DiscoverHotCandidate, count)
	for i := range result {
		uri := fmt.Sprintf("n%02d", i+1)
		result[i] = candidate(uri, "community-"+uri, float64(100-i))
	}
	return result
}

func withCandidates(groups ...[]DiscoverHotCandidate) []DiscoverHotCandidate {
	var result []DiscoverHotCandidate
	for _, group := range groups {
		result = append(result, group...)
	}
	return result
}

// TestSelectDiscoverHotHostedFloor covers the hosted floor: after nine
// emissions without a hosted post, the tenth is the best eligible hosted
// stream head, even when non-hosted heads outrank it.
func TestSelectDiscoverHotHostedFloor(t *testing.T) {
	t.Parallel()

	newer := hostedCandidate("at://g/a", "g", 2, true)
	newer.CreatedAt = selectorCreatedAt.Add(time.Minute)
	penalizedNewer := hostedCandidate("h1", "h", 3, true)
	penalizedNewer.CreatedAt = selectorCreatedAt.Add(time.Minute)
	excludedHead := hostedCandidate("h1", "h", 5, true)
	excludedHead.Excluded = true
	onlyExcluded := hostedCandidate("h1", "h", 5, true)
	onlyExcluded.Excluded = true
	eligibleNotHosted := candidate("x1", "x", 1)
	eligibleNotHosted.HostedFloorEligible = true

	tests := []struct {
		name                     string
		candidates               []DiscoverHotCandidate
		state                    DiscoverHotSelectionState
		limit                    int
		wantURIs                 []string
		wantPostsSinceHosted     int
		wantRecentCommunitiesSet bool
		wantRecentCommunities    []string
	}{
		{
			// B1
			name:                 "tenth emission is a hosted head that non-hosted heads outrank",
			candidates:           withCandidates(nonHostedRun(12), []DiscoverHotCandidate{hostedCandidate("h1", "h", 1, true)}),
			limit:                12,
			wantURIs:             []string{"n01", "n02", "n03", "n04", "n05", "n06", "n07", "n08", "n09", "h1", "n10", "n11"},
			wantPostsSinceHosted: 2,
		},
		{
			// B1
			name: "best penalized hosted head is forced among several",
			candidates: withCandidates(nonHostedRun(12), []DiscoverHotCandidate{
				hostedCandidate("h1", "h", 2, true),
				hostedCandidate("g1", "g", 3, true),
				hostedCandidate("f1", "f", 1, true),
			}),
			limit:                12,
			wantURIs:             []string{"n01", "n02", "n03", "n04", "n05", "n06", "n07", "n08", "n09", "g1", "n10", "n11"},
			wantPostsSinceHosted: 2,
		},
		{
			// B2: h1 ranks between n03 and n04, so it is chosen naturally at
			// position 4; the next forced hosted post is then position 14.
			name: "naturally chosen hosted post resets the count",
			candidates: withCandidates(nonHostedRun(14), []DiscoverHotCandidate{
				hostedCandidate("h1", "h", 97.5, true),
				hostedCandidate("h2", "h", 1, true),
			}),
			limit: 15,
			wantURIs: []string{
				"n01", "n02", "n03", "h1", "n04", "n05", "n06", "n07", "n08",
				"n09", "n10", "n11", "n12", "h2", "n13",
			},
			wantPostsSinceHosted: 1,
		},
		{
			// B3: after the only hosted post is forced, selection returns to
			// normal order and the count saturates at nine.
			name:       "no eligible hosted post remaining keeps normal order",
			candidates: withCandidates(nonHostedRun(24), []DiscoverHotCandidate{hostedCandidate("h1", "h", 1, true)}),
			limit:      25,
			wantURIs: []string{
				"n01", "n02", "n03", "n04", "n05", "n06", "n07", "n08", "n09", "h1",
				"n10", "n11", "n12", "n13", "n14", "n15", "n16", "n17", "n18", "n19",
				"n20", "n21", "n22", "n23", "n24",
			},
			wantPostsSinceHosted: 9,
		},
		{
			// B4
			name:                 "hosted post that is not floor-eligible is never forced",
			candidates:           withCandidates(nonHostedRun(12), []DiscoverHotCandidate{hostedCandidate("h1", "h", -0.5, false)}),
			limit:                12,
			wantURIs:             []string{"n01", "n02", "n03", "n04", "n05", "n06", "n07", "n08", "n09", "n10", "n11", "n12"},
			wantPostsSinceHosted: 9,
		},
		{
			// B4: h1 is emitted naturally once only negative non-hosted posts
			// remain; it resets the count from 7 to 0, and n03 then makes it 1.
			name: "naturally emitted hosted post that is not floor-eligible still resets the count",
			candidates: []DiscoverHotCandidate{
				candidate("n01", "community-n01", 2),
				candidate("n02", "community-n02", 1),
				hostedCandidate("h1", "h", -0.1, false),
				candidate("n03", "community-n03", -0.2),
			},
			state:                DiscoverHotSelectionState{PostsSinceHosted: 5},
			limit:                4,
			wantURIs:             []string{"n01", "n02", "h1", "n03"},
			wantPostsSinceHosted: 1,
		},
		{
			// B5: h1's 4 is penalized to 4 / (1 + 2*0.5) = 2, below g1's 3.
			name: "forced pick compares hosted heads by penalized rank",
			candidates: []DiscoverHotCandidate{
				candidate("n01", "community-n01", 100),
				hostedCandidate("h1", "h", 4, true),
				hostedCandidate("g1", "g", 3, true),
			},
			state:                DiscoverHotSelectionState{PostsSinceHosted: 9, RecentCommunities: []string{"h", "h"}},
			limit:                1,
			wantURIs:             []string{"g1"},
			wantPostsSinceHosted: 0,
		},
		{
			// B5: the forced g1 enters the window, so g2's 60 becomes
			// 60 / 1.5 = 40 and loses to n02's 50.
			name: "forced emission enters the recent-community window",
			candidates: []DiscoverHotCandidate{
				candidate("n01", "community-n01", 100),
				candidate("n02", "community-n02", 50),
				hostedCandidate("g1", "g", 70, true),
				hostedCandidate("g2", "g", 60, true),
			},
			state:                    DiscoverHotSelectionState{PostsSinceHosted: 9},
			limit:                    4,
			wantURIs:                 []string{"g1", "n01", "n02", "g2"},
			wantPostsSinceHosted:     0,
			wantRecentCommunitiesSet: true,
			wantRecentCommunities:    []string{"g", "community-n01", "community-n02", "g"},
		},
		{
			// B6
			name: "excluded hosted head is skipped and the next post of its stream is forced",
			candidates: []DiscoverHotCandidate{
				candidate("n01", "community-n01", 100),
				excludedHead,
				hostedCandidate("h2", "h", 1, true),
			},
			state:                DiscoverHotSelectionState{PostsSinceHosted: 9},
			limit:                1,
			wantURIs:             []string{"h2"},
			wantPostsSinceHosted: 0,
		},
		{
			// B6 and B7: nothing to force, so the count stays saturated at nine.
			name: "all hosted posts excluded forces nothing",
			candidates: []DiscoverHotCandidate{
				candidate("n01", "community-n01", 100),
				candidate("n02", "community-n02", 99),
				onlyExcluded,
			},
			state:                DiscoverHotSelectionState{PostsSinceHosted: 9},
			limit:                2,
			wantURIs:             []string{"n01", "n02"},
			wantPostsSinceHosted: 9,
		},
		{
			// B7
			name:                 "input count of nine forces the first pick",
			candidates:           withCandidates(nonHostedRun(3), []DiscoverHotCandidate{hostedCandidate("h1", "h", 1, true)}),
			state:                DiscoverHotSelectionState{PostsSinceHosted: 9},
			limit:                1,
			wantURIs:             []string{"h1"},
			wantPostsSinceHosted: 0,
		},
		{
			// B7
			name:                 "count saturates at nine",
			candidates:           nonHostedRun(15),
			limit:                15,
			wantURIs:             []string{"n01", "n02", "n03", "n04", "n05", "n06", "n07", "n08", "n09", "n10", "n11", "n12", "n13", "n14", "n15"},
			wantPostsSinceHosted: 9,
		},
		{
			// B11
			name: "forced pick resets the count after exactly one emission",
			candidates: withCandidates(nonHostedRun(2), []DiscoverHotCandidate{
				hostedCandidate("h1", "h", 2, true),
				hostedCandidate("g1", "g", 1, true),
			}),
			state:                DiscoverHotSelectionState{PostsSinceHosted: 9},
			limit:                1,
			wantURIs:             []string{"h1"},
			wantPostsSinceHosted: 0,
		},
		{
			// B11: after the forced h1 the next pick is the top non-hosted
			// post, not the second hosted head.
			name: "forced pick is followed by a normal pick",
			candidates: withCandidates(nonHostedRun(2), []DiscoverHotCandidate{
				hostedCandidate("h1", "h", 2, true),
				hostedCandidate("g1", "g", 1, true),
			}),
			state:                DiscoverHotSelectionState{PostsSinceHosted: 9},
			limit:                2,
			wantURIs:             []string{"h1", "n01"},
			wantPostsSinceHosted: 1,
		},
		{
			// B4: only a post that is both Hosted and HostedFloorEligible is
			// forcible.
			name: "a floor-eligible flag without hosted is never forced",
			candidates: []DiscoverHotCandidate{
				candidate("n01", "community-n01", 100),
				eligibleNotHosted,
			},
			state:                DiscoverHotSelectionState{PostsSinceHosted: 9},
			limit:                1,
			wantURIs:             []string{"n01"},
			wantPostsSinceHosted: 9,
		},
		{
			// B6: the floor considers only each community's stream head; h1
			// heads h and is not floor-eligible, so the eligible h2 behind it
			// is not forced.
			name: "a downvoted hosted head keeps the floor from its community",
			candidates: []DiscoverHotCandidate{
				candidate("n01", "community-n01", 100),
				hostedCandidate("h1", "h", 5, false),
				hostedCandidate("h2", "h", 1, true),
			},
			state:                DiscoverHotSelectionState{PostsSinceHosted: 9},
			limit:                1,
			wantURIs:             []string{"n01"},
			wantPostsSinceHosted: 9,
		},
		{
			// B12
			name: "equal hosted heads break by newer creation time",
			candidates: []DiscoverHotCandidate{
				candidate("n01", "community-n01", 100),
				hostedCandidate("at://h/z", "h", 2, true),
				newer,
			},
			state:                DiscoverHotSelectionState{PostsSinceHosted: 9},
			limit:                1,
			wantURIs:             []string{"at://g/a"},
			wantPostsSinceHosted: 0,
		},
		{
			// B12
			name: "equal hosted heads with equal creation time break by URI descending",
			candidates: []DiscoverHotCandidate{
				candidate("n01", "community-n01", 100),
				hostedCandidate("at://g/a", "g", 2, true),
				hostedCandidate("at://h/z", "h", 2, true),
			},
			state:                DiscoverHotSelectionState{PostsSinceHosted: 9},
			limit:                1,
			wantURIs:             []string{"at://h/z"},
			wantPostsSinceHosted: 0,
		},
		{
			// B12: h1's 3 penalized by one prior h emission is 3 / 1.5 = 2,
			// equal to g1's 2; h1 is newer.
			name: "equal penalized hosted heads break by newer creation time",
			candidates: []DiscoverHotCandidate{
				candidate("n01", "community-n01", 100),
				penalizedNewer,
				hostedCandidate("g1", "g", 2, true),
			},
			state:                DiscoverHotSelectionState{PostsSinceHosted: 9, RecentCommunities: []string{"h"}},
			limit:                1,
			wantURIs:             []string{"h1"},
			wantPostsSinceHosted: 0,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			selected, next := SelectDiscoverHotCandidates(testCase.candidates, testCase.limit, testCase.state)

			assert.Equal(t, testCase.wantURIs, uris(selected))
			assert.Equal(t, testCase.wantPostsSinceHosted, next.PostsSinceHosted, "returned PostsSinceHosted")
			if testCase.wantRecentCommunitiesSet {
				assert.Equal(t, testCase.wantRecentCommunities, next.RecentCommunities)
			}
		})
	}
}

// TestSelectDiscoverHotHostedFloorWithoutHostedKeepsOrder pins the pre-floor
// order for a feed with no hosted posts. The expected list is derived by
// hand: each pick is the head with the highest rank / (1 + 0.5 *
// emissions in the last 20), ties by URI descending (all share created_at).
func TestSelectDiscoverHotHostedFloorWithoutHostedKeepsOrder(t *testing.T) {
	t.Parallel()

	ranks := map[string][]float64{
		"a": {10, 9, 8, 7, 6, 5, 4, 3},
		"b": {7, 6, 5, 4, 3, 2},
		"c": {5, 4, 3, 2, 1},
		"d": {3, 2.5, 2, 1.5, 1, 0.5},
		"e": {0.4, 0.3},
	}
	var candidates []DiscoverHotCandidate
	for community, communityRanks := range ranks {
		for i, rank := range communityRanks {
			candidates = append(candidates, candidate(fmt.Sprintf("%s%d", community, i+1), community, rank))
		}
	}

	selected, next := SelectDiscoverHotCandidates(candidates, 30, DiscoverHotSelectionState{})

	assert.Equal(t, []string{
		"a1", "b1", "a2", "c1", "b2", "a3", "d1", "a4", "c2", "b3",
		"a5", "d2", "b4", "c3", "a6", "d3", "b5", "a7", "c4", "a8",
		"d4", "b6", "e1", "d5", "c5", "e2", "d6",
	}, uris(selected))
	assert.Equal(t, 9, next.PostsSinceHosted, "returned PostsSinceHosted saturates without hosted posts")
}

// TestSelectDiscoverHotHostedFloorContinuation pages with carried state and
// expects the same sequence as one call, with the count carried across pages.
func TestSelectDiscoverHotHostedFloorContinuation(t *testing.T) {
	t.Parallel()

	candidates := withCandidates(nonHostedRun(22), []DiscoverHotCandidate{
		hostedCandidate("h1", "h", 1, true),
		hostedCandidate("h2", "h", 0.9, true),
	})
	expected := []string{
		"n01", "n02", "n03", "n04", "n05", "n06", "n07", "n08", "n09", "h1",
		"n10", "n11", "n12", "n13", "n14", "n15", "n16", "n17", "n18", "h2",
		"n19", "n20", "n21", "n22",
	}

	allAtOnce, allState := SelectDiscoverHotCandidates(candidates, 30, DiscoverHotSelectionState{})

	state := DiscoverHotSelectionState{}
	var paged []DiscoverHotCandidate
	var pageCounts []int
	for range 6 {
		page, next := SelectDiscoverHotCandidates(candidates, 4, state)
		paged = append(paged, page...)
		pageCounts = append(pageCounts, next.PostsSinceHosted)
		state = next
	}

	assert.Equal(t, expected, uris(allAtOnce))
	assert.Equal(t, 4, allState.PostsSinceHosted, "returned PostsSinceHosted after one call")
	assert.Equal(t, expected, uris(paged), "4-post pages should resume the same sequence")
	assert.Equal(t, []int{4, 8, 2, 6, 0, 4}, pageCounts, "PostsSinceHosted returned after each page")
}
