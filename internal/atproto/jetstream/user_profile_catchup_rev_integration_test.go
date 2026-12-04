//go:build integration

package jetstream

import (
	"testing"
	"time"

	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// During Jetstream catch-up the backlog is hours old: profile edit r1 (event
// time T) is applied at wall clock NOW, and the real repository stamps
// users.updated_at = NOW(). The next edit r2 carries a newer rev and an event
// time between T and NOW. Rev-bearing events are ordered by the rev gate, so
// r2 must be applied rather than skipped as older than the row's wall-clock
// write time.
func TestUserProfile_CatchUpNewerRevAppliedAfterWallClockWrite(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := t.Context()
	label := testkit.UniqueIDWithPrefix(t, "catchup")
	did := fixtures.DID(label)

	eventTimeR1 := time.Now().Add(-2 * time.Hour)
	eventTimeR2 := eventTimeR1.Add(30 * time.Minute)

	// The account row predates the backlog being replayed.
	_, err := db.ExecContext(ctx, `INSERT INTO users (did, handle, pds_url, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $4)`, did, label+".test", untrustedPDS, eventTimeR1.Add(-time.Hour))
	require.NoError(t, err, "fixture: seed the users row")

	userRepository := postgres.NewUserRepository(db)
	resolver := &mockIdentityResolverForUser{}
	service := users.NewUserService(userRepository, resolver, untrustedPDS, nil, "")
	consumer := NewUserEventConsumer(service, resolver, WithUserRevGate(NewRevGate(db)))

	profileEvent := func(rev, displayName string, eventTime time.Time) *JetstreamEvent {
		return revCommitEvent(did, CovesProfileCollection, "update", "self", rev, "baf"+rev, eventTime.UnixMicro(),
			map[string]interface{}{"$type": CovesProfileCollection, "displayName": displayName})
	}

	require.NoError(t, consumer.HandleEvent(ctx, profileEvent(revA, "A", eventTimeR1)))
	afterR1, err := userRepository.GetByDID(ctx, did)
	require.NoError(t, err)
	require.Equal(t, "A", afterR1.DisplayName, "fixture: r1 applied")
	require.True(t, afterR1.UpdatedAt.After(eventTimeR2),
		"fixture: r1's wall-clock write time is later than r2's event time")

	require.NoError(t, consumer.HandleEvent(ctx, profileEvent(revB, "B", eventTimeR2)))

	stored, err := userRepository.GetByDID(ctx, did)
	require.NoError(t, err)
	assert.Equal(t, "B", stored.DisplayName,
		"a newer-rev profile edit replayed during catch-up must be applied")
}

// A profile row with no gate row (stored before migration 033, by the PDS
// backfill or by an XRPC write-through) gives the rev gate no baseline, so an
// incoming rev proves nothing about the stored row. An older rev-bearing
// replay (cursor rewind, dead-letter redrive, delayed cross-feed copy) must
// still be skipped by the wall-clock guard rather than revert the profile.
func TestUserProfile_GatelessRowKeepsWallClockGuardForStaleRevReplay(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	ctx := t.Context()
	label := testkit.UniqueIDWithPrefix(t, "gateless")
	did := fixtures.DID(label)

	_, err := db.ExecContext(ctx, `INSERT INTO users (did, handle, pds_url, display_name, created_at, updated_at)
		VALUES ($1, $2, $3, 'Current', NOW() - INTERVAL '1 day', NOW())`, did, label+".test", untrustedPDS)
	require.NoError(t, err, "fixture: seed a users row whose profile has no gate row")

	userRepository := postgres.NewUserRepository(db)
	resolver := &mockIdentityResolverForUser{}
	service := users.NewUserService(userRepository, resolver, untrustedPDS, nil, "")
	consumer := NewUserEventConsumer(service, resolver, WithUserRevGate(NewRevGate(db)))

	staleReplay := revCommitEvent(did, CovesProfileCollection, "update", "self", revA, "baf"+revA,
		time.Now().Add(-time.Hour).UnixMicro(),
		map[string]interface{}{"$type": CovesProfileCollection, "displayName": "Stale"})
	require.NoError(t, consumer.HandleEvent(ctx, staleReplay))

	stored, err := userRepository.GetByDID(ctx, did)
	require.NoError(t, err)
	assert.Equal(t, "Current", stored.DisplayName,
		"a rev-bearing event older than the row's last write must not revert a profile the gate has no baseline for")
}
