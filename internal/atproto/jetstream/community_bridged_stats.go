package jetstream

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"time"

	"Coves/internal/core/communities"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

// maxCommunityBridgedCount is the lexicon maximum of every count in a
// social.coves.community.bridgedStats record.
const maxCommunityBridgedCount = 100_000_000

// handleBridgedStats indexes the social.coves.community.bridgedStats/self
// record of a community repo. The counts are unverifiable, so a create or
// update is stored only for an indexed community that bridgeTrust admits by its
// stored handle and PDS; a malformed record or an untrusted community is logged
// and dropped. A record for a repo that is not yet an indexed community is
// redriven (its profile event can arrive later). A delete clears the stats.
func (c *CommunityEventConsumer) handleBridgedStats(ctx context.Context, did string, commit *CommitEvent) error {
	store, ok := c.repo.(communities.BridgedStatsRepository)
	if !ok {
		return fmt.Errorf("%w: community repository cannot store bridged stats", ErrPermanentEvent)
	}

	if commit.Operation == "delete" {
		return store.ClearBridgedStats(ctx, did)
	}

	stats, err := parseCommunityBridgedStats(commit.Record)
	if err != nil {
		log.Printf("Ignoring %s from %s: %v", commit.Collection, did, err)
		return nil
	}

	community, err := c.repo.GetByDID(ctx, did)
	if errors.Is(err, communities.ErrCommunityNotFound) {
		return fmt.Errorf("%w: community not found: %s - cannot apply %s",
			ErrUnresolvedReference, did, commit.Collection)
	}
	if err != nil {
		return fmt.Errorf("failed to look up community %s for %s: %w", did, commit.Collection, err)
	}

	if !c.bridgeTrust.TrustsCommunity(community.Handle, community.PDSURL) {
		log.Printf("Ignoring %s from %s: not a trusted bridge community", commit.Collection, did)
		return nil
	}

	err = store.SetBridgedStats(ctx, did, stats)
	if errors.Is(err, communities.ErrCommunityNotFound) {
		// The row was deleted between the lookup and the write.
		return fmt.Errorf("%w: community not found: %s - cannot apply %s",
			ErrUnresolvedReference, did, commit.Collection)
	}
	return err
}

// parseCommunityBridgedStats validates a bridgedStats record as the Jetstream
// reader decodes it (numbers are float64): subscribers and a parseable asOf are
// required, and every present count is an integer in the lexicon's range.
func parseCommunityBridgedStats(record map[string]interface{}) (communities.BridgedStatsRecord, error) {
	var stats communities.BridgedStatsRecord
	if record == nil {
		return stats, errors.New("missing record data")
	}

	subscribers, err := bridgedStatsCount(record, "subscribers")
	if err != nil {
		return stats, err
	}
	if subscribers == nil {
		return stats, errors.New("missing subscribers")
	}
	stats.Subscribers = *subscribers

	if stats.Posts, err = bridgedStatsCount(record, "posts"); err != nil {
		return stats, err
	}
	if stats.Comments, err = bridgedStatsCount(record, "comments"); err != nil {
		return stats, err
	}
	if stats.ActiveUsersMonth, err = bridgedStatsCount(record, "activeUsersMonth"); err != nil {
		return stats, err
	}

	rawAsOf, present := record["asOf"]
	if !present {
		return stats, errors.New("missing asOf")
	}
	asOfString, isString := rawAsOf.(string)
	if !isString {
		return stats, errors.New("asOf is not a string")
	}
	asOf, err := syntax.ParseDatetimeTime(asOfString)
	if err != nil {
		return stats, fmt.Errorf("unparseable asOf %q: %w", asOfString, err)
	}
	// Postgres rounds TIMESTAMPTZ input to microseconds, so sub-microsecond
	// digits could carry 9999-12-31T23:59:59.9999999Z into year 10000.
	// Truncating never rounds up, so the stored value is the one checked below.
	asOf = asOf.UTC().Truncate(time.Microsecond)
	// An offset can move a lexicon-valid datetime outside years 1..9999 in
	// UTC, which encoding/json cannot marshal back out of the index.
	if asOf.Year() < 1 || asOf.Year() > 9999 {
		return stats, fmt.Errorf("asOf %q is outside years 1..9999 in UTC", asOfString)
	}
	stats.AsOf = asOf
	return stats, nil
}

// bridgedStatsCount returns the named count, or nil when the record omits it.
func bridgedStatsCount(record map[string]interface{}, field string) (*int, error) {
	raw, present := record[field]
	if !present {
		return nil, nil
	}
	number, isNumber := raw.(float64)
	if !isNumber {
		return nil, fmt.Errorf("%s is not a number", field)
	}
	if number != math.Trunc(number) {
		return nil, fmt.Errorf("%s is not an integer", field)
	}
	if number < 0 || number > maxCommunityBridgedCount {
		return nil, fmt.Errorf("%s %v is outside 0..%d", field, number, maxCommunityBridgedCount)
	}
	count := int(number)
	return &count, nil
}
