package discover

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"sort"
	"time"
)

const (
	minimumReferencePosts       = 5
	baselinePriorPosts          = 20
	minimumAdjustment           = 0.5
	recentCommunityWindow       = 20
	repetitionPenaltyStep       = 0.5
	maximumHostedCommunityBonus = 3.0
	// discoverHotGravity is the age-decay exponent: rank divides by (age_hours + 2)^discoverHotGravity.
	discoverHotGravity = 0.33
	// discoverHotHostedFloorInterval guarantees at least one hosted post per
	// this many emissions while a floor-eligible hosted post is a community
	// stream head. The floor considers stream heads only: a hosted community
	// whose head is not floor-eligible (a downvoted post) is skipped until
	// that head is emitted.
	discoverHotHostedFloorInterval = 10

	hostedCommunityBonusDomainLabel = "discover-hot-hosted-bonus\x00"
)

const (
	// DiscoverHotAwayCreditCap bounds how much of a post's age one absence can
	// forgive. It is also the length of a first visit's away window.
	DiscoverHotAwayCreditCap = 12 * time.Hour
	// DiscoverHotSessionGap is the request gap after which a viewer's next
	// Discover Hot request starts a new session.
	DiscoverHotSessionGap = 30 * time.Minute
	// DiscoverHotSessionWriteThrottle is the minimum interval between
	// last_request_at updates within a session.
	DiscoverHotSessionWriteThrottle = time.Minute
)

func communityReference(scoresByCommunity map[string][]int) (float64, bool) {
	means := make([]float64, 0, len(scoresByCommunity))
	for _, scores := range scoresByCommunity {
		if len(scores) < minimumReferencePosts {
			continue
		}

		means = append(means, engagementSum(scores)/float64(len(scores)))
	}
	if len(means) == 0 {
		return 0, false
	}

	sort.Float64s(means)
	middle := len(means) / 2
	if len(means)%2 == 1 {
		return means[middle], true
	}
	return (means[middle-1] + means[middle]) / 2, true
}

// CommunityReference returns the community-balanced historical reference.
func CommunityReference(scoresByCommunity map[string][]int) (float64, bool) {
	return communityReference(scoresByCommunity)
}

func communityAdjustment(scores []int, reference float64, referenceAvailable bool) float64 {
	if !referenceAvailable || len(scores) == 0 || math.IsNaN(reference) || math.IsInf(reference, 0) {
		return 1
	}

	sum := engagementSum(scores)
	if sum == 0 {
		return 1
	}

	baseline := (sum + baselinePriorPosts*reference) / (float64(len(scores)) + baselinePriorPosts)
	adjustment := math.Sqrt(math.Max(reference, 1) / math.Max(baseline, 1))
	return min(max(adjustment, minimumAdjustment), 1)
}

// CommunityAdjustment returns the smoothed one-sided normalization multiplier.
func CommunityAdjustment(scores []int, reference float64, referenceAvailable bool) float64 {
	return communityAdjustment(scores, reference, referenceAvailable)
}

func discoverHotRank(score int, createdAt, rankingTime time.Time, communityAdjustment, hostedBonus float64) float64 {
	ageHours := rankingTime.Sub(createdAt).Hours()
	if ageHours < 0 {
		ageHours = 0
	}
	return discoverHotRankAtAge(score, ageHours, communityAdjustment, hostedBonus)
}

func discoverHotRankAtAge(score int, ageHours, communityAdjustment, hostedBonus float64) float64 {
	numerator := 1.0
	switch {
	case score > 0:
		if math.IsNaN(communityAdjustment) || math.IsInf(communityAdjustment, 0) {
			communityAdjustment = 1
		}
		communityAdjustment = min(max(communityAdjustment, minimumAdjustment), 1)
		numerator += communityAdjustment * math.Log1p(float64(score))
	case score < 0:
		numerator -= math.Log1p(math.Abs(float64(score)))
	}

	if score >= 0 {
		if math.IsNaN(hostedBonus) || math.IsInf(hostedBonus, 0) || hostedBonus < 0 {
			hostedBonus = 0
		}
		numerator += min(hostedBonus, maximumHostedCommunityBonus)
	}

	return numerator / math.Pow(ageHours+2, discoverHotGravity)
}

// DiscoverHotAwayWindow is a viewer's latest absence; the zero value gives no credit.
type DiscoverHotAwayWindow struct {
	Start, End time.Time
}

