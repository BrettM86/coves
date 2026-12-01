package discover

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

var awayCreditRankingTime = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// awayWindow builds the window [T-startHoursAgo, T-endHoursAgo]; a negative
// hours-ago value lies after the ranking time.
func awayWindow(startHoursAgo, endHoursAgo float64) DiscoverHotAwayWindow {
	return DiscoverHotAwayWindow{
		Start: awayCreditRankingTime.Add(-time.Duration(startHoursAgo * float64(time.Hour))),
		End:   awayCreditRankingTime.Add(-time.Duration(endHoursAgo * float64(time.Hour))),
	}
}

// Away credit takes the part of a post's life the viewer spent away, capped at
// 12 hours, off its age; the numerator is untouched. Each expected value is
// numerator / (ageEff + 2)^0.8 worked out by hand, with ageEff in the comment.
func TestDiscoverHotRankAppliesAwayCredit(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		score      int
		ageHours   float64
		adjustment float64
		bonus      float64
		away       DiscoverHotAwayWindow
		want       float64
	}{
		// A 30 h window fully inside a 40 h life: credit capped at 12 h, ageEff 28.
		{"30 h window over a 40 h-old post is capped at 12 h", 0, 40, 1, 0, awayWindow(35, 5), 0.06581168286116065},
		// Created 10 h ago inside [T-16h, T-4h]: only [T-10h, T-4h] counts, credit 6 h, ageEff 4.
		// Numerator 1 + 0.5*ln(26) + 2.5.
		{"post created inside the window gets only its life inside it", 25, 10, 0.5, 2.5, awayWindow(16, 4), 1.2232515814084668},
		// Created 3 h ago, after the window ended 4 h ago: credit 0, ageEff 3.
		{"post created after the window ends gets no credit", 0, 3, 1, 0, awayWindow(10, 4), 0.27594593229224296},
		// First visit [T-12h, T]: a 5 h-old post gets 5 h, ageEff 0.
		{"first-visit window credits a 5 h-old post its whole age", 0, 5, 1, 0, awayWindow(12, 0), 0.5743491774985175},
		// First visit [T-12h, T]: a 30 h-old post gets 12 h, ageEff 18. Numerator 1 + ln 2.
		{"first-visit window credits a 30 h-old post 12 h", 1, 30, 1, 0, awayWindow(12, 0), 0.15412415736909857},
		// Window [T-3h, T+5h] over a 10 h-old post: only [T-3h, T] is inside its life, credit 3 h, ageEff 7.
		{"window ending after the ranking time counts only up to it", 0, 10, 1, 0, awayWindow(3, -5), 0.1724272859905955},
		// Created 2 h after T inside [T-1h, T+5h]: age clamps at 0, ageEff 0, finite. Numerator 1 + 1.0.
		{"future-dated post clamps at age zero", 0, -2, 1, 1.0, awayWindow(1, -5), 1.148698354997035},
		// A negative score is never credited: ageEff stays 10. Numerator 1 - ln 5.
		{"negative score gets no credit", -4, 10, 1, 0, awayWindow(12, 0), -0.08348039029505926},
		// The zero window gives no credit: ageEff 10. Numerator 1 + 0.5*ln(26) + 2.5.
		{"zero window gives no credit", 25, 10, 0.5, 2.5, DiscoverHotAwayWindow{}, 0.7025735396557137},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			createdAt := awayCreditRankingTime.Add(-time.Duration(testCase.ageHours * float64(time.Hour)))
			got := DiscoverHotRank(testCase.score, createdAt, awayCreditRankingTime,
				testCase.adjustment, testCase.bonus, testCase.away)
			assert.Falsef(t, math.IsNaN(got) || math.IsInf(got, 0), "rank %v is not finite", got)
			assert.InDelta(t, testCase.want, got, 1e-12)
		})
	}
}

// versionThreeDiscoverHotRank is a frozen copy of the version 3 rank formula
// (gravity 0.8, hosted bonus, no away credit). It is restated rather than
// recorded as literals for the reason given above preBonusDiscoverHotRank:
// math.Pow's last digit can differ between machines.
func versionThreeDiscoverHotRank(score int, createdAt, rankingTime time.Time, communityAdjustment, hostedBonus float64) float64 {
	ageHours := rankingTime.Sub(createdAt).Hours()
	if ageHours < 0 {
		ageHours = 0
	}

	numerator := 1.0
	switch {
	case score > 0:
		if math.IsNaN(communityAdjustment) || math.IsInf(communityAdjustment, 0) {
			communityAdjustment = 1
		}
		communityAdjustment = min(max(communityAdjustment, 0.5), 1)
		numerator += communityAdjustment * math.Log1p(float64(score))
	case score < 0:
		numerator -= math.Log1p(math.Abs(float64(score)))
	}

	if score >= 0 {
		if math.IsNaN(hostedBonus) || math.IsInf(hostedBonus, 0) || hostedBonus < 0 {
			hostedBonus = 0
		}
		numerator += min(hostedBonus, 3.0)
	}

	return numerator / math.Pow(ageHours+2, 0.8)
}

// With no away window the rank is the version 3 rank bit for bit, so anonymous
// readers and viewers with no absence keep the exact order they had.
func TestDiscoverHotRankWithZeroAwayWindowMatchesVersionThree(t *testing.T) {
	t.Parallel()

	ages := []time.Duration{0, 90 * time.Minute, 7 * time.Hour, 9*time.Hour + 45*time.Minute, 30 * time.Hour, 200 * time.Hour, -5 * time.Hour}
	for _, score := range []int{-4, 0, 1, 25} {
		for _, age := range ages {
			for _, adjustment := range []float64{0.5, 1} {
				for _, bonus := range []float64{0, 2.5} {
					createdAt := awayCreditRankingTime.Add(-age)
					want := versionThreeDiscoverHotRank(score, createdAt, awayCreditRankingTime, adjustment, bonus)
					got := DiscoverHotRank(score, createdAt, awayCreditRankingTime, adjustment, bonus, DiscoverHotAwayWindow{})
					assert.Equalf(t, math.Float64bits(want), math.Float64bits(got),
						"score %d, age %s, adjustment %g, bonus %g: want %v, got %v", score, age, adjustment, bonus, want, got)
				}
			}
		}
	}
}
