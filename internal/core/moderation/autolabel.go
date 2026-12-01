package moderation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
)

// codeAutoLabelSuppressedRetracted logs an automatic label left unapplied
// because an instance admin retracted the label at the scored CID.
const codeAutoLabelSuppressedRetracted = "auto_label_suppressed_retracted"

// codeAutoLabelSkippedAlreadyMarked logs an automatic label left unapplied
// because the subject is already self-labelled nsfw or in an nsfw community.
const codeAutoLabelSkippedAlreadyMarked = "auto_label_skipped_already_marked"

// AutoLabelRequest asks for an automatic nsfw label from a stored
// classification result. Subject is the post or comment and the CID the
// result scored; the label applies only while the indexed CID still matches.
type AutoLabelRequest struct {
	Subject StrongRef
	// ResultID is the classification_results row the label comes from. A
	// result takes at most one automatic label action per subject CID it
	// scored, even after an admin retracts the label: the label transaction
	// checks moderation_actions, so the guard outlives the idempotency
	// record (keyed by result ID and CID). A result re-stored at a new CID
	// can label that CID.
	ResultID      int64
	ModelID       string
	PolicyVersion string
}

// AutomaticAttribution names the stored classification result an automatic
// label came from (moderation_actions.classification_*, migration 105). It is
// set only on label actions the instance took on its own behalf.
type AutomaticAttribution struct {
	ResultID      int64
	ModelID       string
	PolicyVersion string
}

// AutoLabelPreCheck runs inside the automatic label transaction after the
// subject is locked and its CID matched, before the already-active check.
// proceed=false leaves the subject unlabelled (OutcomeUnchanged); an error
// fails the call.
type AutoLabelPreCheck func(ctx context.Context, tx Transaction, subject StrongRef) (proceed bool, err error)

// AutoLabelContent applies the instance's nsfw label from a stored
// classification result. The instance DID is both actor and authority. There
// is no reviewed version: the label applies to the current version as long
// as its CID is the one classified.
func (s *service) AutoLabelContent(ctx context.Context, request AutoLabelRequest) (*MutationResult, error) {
	if err := validateLabelSubject(request.Subject); err != nil {
		return nil, err
	}
	resultID := strconv.FormatInt(request.ResultID, 10)
	payload, _ := json.Marshal([6]string{"autoLabel", resultID, request.Subject.URI, request.Subject.CID, request.ModelID, request.PolicyVersion})
	fingerprint := sha256.Sum256(payload)
	return s.applyLabel(ctx, labelMutation{
		actorDID:       s.config.InstanceDID,
		subject:        request.Subject,
		labelValue:     LabelNSFW,
		idempotencyKey: "classification-result:" + resultID + ":" + request.Subject.CID,
		fingerprint:    hex.EncodeToString(fingerprint[:]),
		preChecks:      s.config.AutoLabelPreChecks,
		automatic: &AutomaticAttribution{
			ResultID: request.ResultID, ModelID: request.ModelID, PolicyVersion: request.PolicyVersion,
		},
	})
}

// RetractedLabelSuppression is the automatic-label pre-check that leaves a
// subject unlabelled when instanceDID retracted its nsfw label at the CID the
// result scored.
// An admin labelContent call is never suppressed, a community-scope
// retraction suppresses nothing, and an edit to a new CID is labelled again.
func RetractedLabelSuppression(instanceDID string) AutoLabelPreCheck {
	return func(ctx context.Context, tx Transaction, subject StrongRef) (bool, error) {
		retracted, err := tx.InstanceLabelRetractedAt(ctx, instanceDID, subject.URI, subject.CID)
		if err != nil {
			return false, fmt.Errorf("checking instance label retractions of %s: %w", subject.URI, err)
		}
		if retracted {
			slog.Info("automatic nsfw label suppressed: an instance admin retracted the label at this CID",
				slog.String("code", codeAutoLabelSuppressedRetracted),
				slog.String("subject_uri", subject.URI), slog.String("subject_cid", subject.CID))
			return false, nil
		}
		return true, nil
	}
}

// AlreadyMarkedNSFWSuppression is the automatic-label pre-check that leaves a
// subject unlabelled when it is already self-labelled nsfw or belongs to an
// nsfw community.
func AlreadyMarkedNSFWSuppression() AutoLabelPreCheck {
	return func(ctx context.Context, tx Transaction, subject StrongRef) (bool, error) {
		marked, err := tx.SubjectMarkedNSFW(ctx, subject.URI)
		if err != nil {
			return false, fmt.Errorf("checking existing nsfw marking of %s: %w", subject.URI, err)
		}
		if marked {
			slog.Info("automatic nsfw label skipped: the subject is already self-labelled nsfw or in an nsfw community",
				slog.String("code", codeAutoLabelSkippedAlreadyMarked),
				slog.String("subject_uri", subject.URI), slog.String("subject_cid", subject.CID))
			return false, nil
		}
		return true, nil
	}
}
