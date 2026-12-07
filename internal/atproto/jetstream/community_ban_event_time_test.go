package jetstream

import (
	"context"
	"testing"
	"time"

	"Coves/internal/core/communities"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A ban record's createdAt is the effect time of an inherited ban or edit, so
// the parsed ban keeps it.
func TestParseBanRecord_KeepsTheRecordCreatedAt(t *testing.T) {
	const (
		communityDID = "did:plc:bancommunitycreated"
		subjectDID   = "did:plc:bannedaccountcreated"
	)
	ban, err := parseBanRecord(communityDID, &CommitEvent{
		Operation:  "create",
		Collection: communities.BanCollection,
		RKey:       communities.BanRecordKey(subjectDID),
		CID:        "bafyreibanrecordcreatedaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Record: map[string]interface{}{
			"$type":     communities.BanCollection,
			"subject":   subjectDID,
			"reason":    "Repeated spam",
			"createdAt": "2026-11-14T12:30:45.123Z",
		},
	})
	require.NoError(t, err)
	assert.WithinDuration(t, time.Date(2026, 11, 14, 12, 30, 45, 123_000_000, time.UTC), ban.RecordCreatedAt, 0)
}

// capturingBanRepository records the ban events the consumer applies. The
// embedded interface is nil, so any other method panics.
type capturingBanRepository struct {
	communities.BanRepository
	applied []communities.BanRecordEvent
}

func (r *capturingBanRepository) ApplyBanRecordEvent(_ context.Context, event communities.BanRecordEvent) error {
	r.applied = append(r.applied, event)
	return nil
}

// The firehose event's time_us is the effect time of an inherited unban and
// the freshness bound of every ban event, so the consumer passes it on for a
// create and for a delete.
func TestHandleCommunityBanEvent_PassesTheEventTime(t *testing.T) {
	const (
		communityDID = "did:plc:bancommunityeventtime"
		subjectDID   = "did:plc:bannedaccounteventtime"
	)
	// 2026-12-01T12:00:00.654321Z
	const timeUS int64 = 1796126400_654321
	wantEventTime := time.Date(2026, 12, 1, 12, 0, 0, 654_321_000, time.UTC)

	for _, test := range []struct {
		name   string
		commit CommitEvent
	}{
		{"create", CommitEvent{
			Rev: "3lbanrevcreate", Operation: "create", Collection: communities.BanCollection,
			RKey: communities.BanRecordKey(subjectDID), CID: "bafyreibaneventtimeaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Record: map[string]interface{}{
				"$type":     communities.BanCollection,
				"subject":   subjectDID,
				"createdAt": "2026-11-14T12:00:00Z",
			},
		}},
		{"delete", CommitEvent{
			Rev: "3lbanrevdelete", Operation: "delete", Collection: communities.BanCollection,
			RKey: communities.BanRecordKey(subjectDID),
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository := newOriginRepo()
			repository.byDID[communityDID] = &communities.Community{DID: communityDID}
			bans := &capturingBanRepository{}
			consumer := NewPostEventConsumer(nil, repository, nil, nil, WithPostCommunityBans(bans))

			commit := test.commit
			require.NoError(t, consumer.HandleEvent(context.Background(), &JetstreamEvent{
				Did: communityDID, Kind: "commit", TimeUS: timeUS, Commit: &commit,
			}))
			require.Len(t, bans.applied, 1)
			applied := bans.applied[0]
			if test.commit.Operation == "delete" {
				assert.Nil(t, applied.Ban)
			}
			assert.WithinDuration(t, wantEventTime, applied.EventTime, 0)
		})
	}
}
