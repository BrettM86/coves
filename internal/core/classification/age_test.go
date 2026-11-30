package classification_test

import (
	"testing"
	"time"

	"Coves/internal/core/classification"

	"github.com/stretchr/testify/assert"
)

// TestAgeLimitsTooOld pins the enqueue age rule: a subject is too old when its
// kind's limit (text-only or with images) is above zero and its createdAt is
// strictly before now minus that many days. A zero limit or a zero createdAt
// never skips (A1).
func TestAgeLimitsTooOld(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	textOnly := classification.AgeLimits{TextMaxAgeDays: 7, ImageMaxAgeDays: 0}
	imageOnly := classification.AgeLimits{TextMaxAgeDays: 0, ImageMaxAgeDays: 7}
	both := classification.AgeLimits{TextMaxAgeDays: 7, ImageMaxAgeDays: 7}

	cases := []struct {
		name      string
		limits    classification.AgeLimits
		createdAt time.Time
		hasImages bool
		want      bool
	}{
		{"text 8 days old under a 7-day text limit", textOnly, time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC), false, true},
		{"text 6 days old under a 7-day text limit", textOnly, time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC), false, false},
		{"text exactly 7 days old is kept", textOnly, time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC), false, false},
		{"text one second past 7 days is skipped", textOnly, time.Date(2026, 11, 23, 11, 59, 59, 0, time.UTC), false, true},
		{"images 8 days old with no image limit", textOnly, time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC), true, false},
		{"images 8 days old under a 7-day image limit", imageOnly, time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC), true, true},
		{"text 8 days old with only an image limit", imageOnly, time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC), false, false},
		{"both limits 0", classification.AgeLimits{}, time.Date(2020, 6, 1, 0, 0, 0, 0, time.UTC), false, false},
		{"both limits 0 with images", classification.AgeLimits{}, time.Date(2020, 6, 1, 0, 0, 0, 0, time.UTC), true, false},
		{"zero createdAt text", both, time.Time{}, false, false},
		{"zero createdAt images", both, time.Time{}, true, false},
		{"createdAt in the future", both, time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC), false, false},
		{"createdAt in another zone compares as an instant", textOnly, time.Date(2026, 11, 23, 4, 0, 0, 0, time.FixedZone("PST", -8*3600)), false, false},
		{"createdAt in another zone one second past", textOnly, time.Date(2026, 11, 23, 3, 59, 59, 0, time.FixedZone("PST", -8*3600)), false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.limits.TooOld(tc.createdAt, tc.hasImages, now))
		})
	}
}
