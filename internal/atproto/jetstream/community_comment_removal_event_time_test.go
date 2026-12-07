package jetstream

import (
	"context"
	"testing"
	"time"

	"Coves/internal/core/communities"
	"Coves/internal/core/moderation"
	"Coves/internal/core/posts"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// capturingCommentRemovalStore records the comment removals and deletes the
// consumer hands to the store. The embedded interface is nil, so any other
// method panics.
type capturingCommentRemovalStore struct {
	moderation.CommunityCommentRemovalStore
	recorded []moderation.CommunityCommentRemoval
	deleted  []time.Time
}

func (s *capturingCommentRemovalStore) RecordRemoval(
	_ context.Context, removal moderation.CommunityCommentRemoval,
) (moderation.CommunityCommentRemovalOutcome, error) {
	s.recorded = append(s.recorded, removal)
	return moderation.CommunityCommentRemovalApplied, nil
}

func (s *capturingCommentRemovalStore) DeleteRemoval(
	_ context.Context, _, _, _ string, eventTime time.Time,
) (moderation.CommunityCommentRemovalOutcome, error) {
	s.deleted = append(s.deleted, eventTime)
	return moderation.CommunityCommentRemovalRetracted, nil
}

const (
	commentRemovalEventTimeCommunity = "did:plc:commentremovalcommunityeventtime"
	commentRemovalEventTimeSubject   = "at://did:plc:commentremovalauthor/social.coves.community.comment/3kcommenteventtime"
)

func commentRemovalEventTimeConsumer() (*PostEventConsumer, *capturingCommentRemovalStore) {
	repository := newOriginRepo()
	repository.byDID[commentRemovalEventTimeCommunity] = &communities.Community{DID: commentRemovalEventTimeCommunity}
	store := &capturingCommentRemovalStore{}
	// The consumer drops community decisions without an admissions store; a
	// comment removal never reaches it, so the capturing index panics if one
	// does.
	return NewPostEventConsumer(nil, repository, nil, nil,
		WithAdmissions(&capturingRemovalRecordIndex{}), WithPostCommunityCommentRemovals(store)), store
}

// A comment removal record's createdAt is the effect time of an inherited
// removal, and its moderator key (present, whatever its value) marks a
// moderator-authored record, so the consumer passes both to the store.
func TestRecordCommunityCommentRemoval_PassesCreatedAtAndModeratorPresence(t *testing.T) {
	wantCreatedAt := time.Date(2026, 11, 20, 8, 15, 30, 250_000_000, time.UTC)
	for _, test := range []struct {
		name          string
		moderator     any
		withModerator bool
		wantModerator bool
	}{
		{"moderator key", "did:plc:commentremovalmoderator", true, true},
		{"no moderator key", nil, false, false},
		{"empty moderator", "", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			consumer, store := commentRemovalEventTimeConsumer()
			record := map[string]interface{}{
				"$type":     posts.RemovalCollection,
				"subject":   map[string]interface{}{"uri": commentRemovalEventTimeSubject, "cid": "bafyreicommenteventtime"},
				"code":      "off-topic",
				"reason":    "Not about gardening",
				"createdAt": "2026-11-20T09:15:30.250+01:00",
			}
			if test.withModerator {
				record["moderator"] = test.moderator
			}
			require.NoError(t, consumer.HandleEvent(context.Background(), &JetstreamEvent{
				Did: commentRemovalEventTimeCommunity, Kind: "commit", TimeUS: 1796126400_000000, Commit: &CommitEvent{
					Rev: "3lcommentremovalcreate", Operation: "create", Collection: posts.RemovalCollection,
					RKey: posts.SubjectRkey(commentRemovalEventTimeSubject), CID: "bafyreicommentremovalrecord",
					Record: record,
				},
			}))
			require.Len(t, store.recorded, 1)
			recorded := store.recorded[0]
			assert.Equal(t, commentRemovalEventTimeSubject, recorded.SubjectURI)
			assert.True(t, wantCreatedAt.Equal(recorded.CreatedAt),
				"createdAt: want %s, got %s", wantCreatedAt.Format(time.RFC3339Nano), recorded.CreatedAt.Format(time.RFC3339Nano))
			assert.Equal(t, time.UTC, recorded.CreatedAt.Location())
			assert.Equal(t, test.wantModerator, recorded.HasModerator)
		})
	}
}

// The firehose event's time_us is the effect time of an inherited restore, so
// the consumer passes it on with a comment removal record's delete.
func TestDeleteCommunityCommentRemoval_PassesTheEventTime(t *testing.T) {
	// 2026-12-01T12:00:00.654321Z
	const timeUS int64 = 1796126400_654321
	wantEventTime := time.Date(2026, 12, 1, 12, 0, 0, 654_321_000, time.UTC)

	consumer, store := commentRemovalEventTimeConsumer()
	require.NoError(t, consumer.HandleEvent(context.Background(), &JetstreamEvent{
		Did: commentRemovalEventTimeCommunity, Kind: "commit", TimeUS: timeUS, Commit: &CommitEvent{
			Rev: "3lcommentremovaldelete", Operation: "delete", Collection: posts.RemovalCollection,
			RKey: posts.SubjectRkey(commentRemovalEventTimeSubject),
		},
	}))
	require.Len(t, store.deleted, 1)
	assert.True(t, wantEventTime.Equal(store.deleted[0]),
		"event time: want %s, got %s", wantEventTime.Format(time.RFC3339Nano), store.deleted[0].Format(time.RFC3339Nano))
	assert.Equal(t, time.UTC, store.deleted[0].Location())
}
