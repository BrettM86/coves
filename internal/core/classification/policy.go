package classification

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// Question is one classifier question. One with RequiresImage is asked only
// in requests that carry an image; without an image-only question in the
// policy, the others are asked in every request.
// ImageOnly splits a post with images (see Worker.process): its images go
// out without the post's text, asked only the image-only questions, and one
// more request carries the text and the other questions. A policy without an
// image-only question never splits.
// TextScope, set only in a policy with an image-only question, limits where a
// text question is asked; a question without it is asked as above.
type Question struct {
	Key           string    `json:"key"`
	Type          string    `json:"type"`
	Instructions  string    `json:"instructions"`
	RequiresImage bool      `json:"requiresImage"`
	ImageOnly     bool      `json:"imageOnly"`
	TextScope     TextScope `json:"textScope,omitempty"`
}

// TextScope is a question's textScope: which text requests ask it. The zero
// value, the field absent, asks it on every text request.
type TextScope string

const (
	// TextScopeImagePosts asks the question only on the text request of a
	// split post, a post with images.
	TextScopeImagePosts TextScope = "imagePosts"
	// TextScopePostsAndComments asks the question on the text request of a
	// split post and on every request of a text-only post or a comment.
	TextScopePostsAndComments TextScope = "postsAndComments"
	// textScopeInvalid marks a textScope present in the file with any other
	// value, so decodePolicy refuses it with the policy version and question
	// key, which a decoding error would not name. A TextScope is valid only
	// after decodePolicy has checked it; LoadPolicy is the only decode path.
	textScopeInvalid TextScope = "\x00invalid"
)

// UnmarshalJSON accepts only the textScope strings "imagePosts" and
// "postsAndComments"; any other value, null included, decodes to an invalid
// marker that decodePolicy refuses. The result is valid only after
// decodePolicy has checked it.
func (s *TextScope) UnmarshalJSON(data []byte) error {
	var value string
	if json.Unmarshal(data, &value) == nil {
		switch TextScope(value) {
		case TextScopeImagePosts, TextScopePostsAndComments:
			*s = TextScope(value)
			return nil
		}
	}
	*s = textScopeInvalid
	return nil
}

// Policy is a versioned set of classifier questions.
type Policy struct {
	Version   string     `json:"version"`
	Questions []Question `json:"questions"`
}

// defaultPolicyJSON is the public default policy, used when no policy file is
// configured: in development, in CI, and on any instance that has not written
// its own wording. Production wording is private, kept out of this
// open-source repository so nobody can write content around it, and loaded
// from the file named by CLASSIFIER_POLICY_FILE.
//
//go:embed policy/default.json
var defaultPolicyJSON []byte

// LoadPolicy returns the classification policy. An empty path returns the
// embedded public default policy; otherwise it reads the policy from the JSON
// file at path (CLASSIFIER_POLICY_FILE), which holds the private production
// wording. A file that is missing, unreadable or invalid is an error, so a
// misconfigured server fails at startup instead of classifying with the
// public wording. A file may not reuse the default's version: every result
// records its policy version, so two wordings must never share one.
func LoadPolicy(path string) (Policy, error) {
	defaultPolicy, err := decodePolicy(defaultPolicyJSON)
	if err != nil {
		return Policy{}, fmt.Errorf("default classification policy: %w", err)
	}
	if path == "" {
		return defaultPolicy, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Policy{}, fmt.Errorf("reading classification policy file: %w", err)
	}
	// The file's contents are private, so no error below quotes them beyond
	// the version and question keys.
	policy, err := decodePolicy(raw)
	if err != nil {
		return Policy{}, fmt.Errorf("classification policy file %s: %w", path, err)
	}
	if policy.Version == defaultPolicy.Version {
		return Policy{}, fmt.Errorf("classification policy file %s uses the public default version %q; give it its own version", path, policy.Version)
	}
	return policy, nil
}

// trimmedNonEmpty reports whether value is non-empty and has no leading or
// trailing whitespace.
func trimmedNonEmpty(value string) bool {
	trimmed := strings.TrimSpace(value)
	return trimmed != "" && trimmed == value
}

// decodePolicy decodes and validates a policy: it needs a version, at least
// one question, and every question a unique key, a type and instructions. It
// refuses unknown fields, data after the policy, and a version or question key
// with surrounding whitespace. A policy with an image-only question must make
// every question that requires an image image-only too: otherwise that
// question would never be asked for a split post, since its image requests
// ask only image-only questions and its text request skips questions that
// require an image. A question's textScope must be "imagePosts" or
// "postsAndComments", on a question that is neither image-only nor requires
// an image, in a policy with an image-only question: only that policy has the
// split text request the textScope is about.
func decodePolicy(raw []byte) (Policy, error) {
	var policy Policy
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&policy); err != nil {
		// A syntax error carries only an offset and an unknown-field error only
		// the field's name, never the file's other text.
		return Policy{}, fmt.Errorf("decoding classification policy: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return Policy{}, errors.New("decoding classification policy: trailing data after the policy")
	}
	if policy.Version != "" && !trimmedNonEmpty(policy.Version) {
		return Policy{}, fmt.Errorf("classification policy version %q has surrounding whitespace or is only whitespace", policy.Version)
	}
	if policy.Version == "" || len(policy.Questions) == 0 {
		return Policy{}, errors.New("classification policy has no version or no questions")
	}
	keys := make(map[string]bool, len(policy.Questions))
	for _, question := range policy.Questions {
		if question.Key != "" && !trimmedNonEmpty(question.Key) {
			return Policy{}, fmt.Errorf("classification policy %s has question key %q with surrounding whitespace or only whitespace", policy.Version, question.Key)
		}
		if question.Key == "" || question.Type == "" || question.Instructions == "" {
			return Policy{}, fmt.Errorf("classification policy %s has an incomplete question %q", policy.Version, question.Key)
		}
		if keys[question.Key] {
			return Policy{}, fmt.Errorf("classification policy %s asks question %q twice", policy.Version, question.Key)
		}
		keys[question.Key] = true
	}
	hasImageOnly := policy.hasImageOnly()
	for _, question := range policy.Questions {
		if question.TextScope == "" {
			continue
		}
		// Errors name only the version and key; an invalid value is not kept.
		switch {
		case question.TextScope != TextScopeImagePosts && question.TextScope != TextScopePostsAndComments:
			return Policy{}, fmt.Errorf("classification policy %s has question %q with a textScope that is not \"imagePosts\" or \"postsAndComments\"", policy.Version, question.Key)
		case question.ImageOnly || question.RequiresImage:
			return Policy{}, fmt.Errorf("classification policy %s has question %q with a textScope that is image-only or requires an image; a textScope question is asked only of text", policy.Version, question.Key)
		case !hasImageOnly:
			return Policy{}, fmt.Errorf("classification policy %s has question %q with a textScope but no image-only question, so no post is split and the textScope has no text request to ask it on", policy.Version, question.Key)
		}
	}
	if hasImageOnly {
		for _, question := range policy.Questions {
			if question.RequiresImage && !question.ImageOnly {
				return Policy{}, fmt.Errorf("classification policy %s has image-only questions, so question %q, which requires an image, must be image-only too", policy.Version, question.Key)
			}
		}
	}
	return policy, nil
}

// hasImageOnly reports whether any of the policy's questions is image-only.
func (p Policy) hasImageOnly() bool {
	for _, question := range p.Questions {
		if question.ImageOnly {
			return true
		}
	}
	return false
}
