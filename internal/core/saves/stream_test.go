package saves

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPrivateStreamFrame(t *testing.T) {
	const (
		owner      = "did:plc:abcdefghijklmnopqrstuvwx"
		space      = "at:space/" + owner + "/social.coves.feed.saves/self"
		collection = "social.coves.feed.bookmark"
		subject    = "at://did:plc:zyxwvutsrqponmlkjihgfedc/social.coves.community.post/original"
		cid        = "bafyreib6tbnql2ux3whnfysbzabthaj2vvck53nimhbi5g5a7jgvgr5eqm"
	)
	member := GrantWork{OwnerDID: owner, Origin: "https://coves.example", Generation: 2, Incarnation: "89d25d88-6104-4e35-bbe4-11abb1af94ad", GrantSessionID: "verified"}
	for _, tc := range []struct {
		name, issue string
		edit        func(*Frame)
	}{
		{"legacy import", "", func(*Frame) {}},
		{"key", "invalid_key", func(f *Frame) { f.Key = "not-tid" }},
		{"untyped", "invalid_record", func(f *Frame) { delete(f.Record, "$type") }},
		{"different type", "invalid_record", func(f *Frame) { f.Record["$type"] = "app.bsky.feed.like" }},
		{"snapshot", "invalid_record", func(f *Frame) { f.Record["text"] = "private-canary" }},
		{"handle", "invalid_subject", func(f *Frame) { f.Record["subject"] = "at://owner.example/social.coves.community.comment/key" }},
		{"not a record", "invalid_subject", func(f *Frame) { f.Record["subject"] = "at://" + owner }},
		{"missing date", "invalid_time", func(f *Frame) { delete(f.Record, "createdAt") }},
		{"local offset", "invalid_time", func(f *Frame) { f.Record["createdAt"] = "2024-04-02T01:00:00+02:00" }},
		{"future at ingestion", "future_time", func(f *Frame) { f.Record["createdAt"] = "2025-04-02T00:00:00Z" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := Frame{
				Cursor: 17, TimeUS: 1712102400000000, Space: space, Writer: owner, Operation: "create", Collection: collection, Key: "3l2rf77f6ww22", CID: cid,
				Record: map[string]any{"$type": collection, "subject": subject, "createdAt": "2024-04-02T01:02:03.456Z"},
			}
			tc.edit(&frame)
			var got Change
			consumer := Consumer{
				Verify: func(_ context.Context, uri string) (GrantWork, string, error) {
					require.Equal(t, space, uri)
					return member, "com.atproto.personalspace.policy", nil
				},
				Apply: func(_ context.Context, archive string, w GrantWork, c Change) (string, error) {
					require.Equal(t, "archive-a", archive)
					require.Equal(t, member, w)
					got = c
					return c.Issue, nil
				}, Alert: func() { t.Fatal("trusted record classified as transport failure") },
			}
			issue, err := consumer.Process(t.Context(), "archive-a", frame)
			require.NoError(t, err)
			require.Equal(t, tc.issue, issue)
			require.Equal(t, uint64(17), got.Cursor)
			require.Equal(t, tc.issue, got.Issue)
			if tc.issue != "" {
				require.Empty(t, got.Subject)
				require.Zero(t, got.SavedAt)
				return
			}
			require.Equal(t, Change{Cursor: 17, Space: space, Writer: owner, Operation: "create", Collection: collection, Key: "3l2rf77f6ww22", CID: cid, Subject: subject, SavedAt: time.Date(2024, 4, 2, 1, 2, 3, 456000000, time.UTC)}, got)
		})
	}
}

func TestPrivateStreamStop(t *testing.T) {
	const owner = "did:plc:abcdefghijklmnopqrstuvwx"
	for _, reason := range []string{"public", "different Space", "different grant", "writer", "collection", "policy", "membership", "unfenced removal", "checkpoint"} {
		t.Run(reason, func(t *testing.T) {
			f := Frame{Cursor: 29, TimeUS: 1712102400000000, Space: "at:space/" + owner + "/social.coves.feed.saves/self", Writer: owner, Operation: "delete", Collection: "social.coves.feed.bookmark", Key: "3l2rf77f6ww22"}
			w := GrantWork{OwnerDID: owner, Origin: "https://coves.example", Generation: 1, Incarnation: "89d25d88-6104-4e35-bbe4-11abb1af94ad", GrantSessionID: "verified"}
			policy := "com.atproto.personalspace.policy"
			private := errors.New("private-canary: " + f.Space + "/" + f.Key)
			var verifyErr error
			switch reason {
			case "public":
				f.Space = ""
			case "different Space":
				f.Space += "x"
			case "different grant":
				w.OwnerDID = "did:web:other.example"
			case "writer":
				f.Writer = "did:web:other.example"
			case "collection":
				f.Collection = "social.coves.feed.vote"
			case "policy":
				policy = "other.policy"
			case "membership":
				verifyErr = private
			case "unfenced removal":
				f.Operation, f.Collection, f.Key = "withdrawal", "", ""
			}
			var alerted, reached bool
			consumer := Consumer{
				Verify: func(context.Context, string) (GrantWork, string, error) { return w, policy, verifyErr },
				Apply:  func(context.Context, string, GrantWork, Change) (string, error) { reached = true; return "", private },
				Alert:  func() { alerted = true },
			}
			_, err := consumer.Process(t.Context(), "archive-a", f)
			require.Error(t, err)
			require.True(t, alerted)
			require.Equal(t, reason == "checkpoint", reached)
			require.NotErrorIs(t, err, private)
			for _, secret := range []string{"private-canary", owner, "3l2rf77f6ww22"} {
				require.NotContains(t, err.Error(), secret)
			}
		})
	}
}
