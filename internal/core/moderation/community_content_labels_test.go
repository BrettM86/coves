package moderation_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/bluesky-social/indigo/atproto/syntax"

	"Coves/internal/core/moderation"
)

const contentLabelTestSubjectURI = "at://did:plc:author/social.coves.community.postv2/3kabc"

// The expected keys are unpadded lowercase base32 of SHA-256 over
// "<subjectURI>#<value>", computed once outside the code under test.
const (
	contentLabelTestNSFWKey          = "aq2ols6ydyqedctzmfroq5rzs3scka24msjgs2c46hqlrpmgrmfa"
	contentLabelTestSpoilerKey       = "27pu54fywxzj3l5w3oulbzu7nimvrav554gxr4ycfss5d3zfiicq"
	contentLabelTestOtherSubjectNSFW = "ufasbxp6ajkxrkbdke2wegg4o6f6ha6p7mlfj5pmmvkkkim3zb3a"
)

// TestCommunityContentLabelRecordKey_DerivesFromSubjectAndValue pins the
// deterministic record key: one key per subject and value, valid as an atproto
// record key, and distinct per value.
func TestCommunityContentLabelRecordKey_DerivesFromSubjectAndValue(t *testing.T) {
	t.Parallel()

	nsfwKey := moderation.CommunityContentLabelRecordKey(contentLabelTestSubjectURI, "nsfw")
	if nsfwKey != contentLabelTestNSFWKey {
		t.Fatalf("nsfw key = %q, want %q", nsfwKey, contentLabelTestNSFWKey)
	}
	if len(nsfwKey) != 52 {
		t.Fatalf("nsfw key length = %d, want 52", len(nsfwKey))
	}
	if strings.Contains(nsfwKey, "#") {
		t.Fatalf("nsfw key %q contains '#'", nsfwKey)
	}
	if _, err := syntax.ParseRecordKey(nsfwKey); err != nil {
		t.Fatalf("nsfw key %q is not a valid record key: %v", nsfwKey, err)
	}

	spoilerKey := moderation.CommunityContentLabelRecordKey(contentLabelTestSubjectURI, "spoiler")
	if spoilerKey != contentLabelTestSpoilerKey {
		t.Fatalf("spoiler key = %q, want %q", spoilerKey, contentLabelTestSpoilerKey)
	}
}

// TestCheckCommunityContentLabelRecordKey accepts only the derived key.
func TestCheckCommunityContentLabelRecordKey(t *testing.T) {
	t.Parallel()

	if err := moderation.CheckCommunityContentLabelRecordKey(contentLabelTestNSFWKey, contentLabelTestSubjectURI, "nsfw"); err != nil {
		t.Fatalf("matching key rejected: %v", err)
	}

	for _, tc := range []struct {
		name      string
		recordKey string
	}{
		{name: "key derived for another value", recordKey: contentLabelTestSpoilerKey},
		{name: "key derived for another subject", recordKey: contentLabelTestOtherSubjectNSFW},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := moderation.CheckCommunityContentLabelRecordKey(tc.recordKey, contentLabelTestSubjectURI, "nsfw")
			if !errors.Is(err, moderation.ErrCommunityContentLabelRecordKey) {
				t.Fatalf("expected ErrCommunityContentLabelRecordKey, got %v", err)
			}
		})
	}
}
