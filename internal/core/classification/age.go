package classification

import "time"

// AgeLimits are the enqueue age limits in days. A post or comment never
// queued before whose createdAt is more than its kind's limit before the
// time of indexing is not classified. A zero limit means no limit.
type AgeLimits struct {
	TextMaxAgeDays, ImageMaxAgeDays int
}

// TooOld reports whether a subject created at createdAt is past its kind's
// limit at now: strictly before now minus the limit in calendar days, in
// UTC. hasImages selects the image limit. A zero createdAt is never too old.
func (l AgeLimits) TooOld(createdAt time.Time, hasImages bool, now time.Time) bool {
	limit := l.TextMaxAgeDays
	if hasImages {
		limit = l.ImageMaxAgeDays
	}
	if limit <= 0 || createdAt.IsZero() {
		return false
	}
	return createdAt.Before(now.UTC().AddDate(0, 0, -limit))
}
