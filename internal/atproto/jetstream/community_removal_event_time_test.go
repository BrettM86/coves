package jetstream

import (
	"context"
	"testing"
	"time"

	"Coves/internal/core/communities"
	"Coves/internal/core/posts"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// capturingRemovalRecordIndex records the removal-record deletes the consumer
// applies. The embedded interface is nil, so any other admission method
// panics.
type capturingRemovalRecordIndex struct {
	posts.AdmissionRepository
	deletes []posts.ApplyRemovalRecordDeleteCommand
}

func (*capturingRemovalRecordIndex) ApplyRemovalRecord(context.Context, posts.ApplyRemovalRecordCommand) (posts.AdmissionResult, error) {
	panic("capturingRemovalRecordIndex: unexpected ApplyRemovalRecord")
}

func (r *capturingRemovalRecordIndex) ApplyRemovalRecordDelete(_ context.Context, cmd posts.ApplyRemovalRecordDeleteCommand) (string, posts.AdmissionResult, error) {
	r.deletes = append(r.deletes, cmd)
	return "", posts.AdmissionResult{}, nil
}

// The firehose event's time_us is the effect time of an inherited restore, so
// the consumer passes it on with a removal record's delete.
func TestHandleCommunityRemovalDelete_PassesTheEventTime(t *testing.T) {
	const communityDID = "did:plc:removalcommunityeventtime"
	// 2025-12-06T05:46:40.123456Z
	const timeUS int64 = 1765000000_123456
	wantEventTime := time.Date(2025, 12, 6, 5, 46, 40, 123_456_000, time.UTC)

	repository := newOriginRepo()
	repository.byDID[communityDID] = &communities.Community{DID: communityDID}
	admissions := &capturingRemovalRecordIndex{}
	consumer := NewPostEventConsumer(nil, repository, nil, nil, WithAdmissions(admissions))

	require.NoError(t, consumer.HandleEvent(context.Background(), &JetstreamEvent{
		Did: communityDID, Kind: "commit", TimeUS: timeUS, Commit: &CommitEvent{
			Rev: "3lremovalrevdelete", Operation: "delete", Collection: posts.RemovalCollection,
			RKey: "removalrecordkeyeventtime",
		},
	}))
	require.Len(t, admissions.deletes, 1)
	deleted := admissions.deletes[0]
	assert.Equal(t, communityDID, deleted.CommunityDID)
	assert.Equal(t, "removalrecordkeyeventtime", deleted.RecordKey)
	assert.True(t, wantEventTime.Equal(deleted.EventTime),
		"event time: want %s, got %s", wantEventTime.Format(time.RFC3339Nano), deleted.EventTime.Format(time.RFC3339Nano))
}
