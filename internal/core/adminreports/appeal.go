package adminreports

import (
	"fmt"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/rivo/uniseg"
)

// Appeal reason bounds, taken from the upstream
// com.atproto.moderation.createReport lexicon's reason property.
const (
	MaxAppealReasonGraphemes = 2000
	MaxAppealReasonBytes     = 20000
)

// appealableCollections are the record collections whose instance labels can
// be appealed.
var appealableCollections = map[string]bool{
	"social.coves.community.post":    true,
	"social.coves.community.postv2":  true,
	"social.coves.community.comment": true,
}

// Validate checks the appeal's input shape. It does not read the subject.
func (r *AppealRequest) Validate() error {
	if r.ReporterDID == "" {
		return ErrReporterRequired
	}
	uri, err := syntax.ParseATURI(r.SubjectURI)
	if err != nil {
		return fmt.Errorf("%w: subject uri is not an AT URI", ErrInvalidAppeal)
	}
	if uri.RecordKey() == "" {
		return fmt.Errorf("%w: subject uri does not name a record", ErrInvalidAppeal)
	}
	if !appealableCollections[uri.Collection().String()] {
		return fmt.Errorf("%w: subject must be a Coves post or comment", ErrInvalidAppeal)
	}
	if _, err := syntax.ParseCID(r.SubjectCID); err != nil {
		return fmt.Errorf("%w: subject cid is not a CID", ErrInvalidAppeal)
	}
	if len(r.Reason) > MaxAppealReasonBytes || uniseg.GraphemeClusterCount(r.Reason) > MaxAppealReasonGraphemes {
		return fmt.Errorf("%w: reason exceeds %d graphemes or %d bytes",
			ErrInvalidAppeal, MaxAppealReasonGraphemes, MaxAppealReasonBytes)
	}
	return nil
}
