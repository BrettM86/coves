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
// in requests that carry an image; the others are asked in every request.
type Question struct {
	Key           string `json:"key"`
	Type          string `json:"type"`
	Instructions  string `json:"instructions"`
	RequiresImage bool   `json:"requiresImage"`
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
// with surrounding whitespace.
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
	return policy, nil
}
