package moderation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"Coves/internal/core/posts"
)

// ContentLabelCollection is the NSID of a community content-label record.
const ContentLabelCollection = "social.coves.community.contentLabel"

// CommunityContentLabelValueNSFW is the label value that becomes a community nsfw mark.
const CommunityContentLabelValueNSFW = "nsfw"

// CommunityContentLabel is one contentLabel record indexed from a community repo.
type CommunityContentLabel struct {
	RepositoryDID   string // community DID whose repo holds the record
	RecordKey       string
	RecordCID       string
	Rev             string
	SubjectURI      string
	SubjectCID      string
	Value           string
	RecordCreatedAt time.Time // the record's createdAt
}

// CommunityContentLabelOutcome names what indexing a contentLabel record did.
type CommunityContentLabelOutcome string

const (
	CommunityContentLabelApplied               CommunityContentLabelOutcome = "applied"
	CommunityContentLabelHeld                  CommunityContentLabelOutcome = "held"
	CommunityContentLabelStoredWithoutDecision CommunityContentLabelOutcome = "stored-without-decision"
	CommunityContentLabelRejected              CommunityContentLabelOutcome = "rejected"
	CommunityContentLabelDiscarded             CommunityContentLabelOutcome = "discarded"
	CommunityContentLabelDemoted               CommunityContentLabelOutcome = "demoted"
	CommunityContentLabelReapplied             CommunityContentLabelOutcome = "re-applied"
	CommunityContentLabelRetracted             CommunityContentLabelOutcome = "retracted"
)

// ErrCommunityContentLabelRecordKey reports a record key that is not the one
// derived from the record's subject URI and value.
var ErrCommunityContentLabelRecordKey = errors.New("content label record key does not match its subject and value")

// CommunityContentLabelRecordKey derives the record key for a subject URI and
// value: the unpadded lowercase base32 encoding of the SHA-256 digest of the
// bytes of "<subjectURI>#<value>", the encoding posts.SubjectRkey uses. The '#'
// appears only in the hash input, never in the key.
func CommunityContentLabelRecordKey(subjectURI, value string) string {
	return posts.SubjectRkey(subjectURI + "#" + value)
}

// CheckCommunityContentLabelRecordKey returns nil when recordKey is the key
// derived from subjectURI and value, and an error wrapping
// ErrCommunityContentLabelRecordKey otherwise.
func CheckCommunityContentLabelRecordKey(recordKey, subjectURI, value string) error {
	if recordKey != CommunityContentLabelRecordKey(subjectURI, value) {
		return fmt.Errorf("%w: record key %q", ErrCommunityContentLabelRecordKey, recordKey)
	}
	return nil
}

// CommunityContentLabelStore persists contentLabel records and their decisions.
type CommunityContentLabelStore interface {
	RecordContentLabel(ctx context.Context, label CommunityContentLabel) (CommunityContentLabelOutcome, error)
	DeleteContentLabel(ctx context.Context, repositoryDID, recordKey, rev string) (CommunityContentLabelOutcome, error)
	ApplyHeldForPost(ctx context.Context, postURI string) error
	ApplyHeldForComment(ctx context.Context, commentURI string) error
}
