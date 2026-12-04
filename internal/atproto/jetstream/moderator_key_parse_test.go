package jetstream

import (
	"testing"
	"time"

	"Coves/internal/core/communities"
	"Coves/internal/core/posts"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A removal or ban record written through the community endpoints names the
// acting moderator in an optional moderator key. The consumer indexes the
// record whatever that key holds; a removal reports only whether the key is
// present, which is what decides that the instance outbox did not write it.

func TestParseCommunityDecision_ReportsAModeratorKeyAndNeverFailsOnIt(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name             string
		moderator        any
		present          bool
		wantHasModerator bool
	}{
		{name: "absent", present: false, wantHasModerator: false},
		{name: "a DID", moderator: "did:plc:mmmmmmmmmmmmmmmmmmmmmmmm", present: true, wantHasModerator: true},
		{name: "a string that is not a DID", moderator: "not-a-did", present: true, wantHasModerator: true},
		{name: "a number", moderator: 42, present: true, wantHasModerator: true},
		{name: "null", moderator: nil, present: true, wantHasModerator: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			record := map[string]interface{}{
				"$type": posts.RemovalCollection,
				"subject": map[string]interface{}{
					"uri": "at://did:plc:postauthor/social.coves.community.postv2/3kabc",
					"cid": "bafyreiremovalsubjectaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				},
				"code":      "spam",
				"reason":    "Posting the same link in every thread",
				"createdAt": "2026-11-14T12:00:00.000Z",
			}
			if tc.present {
				record["moderator"] = tc.moderator
			}

			parsed, err := parseCommunityDecision(record, posts.RemovalCollection)
			require.NoError(t, err, "a moderator key never fails the record")
			assert.Equal(t, "at://did:plc:postauthor/social.coves.community.postv2/3kabc", parsed.Subject.URI)
			assert.Equal(t, "bafyreiremovalsubjectaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", parsed.Subject.CID)
			assert.Equal(t, "spam", parsed.Code)
			assert.Equal(t, "Posting the same link in every thread", parsed.Reason)
			assert.Equal(t, tc.wantHasModerator, parsed.HasModerator)
		})
	}
}

func TestParseBanRecord_IgnoresAModeratorKey(t *testing.T) {
	t.Parallel()

	const (
		communityDID = "did:plc:bancommunityparse"
		subjectDID   = "did:plc:bannedaccountparse"
	)
	for _, tc := range []struct {
		name      string
		moderator any
		present   bool
	}{
		{name: "absent", present: false},
		{name: "a DID", moderator: "did:plc:mmmmmmmmmmmmmmmmmmmmmmmm", present: true},
		{name: "a number", moderator: 42, present: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			record := map[string]interface{}{
				"$type":     "social.coves.moderation.ban",
				"subject":   subjectDID,
				"reason":    "Repeated spam",
				"expiresAt": "2026-12-14T12:00:00Z",
				"createdAt": "2026-11-14T12:00:00Z",
			}
			if tc.present {
				record["moderator"] = tc.moderator
			}
			rkey := communities.BanRecordKey(subjectDID)

			ban, err := parseBanRecord(communityDID, &CommitEvent{
				Operation:  "create",
				Collection: "social.coves.moderation.ban",
				RKey:       rkey,
				Record:     record,
				CID:        "bafyreibanrecordaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			})
			require.NoError(t, err, "a moderator key never fails the record")
			expiresAt := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
			assert.Equal(t, communityDID, ban.CommunityDID)
			assert.Equal(t, subjectDID, ban.SubjectDID)
			assert.Equal(t, rkey, ban.RecordKey)
			assert.Equal(t, "bafyreibanrecordaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ban.RecordCID)
			assert.Equal(t, "Repeated spam", ban.Reason)
			require.NotNil(t, ban.ExpiresAt)
			assert.Equal(t, expiresAt, *ban.ExpiresAt)
		})
	}
}
