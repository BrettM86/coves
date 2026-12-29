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

func TestUserProfile_GatelessReplayAfterRename(t *testing.T) {
	t.Parallel()
	name, seen := "Current", time.Now().UTC()
	s := legacyProfile(t, users.UpdateProfileInput{DisplayName: &name, CovesProfileRecordSeenAt: &seen})
	_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, "renamed.bridge.test", trustedBridgePDS)
	require.NoError(t, err)
	stale, edit := plainProfile(t, revA, "Stale"), plainProfile(t, revB, "Edited")
	stale.TimeUS, edit.TimeUS = seen.Add(-2*time.Hour).UnixMicro(), seen.Add(-time.Hour).UnixMicro()
	fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
	fresh.document.DeclaredHandle = "renamed.bridge.test"
	fresh.identities[debouncedUserDID].Handle = fresh.document.DeclaredHandle
	feed := s.feed(fresh, users.WithProfileBackfill(currentProfile(edit, nil)))
	require.NoError(t, feed.HandleEvent(s.ctx, stale))
	assert.Equal(t, "Current", s.row(t).DisplayName, "do not apply either the stale event or the fetched replacement")
	s.bound(t, "")
	require.NoError(t, feed.HandleEvent(s.ctx, edit))
	assert.Equal(t, "Edited", s.row(t).DisplayName)
	assert.Equal(t, "renamed.bridge.test", s.row(t).Handle)
	s.guardedProgress(t, "", "")
}
