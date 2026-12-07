package jetstream

import (
	"errors"
	"strings"
	"testing"
	"time"
)

const (
	contentLabelParseSubjectURI = "at://did:plc:postauthor/social.coves.community.postv2/3kabc"
	contentLabelParseSubjectCID = "bafyreib6tbnql2ux3whnfysbzabthaj2vvck53nimhbi5g5a7jgvgr5eqm"
)

// contentLabelParseRecord builds a valid contentLabel record and lets a case
// change it.
func contentLabelParseRecord(change func(record map[string]interface{})) map[string]interface{} {
	record := map[string]interface{}{
		"$type": "social.coves.community.contentLabel",
		"subject": map[string]interface{}{
			"uri": contentLabelParseSubjectURI,
			"cid": contentLabelParseSubjectCID,
		},
		"val":       "nsfw",
		"moderator": "did:plc:moderator789",
		"createdAt": "2026-11-14T12:00:00.000Z",
	}
	if change != nil {
		change(record)
	}
	return record
}

func contentLabelParseSubject(record map[string]interface{}) map[string]interface{} {
	subject, _ := record["subject"].(map[string]interface{})
	return subject
}

// TestParseCommunityContentLabel_ValidRecord pins the parsed fields of a valid
// record.
func TestParseCommunityContentLabel_ValidRecord(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		change func(record map[string]interface{})
		value  string
	}{
		{name: "with moderator", value: "nsfw"},
		{name: "without moderator", value: "nsfw", change: func(r map[string]interface{}) { delete(r, "moderator") }},
		{name: "a value of exactly 128 characters", value: strings.Repeat("v", 128), change: func(r map[string]interface{}) { r["val"] = strings.Repeat("v", 128) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parsed, err := parseCommunityContentLabel(contentLabelParseRecord(tc.change))
			if err != nil {
				t.Fatalf("expected the record to parse, got %v", err)
			}
			if parsed == nil {
				t.Fatal("expected a parsed record, got nil")
			}
			want := communityContentLabelRecord{
				SubjectURI: contentLabelParseSubjectURI,
				SubjectCID: contentLabelParseSubjectCID,
				Value:      tc.value,
				CreatedAt:  time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC),
			}
			if parsed.SubjectURI != want.SubjectURI || parsed.SubjectCID != want.SubjectCID || parsed.Value != want.Value {
				t.Fatalf("parsed = %+v, want %+v", *parsed, want)
			}
			if !parsed.CreatedAt.Equal(want.CreatedAt) {
				t.Fatalf("createdAt = %v, want %v", parsed.CreatedAt, want.CreatedAt)
			}
		})
	}
}

// TestParseCommunityContentLabel_RejectsMalformedRecords pins that a record
// outside the lexicon is a permanent refusal.
func TestParseCommunityContentLabel_RejectsMalformedRecords(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		change func(record map[string]interface{})
	}{
		{name: "missing subject", change: func(r map[string]interface{}) { delete(r, "subject") }},
		{name: "subject without uri", change: func(r map[string]interface{}) { delete(contentLabelParseSubject(r), "uri") }},
		{name: "subject uri is not an AT-URI", change: func(r map[string]interface{}) {
			contentLabelParseSubject(r)["uri"] = "https://example.com/post/3kabc"
		}},
		{name: "subject without cid", change: func(r map[string]interface{}) { delete(contentLabelParseSubject(r), "cid") }},
		{name: "subject cid is not a CID", change: func(r map[string]interface{}) { contentLabelParseSubject(r)["cid"] = "not-a-cid" }},
		{name: "missing val", change: func(r map[string]interface{}) { delete(r, "val") }},
		{name: "val of 129 characters", change: func(r map[string]interface{}) { r["val"] = strings.Repeat("v", 129) }},
		{name: "val containing a NUL byte", change: func(r map[string]interface{}) { r["val"] = "nsfw\x00x" }},
		{name: "missing createdAt", change: func(r map[string]interface{}) { delete(r, "createdAt") }},
		{name: "unparseable createdAt", change: func(r map[string]interface{}) { r["createdAt"] = "yesterday afternoon" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parsed, err := parseCommunityContentLabel(contentLabelParseRecord(tc.change))
			if !errors.Is(err, ErrPermanentEvent) {
				t.Fatalf("expected ErrPermanentEvent, got err=%v (parsed=%t)", err, parsed != nil)
			}
		})
	}
}