// DiscoverHotRank returns the normalized, freshness-decayed base rank, including
// the hosted-community bonus for posts that are not negatively scored.
//
// For a post scored at least 0, the part of its life [createdAt, rankingTime]
// that falls inside the away window, capped at DiscoverHotAwayCreditCap, is
// subtracted from its age. Negative scores and the zero window rank exactly as
// they would with no away credit.
func DiscoverHotRank(score int, createdAt, rankingTime time.Time, communityAdjustment, hostedBonus float64, away DiscoverHotAwayWindow) float64 {
	credit := awayCredit(createdAt, rankingTime, away)
	if score < 0 || credit <= 0 {
		return discoverHotRank(score, createdAt, rankingTime, communityAdjustment, hostedBonus)
	}

	ageHours := max(rankingTime.Sub(createdAt)-credit, 0).Hours()
	return discoverHotRankAtAge(score, ageHours, communityAdjustment, hostedBonus)
}

// awayCredit returns the capped overlap of [createdAt, rankingTime] with the away window.
func awayCredit(createdAt, rankingTime time.Time, away DiscoverHotAwayWindow) time.Duration {
	if away.Start.IsZero() && away.End.IsZero() {
		return 0
	}

	start := createdAt
	if away.Start.After(start) {
		start = away.Start
	}
	end := rankingTime
	if away.End.Before(end) {
		end = away.End
	}
	return min(max(end.Sub(start), 0), DiscoverHotAwayCreditCap)
}

// HostedCommunityBonus returns the deterministic numerator bonus for a post in
// a Coves-hosted community, spread over [0, maximumHostedCommunityBonus).
//
// It is keyed with the server's cursor secret because the post author chooses
// the URI's rkey: an unkeyed digest could be ground offline until it landed at
// the ceiling. The label separates this domain from cursor signatures, which
// use the same key.
func HostedCommunityBonus(secret, uri string) float64 {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(hostedCommunityBonusDomainLabel))
	mac.Write([]byte(uri))
	digest := mac.Sum(nil)
	return maximumHostedCommunityBonus * float64(binary.BigEndian.Uint64(digest[:8])>>11) / (1 << 53)
}

func engagementSum(scores []int) float64 {
	var sum float64
	for _, score := range scores {
		if score > 0 {
			sum += math.Log1p(float64(score))
		}
	}
	return sum
}

// DiscoverHotCandidate is one ranked post in a Discover Hot snapshot.
type DiscoverHotCandidate struct {
	URI          string
	CommunityDID string
	BaseRank     float64
	CreatedAt    time.Time
	Excluded     bool
	// Hosted reports a Coves-hosted community, frozen at snapshot build.
	Hosted bool
	// HostedFloorEligible is Hosted with a score of at least 0.
	HostedFloorEligible bool
}

// DiscoverHotSelectionState is the selector's position between pages: each
// community stream's next index, the recent-community window for the
// repetition penalty, and the hosted-floor counter.
type DiscoverHotSelectionState struct {
	CommunityPositions map[string]int
	RecentCommunities  []string
	// PostsSinceHosted counts emissions since the last hosted emission, saturating at the floor interval minus one.
	PostsSinceHosted int
}

