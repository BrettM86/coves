package comments

import (
	"errors"
	"fmt"

	"Coves/internal/atproto/embedblobs"
	"Coves/internal/atproto/embedimages"
	coreerrors "Coves/internal/core/errors"
	"Coves/internal/validation"
)

// validSelfLabelValues are the self-label values a comment written through
// this AppView may carry, the same set posts accept.
var validSelfLabelValues = map[string]bool{"nsfw": true, "spoiler": true, "violence": true}

// canonicalizeCommentEmbed returns an object embed in the canonical shape the
// record is written in (embedblobs.CanonicalizeEmbed); a $type naming the wrong
// schema at a non-union ref position wraps ErrInvalidEmbed. Any other value is
// returned unchanged for validateCommentEmbed to judge.
func canonicalizeCommentEmbed(embed interface{}) (interface{}, error) {
	object, isObject := embed.(map[string]interface{})
	if !isObject {
		return embed, nil
	}
	canonical, err := embedblobs.CanonicalizeEmbed(object)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidEmbed, err)
	}
	return canonical, nil
}

// commentEmbedTypes are the embed types a comment may carry. The comment
// lexicon's embed union is open, so the lexicon validator alone would accept
// any $type (social.coves.embed.external among them); this list closes it.
var commentEmbedTypes = map[string]bool{
	"social.coves.embed.images":               true,
	"social.coves.embed.imagesWithAttachment": true,
	"social.coves.embed.post":                 true,
}

// WithLexiconValidator injects the lexicon validator run on the final comment
// record before it is written, on both create and update. Without one, no
// lexicon validation runs; the embedimages checks on an images embed still do.
func WithLexiconValidator(v *validation.LexiconValidator) CommentServiceOption {
	return func(s *commentService) { s.lexiconValidator = v }
}

// LexiconValidator returns the injected lexicon validator, or nil.
func (s *commentService) LexiconValidator() *validation.LexiconValidator {
	return s.lexiconValidator
}

// validateCommentEmbed checks a comment embed on its own. An images embed is
// held to embedimages.Check first, with or without a lexicon validator: more
// than eight images is ErrTooManyImages, and an image that is not a well-formed
// image blob ref wraps ErrInvalidEmbed. With a validator, the embed must also
// be an object whose $type is one of commentEmbedTypes and which satisfies that
// type's lexicon; a failure wraps ErrInvalidEmbed and names the failing part.
// A composite may attach only a quoted post, with or without a validator.
// An absent embed passes.
func (s *commentService) validateCommentEmbed(embed interface{}) error {
	if embed == nil {
		return nil
	}
	object, isObject := embed.(map[string]interface{})
	if isObject {
		if err := embedimages.Check(object); err != nil {
			if errors.Is(err, embedimages.ErrTooManyImages) {
				return fmt.Errorf("%w: %w", ErrTooManyImages, err)
			}
			return fmt.Errorf("%w: %w", ErrInvalidEmbed, err)
		}
		if object["$type"] == "social.coves.embed.imagesWithAttachment" {
			if _, ok := embedblobs.MainGallery(object); !ok {
				return fmt.Errorf("%w: imagesWithAttachment requires an images embed", ErrInvalidEmbed)
			}
			attachment, _ := object["attachment"].(map[string]interface{})
			if attachment["$type"] != "social.coves.embed.post" {
				return fmt.Errorf("%w: imagesWithAttachment on a comment requires a quoted post attachment", ErrInvalidEmbed)
			}
		}
	}
	if s.lexiconValidator == nil {
		return nil
	}
	if !isObject {
		return fmt.Errorf("%w: embed must be an object", ErrInvalidEmbed)
	}
	embedType, ok := object["$type"].(string)
	if !ok {
		return fmt.Errorf("%w: embed.$type is missing or not a string", ErrInvalidEmbed)
	}
	if !commentEmbedTypes[embedType] {
		return fmt.Errorf("%w: embed.$type %q is not allowed on a comment (allowed: social.coves.embed.images, social.coves.embed.imagesWithAttachment, social.coves.embed.post)", ErrInvalidEmbed, embedType)
	}
	if err := s.lexiconValidator.ValidateObject(object, embedType); err != nil {
		return fmt.Errorf("%w: embed (%s): %v", ErrInvalidEmbed, embedType, err)
	}
	return nil
}

// validateCommentRecord checks the record about to be written against
// social.coves.community.comment. The PDS stores social.coves.* records
// without validating them, so this is the last point at which a record this
// AppView signs can be held to its schema.
//
// The embed is checked on its own first, even without a lexicon validator, so
// an invalid embed is ErrInvalidEmbed (or ErrTooManyImages) whatever else is
// wrong. With a valid embed and a validator, any remaining lexicon failure of
// the record is ErrInvalidRecord. A self-label value outside
// validSelfLabelValues is a ValidationError on field "labels".
func (s *commentService) validateCommentRecord(record CommentRecord) error {
	if err := s.validateCommentEmbed(record.Embed); err != nil {
		return err
	}
	if record.Labels != nil {
		for _, label := range record.Labels.Values {
			if !validSelfLabelValues[label.Val] {
				return coreerrors.NewValidationError("labels",
					fmt.Sprintf("unknown content label: %s (valid: nsfw, spoiler, violence)", label.Val))
			}
		}
	}
	if s.lexiconValidator == nil {
		return nil
	}
	if err := s.lexiconValidator.ValidateRecord(record, commentCollection); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRecord, err)
	}
	return nil
}
