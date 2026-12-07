package jetstream

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/ipfs/go-cid"

	"Coves/internal/core/moderation"
)

// maxCommunityContentLabelValueLength is the val maxLength in the
// social.coves.community.contentLabel lexicon (bytes, as the lexicon counts).
const maxCommunityContentLabelValueLength = 128

// communityContentLabelRecord is a parsed social.coves.community.contentLabel record.
type communityContentLabelRecord struct {
	SubjectURI string
	SubjectCID string
	Value      string
	CreatedAt  time.Time
}

// parseCommunityContentLabel parses a contentLabel record; errors wrap ErrPermanentEvent.
func parseCommunityContentLabel(record map[string]interface{}) (*communityContentLabelRecord, error) {
	subject, ok := record["subject"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("%w: contentLabel record names no subject", ErrPermanentEvent)
	}
	subjectURI, _ := subject["uri"].(string)
	if subjectURI == "" {
		return nil, fmt.Errorf("%w: contentLabel record subject has no uri", ErrPermanentEvent)
	}
	if _, err := syntax.ParseATURI(subjectURI); err != nil {
		return nil, fmt.Errorf("%w: contentLabel record subject uri %q is not an AT-URI: %v", ErrPermanentEvent, subjectURI, err)
	}
	subjectCID, _ := subject["cid"].(string)
	if subjectCID == "" {
		return nil, fmt.Errorf("%w: contentLabel record for %s pins no CID", ErrPermanentEvent, subjectURI)
	}
	if _, err := cid.Decode(subjectCID); err != nil {
		return nil, fmt.Errorf("%w: contentLabel record for %s pins an invalid CID: %v", ErrPermanentEvent, subjectURI, err)
	}
	value, _ := record["val"].(string)
	if value == "" {
		return nil, fmt.Errorf("%w: contentLabel record for %s carries no val", ErrPermanentEvent, subjectURI)
	}
	if len(value) > maxCommunityContentLabelValueLength {
		return nil, fmt.Errorf("%w: contentLabel record for %s carries a val over the lexicon limit", ErrPermanentEvent, subjectURI)
	}
	// Postgres TEXT cannot store a NUL byte; stripping it would change the
	// record key's input, so the record is refused instead.
	if strings.ContainsRune(value, 0) {
		return nil, fmt.Errorf("%w: contentLabel record for %s carries a val containing a NUL byte", ErrPermanentEvent, subjectURI)
	}
	createdAtRaw, _ := record["createdAt"].(string)
	if createdAtRaw == "" {
		return nil, fmt.Errorf("%w: contentLabel record for %s carries no createdAt", ErrPermanentEvent, subjectURI)
	}
	createdAt, err := time.Parse(time.RFC3339Nano, createdAtRaw)
	if err != nil {
		return nil, fmt.Errorf("%w: contentLabel record for %s carries an unparseable createdAt: %v", ErrPermanentEvent, subjectURI, err)
	}
	return &communityContentLabelRecord{
		SubjectURI: subjectURI,
		SubjectCID: subjectCID,
		Value:      value,
		CreatedAt:  createdAt,
	}, nil
}

// WithPostCommunityContentLabels indexes community contentLabel records on the
// post consumer and applies held marks when a post is indexed. Without it,
// contentLabel records are not indexed.
func WithPostCommunityContentLabels(store moderation.CommunityContentLabelStore) PostEventConsumerOption {
	return func(c *PostEventConsumer) { c.communityContentLabels = store }
}

// WithCommentCommunityContentLabels applies held marks when a comment is
// indexed. Production passes the same store to both consumers.
func WithCommentCommunityContentLabels(store moderation.CommunityContentLabelStore) CommentEventConsumerOption {
	return func(c *CommentEventConsumer) { c.communityContentLabels = store }
}

// handleCommunityContentLabelEvent routes one contentLabel commit. event.Did
// is the community whose repo holds the record; whether the mark applies is
// decided by the store, against the community the subject is indexed in.
func (c *PostEventConsumer) handleCommunityContentLabelEvent(ctx context.Context, event *JetstreamEvent, commit *CommitEvent) error {
	communityDID := event.Did

	exists, err := c.communityRepo.ExistsByDID(ctx, communityDID)
	if err != nil {
		return fmt.Errorf("%w: failed to verify community %s exists: %v", errValidationInfra, communityDID, err)
	}
	if !exists {
		// A community's first mark can outrun its own profile event, so this
		// is left to the bounded redrive budget rather than dropped.
		log.Printf("🚨 SECURITY: refusing %s from %s - not an indexed community repo",
			commit.Collection, communityDID)
		return fmt.Errorf("%w: community not found: %s - cannot apply a %s from a repo that is not an indexed community",
			ErrUnresolvedReference, communityDID, commit.Collection)
	}

	if commit.Operation == "delete" {
		outcome, err := c.communityContentLabels.DeleteContentLabel(ctx, communityDID, commit.RKey, commit.Rev)
		if err != nil {
			return fmt.Errorf("withdrawing content label %s/%s: %w", communityDID, commit.RKey, err)
		}
		log.Printf("INFO: community content label %s/%s deleted: %s", communityDID, commit.RKey, outcome)
		return nil
	}

	if commit.Record == nil {
		return fmt.Errorf("%w: %s %s event missing record data", ErrPermanentEvent, commit.Collection, commit.Operation)
	}
	label, err := parseCommunityContentLabel(commit.Record)
	if err != nil {
		return err
	}
	if err := moderation.CheckCommunityContentLabelRecordKey(commit.RKey, label.SubjectURI, label.Value); err != nil {
		return fmt.Errorf("%w: %s/%s: %v", ErrPermanentEvent, communityDID, commit.RKey, err)
	}
	_, subjectCollection, _, ok := parseRecordURI(label.SubjectURI)
	if !ok {
		return fmt.Errorf("%w: %s names subject %q, which is not an at:// record URI",
			ErrPermanentEvent, commit.Collection, label.SubjectURI)
	}
	if _, subjectKind := moderation.SubjectCollections[subjectCollection]; !subjectKind {
		return fmt.Errorf("%w: %s names subject %s, which is not a post or comment",
			ErrPermanentEvent, commit.Collection, label.SubjectURI)
	}
	// The store runs the erasure gate inside the record's transaction: a
	// record replayed after its subject's author was erased is Discarded and
	// does not recreate the row the erasure deleted.
	outcome, err := c.communityContentLabels.RecordContentLabel(ctx, moderation.CommunityContentLabel{
		RepositoryDID: communityDID, RecordKey: commit.RKey, RecordCID: commit.CID, Rev: commit.Rev,
		SubjectURI: label.SubjectURI, SubjectCID: label.SubjectCID, Value: label.Value,
		RecordCreatedAt: label.CreatedAt,
	})
	if err != nil {
		return fmt.Errorf("recording content label %s/%s on %s: %w", communityDID, commit.RKey, label.SubjectURI, err)
	}
	if outcome == moderation.CommunityContentLabelRejected {
		return fmt.Errorf("%w: content label %s/%s changes the subject or value its record key names",
			ErrPermanentEvent, communityDID, commit.RKey)
	}
	log.Printf("INFO: community content label %s/%s on %s: %s", communityDID, commit.RKey, label.SubjectURI, outcome)
	return nil
}