// SelectDiscoverHotCandidates emits up to limit candidates from per-community
// streams ordered by base rank. Each pick is the stream head with the best
// rank after the repetition penalty for its community's emissions in the
// recent window. Hosted floor: once the previous discoverHotHostedFloorInterval-1
// emissions held no hosted post, the next pick is the best penalized
// stream head that is Hosted and HostedFloorEligible, when one exists. Only
// stream heads count: a hosted community whose head is not floor-eligible (a
// downvoted post) is skipped until that head is emitted. Any emitted hosted
// post resets the count. The returned state continues the selection on the next page.
func SelectDiscoverHotCandidates(candidates []DiscoverHotCandidate, limit int, state DiscoverHotSelectionState) ([]DiscoverHotCandidate, DiscoverHotSelectionState) {
	streams := make(map[string][]DiscoverHotCandidate)
	for _, candidate := range candidates {
		if math.IsNaN(candidate.BaseRank) || math.IsInf(candidate.BaseRank, 0) {
			continue
		}
		streams[candidate.CommunityDID] = append(streams[candidate.CommunityDID], candidate)
	}
	for community, stream := range streams {
		sort.Slice(stream, func(i, j int) bool {
			return candidateRanksBefore(stream[i], stream[j])
		})
		streams[community] = stream
	}

	positions := make(map[string]int, len(state.CommunityPositions))
	for community, position := range state.CommunityPositions {
		positions[community] = max(position, 0)
	}
	recent := append([]string(nil), state.RecentCommunities...)
	if len(recent) > recentCommunityWindow {
		recent = recent[len(recent)-recentCommunityWindow:]
	}
	nextState := DiscoverHotSelectionState{
		CommunityPositions: positions,
		RecentCommunities:  recent,
		// An out-of-range checkpoint counter is clamped like stream positions, not rejected.
		PostsSinceHosted: min(max(state.PostsSinceHosted, 0), discoverHotHostedFloorInterval-1),
	}
	advanceExcluded := func() {
		for community, stream := range streams {
			for positions[community] < len(stream) && stream[positions[community]].Excluded {
				positions[community]++
			}
		}
	}
	advanceExcluded()
	if limit <= 0 {
		return nil, nextState
	}

	recentCounts := make(map[string]int, len(recent))
	for _, community := range recent {
		recentCounts[community]++
	}

	postsSinceHosted := nextState.PostsSinceHosted
	bestHead := func(include func(DiscoverHotCandidate) bool) (DiscoverHotCandidate, string, bool) {
		var best DiscoverHotCandidate
		var bestCommunity string
		var bestAdjustedRank float64
		found := false
		for community, stream := range streams {
			position := positions[community]
			if position >= len(stream) || !include(stream[position]) {
				continue
			}

			candidate := stream[position]
			adjustedRank := penalizedRank(candidate.BaseRank, recentCounts[community])
			if !found || adjustedRank > bestAdjustedRank ||
				(adjustedRank == bestAdjustedRank && candidateTiesBefore(candidate, best)) {
				best = candidate
				bestCommunity = community
				bestAdjustedRank = adjustedRank
				found = true
			}
		}
		return best, bestCommunity, found
	}
	anyHead := func(DiscoverHotCandidate) bool { return true }
	floorEligibleHead := func(candidate DiscoverHotCandidate) bool {
		return candidate.Hosted && candidate.HostedFloorEligible
	}

	selected := make([]DiscoverHotCandidate, 0, min(limit, len(candidates)))
	for len(selected) < limit {
		found := false
		var best DiscoverHotCandidate
		var bestCommunity string
		if postsSinceHosted >= discoverHotHostedFloorInterval-1 {
			best, bestCommunity, found = bestHead(floorEligibleHead)
		}
		if !found {
			best, bestCommunity, found = bestHead(anyHead)
		}
		if !found {
			break
		}

		selected = append(selected, best)
		positions[bestCommunity]++
		if best.Hosted {
			postsSinceHosted = 0
		} else {
			postsSinceHosted = min(postsSinceHosted+1, discoverHotHostedFloorInterval-1)
		}
		if len(recent) == recentCommunityWindow {
			expired := recent[0]
			recent = recent[1:]
			recentCounts[expired]--
		}
		recent = append(recent, bestCommunity)
		recentCounts[bestCommunity]++
		advanceExcluded()
	}

	nextState.RecentCommunities = recent
	nextState.PostsSinceHosted = postsSinceHosted
	return selected, nextState
}

func candidateRanksBefore(left, right DiscoverHotCandidate) bool {
	if left.BaseRank != right.BaseRank {
		return left.BaseRank > right.BaseRank
	}
	return candidateTiesBefore(left, right)
}

func candidateTiesBefore(left, right DiscoverHotCandidate) bool {
	if !left.CreatedAt.Equal(right.CreatedAt) {
		return left.CreatedAt.After(right.CreatedAt)
	}
	if left.URI != right.URI {
		return left.URI > right.URI
	}
	return left.CommunityDID > right.CommunityDID
}

func penalizedRank(baseRank float64, priorEmissions int) float64 {
	penalty := 1 + repetitionPenaltyStep*float64(priorEmissions)
	if baseRank >= 0 {
		return baseRank / penalty
	}

	adjusted := baseRank * penalty
	if math.IsInf(adjusted, -1) {
		return -math.MaxFloat64
	}
	return adjusted
}
