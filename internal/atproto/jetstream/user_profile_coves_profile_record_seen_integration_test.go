//go:build integration

package jetstream

import (
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An account's own social.coves.actor.profile record arriving through the
// user consumer proves the record exists, so the users row is marked
// coves_profile_record_seen_at. The mark rides the same write that indexes the
// profile.
func TestUserProfile_OwnProfileRecordMarksCovesProfileRecordSeen(t *testing.T) {
	for _, tc := range []struct {
		name        string
		operation   string
		eventOffset time.Duration
	}{
		{name: "create", operation: "create", eventOffset: time.Minute},
		{name: "update", operation: "update", eventOffset: time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			ctx := t.Context()
			label := testkit.UniqueIDWithPrefix(t, "cprseen")
			did := fixtures.DID(label)

			userRepository := postgres.NewUserRepository(db)
			resolver := &mockIdentityResolverForUser{}
			service := users.NewUserService(userRepository, resolver, untrustedPDS, nil, "")
			account, err := userRepository.Create(ctx, &users.User{
				DID:         did,
				Handle:      label + ".test",
				PDSURL:      untrustedPDS,
				IndexSource: users.IndexSourceAccount,
			})
			require.NoError(t, err, "fixture: the DID has an account users row")

			readSeen := func() sql.NullTime {
				t.Helper()
				var seen sql.NullTime
				require.NoError(t, db.QueryRowContext(ctx,
					`SELECT coves_profile_record_seen_at FROM users WHERE did = $1`, did).Scan(&seen))
				return seen
			}
			require.False(t, readSeen().Valid, "fixture: seen_at starts NULL")

			consumer := NewUserEventConsumer(service, resolver)
			require.NoError(t, consumer.HandleEvent(ctx, revCommitEvent(
				did, CovesProfileCollection, tc.operation, "self", "", "bafyreicovesprofileseen",
				account.UpdatedAt.Add(tc.eventOffset).UnixMicro(),
				map[string]interface{}{"$type": CovesProfileCollection, "createdAt": "2025-03-04T12:06:07Z"},
			)))

			assert.True(t, readSeen().Valid, "the account's own profile record marks coves_profile_record_seen_at")
		})
	}
}
