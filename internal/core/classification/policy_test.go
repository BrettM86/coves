package classification_test

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"Coves/internal/core/classification"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadPolicy pins the embedded public default policy that LoadPolicy("")
// returns: its version and the seven question keys in order, each a noul
// question with instructions.
func TestLoadPolicy(t *testing.T) {
	policy, err := classification.LoadPolicy("")
	require.NoError(t, err)

	assert.Equal(t, "public-1", policy.Version)

	keys := make([]string, 0, len(policy.Questions))
	for _, question := range policy.Questions {
		keys = append(keys, question.Key)
	}
	require.Equal(t, []string{
		"sexual_explicit",
		"sexual_suggestive",
		"sexual_minors",
		"graphic_violence",
		"hate_harassment",
		"fraud_scam",
		"commercial_spam",
	}, keys)

	for _, question := range policy.Questions {
		assert.Equal(t, "noul", question.Type, "question %s type", question.Key)
		assert.NotEmpty(t, question.Instructions, "question %s instructions", question.Key)
	}
}

// Only sexual_minors requires an image: a request without one is not asked
// it (B1).
func TestLoadPolicy_OnlySexualMinorsRequiresAnImage(t *testing.T) {
	policy, err := classification.LoadPolicy("")
	require.NoError(t, err)

	requiresImage := map[string]bool{}
	for _, question := range policy.Questions {
		requiresImage[question.Key] = question.RequiresImage
	}
	assert.Equal(t, map[string]bool{
		"sexual_explicit":   false,
		"sexual_suggestive": false,
		"sexual_minors":     true,
		"graphic_violence":  false,
		"hate_harassment":   false,
		"fraud_scam":        false,
		"commercial_spam":   false,
	}, requiresImage)
}

// TestLoadPolicy_DefaultKeepsV4SexualViolenceAndHateQuestions pins that the
// public default policy asks the sexual, graphic violence and hate questions
// exactly as policy v4 had them.
func TestLoadPolicy_DefaultKeepsV4SexualViolenceAndHateQuestions(t *testing.T) {
	policy, err := classification.LoadPolicy("")
	require.NoError(t, err)

	raw, err := os.ReadFile("policy/v4.json")
	require.NoError(t, err)
	var v4 classification.Policy
	require.NoError(t, json.Unmarshal(raw, &v4))
	previous := map[string]classification.Question{}
	for _, question := range v4.Questions {
		previous[question.Key] = question
	}
	current := map[string]classification.Question{}
	for _, question := range policy.Questions {
		current[question.Key] = question
	}

	for _, key := range []string{"sexual_explicit", "sexual_suggestive", "sexual_minors", "graphic_violence", "hate_harassment"} {
		require.Contains(t, previous, key)
		assert.Equal(t, previous[key], current[key], "question %s is v4's", key)
	}
}

// writePolicyFile writes content to a policy file in a temporary directory
// and returns its path.
func writePolicyFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// TestLoadPolicy_FromFile: a valid policy file is returned verbatim, its
// version and questions in file order (B2).
func TestLoadPolicy_FromFile(t *testing.T) {
	path := writePolicyFile(t, `{
		"version": "private-test-1",
		"questions": [
			{"key": "sexual_explicit", "type": "noul", "instructions": "Private explicit wording."},
			{"key": "sexual_minors", "type": "noul", "instructions": "Private minors wording.", "requiresImage": true},
			{"key": "private_only", "type": "noul", "instructions": "Private-only question."}
		]
	}`)

	policy, err := classification.LoadPolicy(path)
	require.NoError(t, err)

	assert.Equal(t, classification.Policy{
		Version: "private-test-1",
		Questions: []classification.Question{
			{Key: "sexual_explicit", Type: "noul", Instructions: "Private explicit wording."},
			{Key: "sexual_minors", Type: "noul", Instructions: "Private minors wording.", RequiresImage: true},
			{Key: "private_only", Type: "noul", Instructions: "Private-only question."},
		},
	}, policy)
}

// TestLoadPolicy_RejectsInvalidFile: each fixture breaks exactly one rule and
// LoadPolicy refuses it with an error naming that rule (B3). Every fixture
// carries privateWording in its instructions, and no error may quote it: the
// file's wording is private.
func TestLoadPolicy_RejectsInvalidFile(t *testing.T) {
	const privateWording = "SENTINEL-PRIVATE-WORDING"
	const validQuestion = `{"key": "sexual_explicit", "type": "noul", "instructions": "` + privateWording + ` explicit."}`
	tests := []struct {
		name      string
		content   string // empty means no file is written
		wantError string
		noWording bool // the fixture has nowhere to carry privateWording
	}{
		{name: "missing file", wantError: "reading classification policy file"},
		{
			name: "invalid JSON", content: `{"version": "private-test-1", "questions": [` + validQuestion + `,`,
			wantError: "decoding classification policy",
		},
		{
			name: "empty version", content: `{"version": "", "questions": [` + validQuestion + `]}`,
			wantError: "no version",
		},
		// With no questions this fixture has no instructions to carry the wording.
		{
			name: "no questions", content: `{"version": "private-test-1", "questions": []}`,
			wantError: "no questions", noWording: true,
		},
		{
			name: "question missing key", content: `{"version": "private-test-1", "questions": [` + validQuestion +
				`, {"key": "", "type": "noul", "instructions": "` + privateWording + ` keyless."}]}`,
			wantError: "incomplete question",
		},
		{
			name: "question missing type", content: `{"version": "private-test-1", "questions": [` + validQuestion +
				`, {"key": "fraud_scam", "type": "", "instructions": "` + privateWording + ` typeless."}]}`,
			wantError: "incomplete question",
		},
		{
			name: "question missing instructions", content: `{"version": "private-test-1", "questions": [` + validQuestion +
				`, {"key": "fraud_scam", "type": "noul", "instructions": ""}]}`,
			wantError: "incomplete question",
		},
		{
			name: "duplicate question key", content: `{"version": "private-test-1", "questions": [` + validQuestion +
				`, {"key": "sexual_explicit", "type": "noul", "instructions": "` + privateWording + ` second."}]}`,
			wantError: "twice",
		},
		{
			name: "version of the public default", content: `{"version": "public-1", "questions": [` + validQuestion + `]}`,
			wantError: "public default version",
		},
		{
			name: "unknown question field", content: `{"version": "private-test-1", "questions": [` + validQuestion +
				`, {"key": "sexual_minors", "type": "noul", "instructions": "` + privateWording + ` minors.", "requires_image": true}]}`,
			wantError: "requires_image",
		},
		{
			name: "unknown top-level field", content: `{"version": "private-test-1", "questions": [` + validQuestion + `], "reviewer_notes": "ignored"}`,
			wantError: "reviewer_notes",
		},
		{
			name: "trailing data after the policy", content: `{"version": "private-test-1", "questions": [` + validQuestion + `]} {}`,
			wantError: "trailing",
		},
		{
			name: "version with surrounding whitespace", content: `{"version": "v9 ", "questions": [` + validQuestion + `]}`,
			wantError: "whitespace",
		},
		{
			name: "version of only whitespace", content: `{"version": "   ", "questions": [` + validQuestion + `]}`,
			wantError: "whitespace",
		},
		{
			name: "question key with surrounding whitespace", content: `{"version": "private-test-1", "questions": [` + validQuestion +
				`, {"key": " fraud_scam", "type": "noul", "instructions": "` + privateWording + ` fraud."}]}`,
			wantError: "whitespace",
		},
		{
			name: "non-string instructions", content: `{"version": "private-test-1", "questions": [` + validQuestion +
				`, {"key": "fraud_scam", "type": "noul", "instructions": 7}]}`,
			wantError: "instructions",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "missing.json")
			if test.content != "" && !test.noWording {
				require.Contains(t, test.content, privateWording, "every fixture carries the private wording")
			}
			if test.content != "" {
				path = writePolicyFile(t, test.content)
			}

			_, err := classification.LoadPolicy(path)

			require.Error(t, err)
			// The error names the file, whose temporary path carries the
			// subtest name, so the rule is matched with the path removed.
			message := strings.ReplaceAll(err.Error(), path, "<path>")
			assert.Contains(t, message, test.wantError)
			assert.NotContains(t, err.Error(), privateWording, "the error must not quote the file's wording")
			if test.content == "" {
				assert.ErrorIs(t, err, fs.ErrNotExist)
			}
		})
	}
}

// TestLoadPolicy_ImageOnlyField: a question's "imageOnly": true decodes to
// Question.ImageOnly; a question without the field is not image-only, and
// neither is any question of the public default policy (B1).
func TestLoadPolicy_ImageOnlyField(t *testing.T) {
	path := writePolicyFile(t, `{
		"version": "private-test-1",
		"questions": [
			{"key": "sexual_explicit", "type": "noul", "instructions": "Private explicit wording.", "imageOnly": true},
			{"key": "sexual_minors", "type": "noul", "instructions": "Private minors wording.", "requiresImage": true, "imageOnly": true},
			{"key": "fraud_scam", "type": "noul", "instructions": "Private fraud wording."}
		]
	}`)

	policy, err := classification.LoadPolicy(path)
	require.NoError(t, err)

	assert.Equal(t, classification.Policy{
		Version: "private-test-1",
		Questions: []classification.Question{
			{Key: "sexual_explicit", Type: "noul", Instructions: "Private explicit wording.", ImageOnly: true},
			{Key: "sexual_minors", Type: "noul", Instructions: "Private minors wording.", RequiresImage: true, ImageOnly: true},
			{Key: "fraud_scam", Type: "noul", Instructions: "Private fraud wording."},
		},
	}, policy)

	defaultPolicy, err := classification.LoadPolicy("")
	require.NoError(t, err)
	for _, question := range defaultPolicy.Questions {
		assert.False(t, question.ImageOnly, "default question %s is image-only", question.Key)
	}
}

// TestLoadPolicy_ImageOnlyValidation: a policy with an image-only question
// must make every question that requires an image image-only too, or that
// question would never be asked of a post with images; otherwise imageOnly
// is allowed on any question of any type (B2). A rejection names the
// question and never quotes the file's wording.
func TestLoadPolicy_ImageOnlyValidation(t *testing.T) {
	const privateWording = "SENTINEL-PRIVATE-WORDING"
	tests := []struct {
		name    string
		content string
		// wantError is empty for an accepted policy; wantImageOnly then maps
		// each question key to its decoded ImageOnly.
		wantError     string
		wantImageOnly map[string]bool
	}{
		{
			name: "image-only question while a requiresImage question is not image-only",
			content: `{"version": "private-test-1", "questions": [
				{"key": "sexual_explicit", "type": "noul", "instructions": "` + privateWording + ` explicit.", "imageOnly": true},
				{"key": "sexual_minors", "type": "noul", "instructions": "` + privateWording + ` minors.", "requiresImage": true},
				{"key": "fraud_scam", "type": "noul", "instructions": "` + privateWording + ` fraud."}
			]}`,
			wantError: "sexual_minors",
		},
		{
			name: "image-only on a requiresImage question and on a question that does not require an image",
			content: `{"version": "private-test-1", "questions": [
				{"key": "sexual_explicit", "type": "noul", "instructions": "` + privateWording + ` explicit.", "imageOnly": true},
				{"key": "sexual_minors", "type": "noul", "instructions": "` + privateWording + ` minors.", "requiresImage": true, "imageOnly": true},
				{"key": "fraud_scam", "type": "noul", "instructions": "` + privateWording + ` fraud."}
			]}`,
			wantImageOnly: map[string]bool{"sexual_explicit": true, "sexual_minors": true, "fraud_scam": false},
		},
		{
			name: "image-only on a question whose type is not noul",
			content: `{"version": "private-test-1", "questions": [
				{"key": "nudity_level", "type": "ordinal", "instructions": "` + privateWording + ` nudity.", "imageOnly": true},
				{"key": "fraud_scam", "type": "noul", "instructions": "` + privateWording + ` fraud."}
			]}`,
			wantImageOnly: map[string]bool{"nudity_level": true, "fraud_scam": false},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writePolicyFile(t, test.content)

			policy, err := classification.LoadPolicy(path)

			if test.wantError == "" {
				require.NoError(t, err)
				imageOnly := map[string]bool{}
				for _, question := range policy.Questions {
					imageOnly[question.Key] = question.ImageOnly
				}
				assert.Equal(t, test.wantImageOnly, imageOnly)
				return
			}
			require.Error(t, err, "the policy must be refused")
			message := strings.ReplaceAll(err.Error(), path, "<path>")
			assert.Contains(t, message, test.wantError)
			assert.NotContains(t, err.Error(), privateWording, "the error must not quote the file's wording")
		})
	}
}

// TestLoadPolicy_TextScope: a question's textScope is "imagePosts" or
// "postsAndComments" and decodes to its constant; a question without it
// decodes to the zero value. Any other value, a textScope on a question that
// is image-only or requires an image, and a textScope in a policy with no
// image-only question are refused, the error naming the policy version and
// the question key and never quoting the question's instructions.
func TestLoadPolicy_TextScope(t *testing.T) {
	const (
		privateWording = "SENTINEL-TEXTSCOPE-WORDING"
		version        = "vtsq-private-41"
		scopedKey      = "kq_scoped_minors"
	)
	// policyWith returns a policy file with an image-only question, an
	// unscoped question and scopedKey carrying scopedFields (the JSON members
	// after its instructions, each with a leading comma).
	policyWith := func(scopedFields string) string {
		return `{"version": "` + version + `", "questions": [
			{"key": "kq_picture", "type": "noul", "instructions": "` + privateWording + ` picture.", "imageOnly": true},
			{"key": "kq_plain", "type": "noul", "instructions": "` + privateWording + ` plain."},
			{"key": "` + scopedKey + `", "type": "noul", "instructions": "` + privateWording + ` scoped."` + scopedFields + `}
		]}`
	}

	t.Run("accepted", func(t *testing.T) {
		for _, test := range []struct {
			name          string
			content       string
			wantTextScope map[string]classification.TextScope
		}{
			{
				name:    "imagePosts",
				content: policyWith(`, "textScope": "imagePosts"`),
				wantTextScope: map[string]classification.TextScope{
					"kq_picture": "", "kq_plain": "", scopedKey: classification.TextScopeImagePosts,
				},
			},
			{
				name:    "postsAndComments",
				content: policyWith(`, "textScope": "postsAndComments"`),
				wantTextScope: map[string]classification.TextScope{
					"kq_picture": "", "kq_plain": "", scopedKey: classification.TextScopePostsAndComments,
				},
			},
		} {
			t.Run(test.name, func(t *testing.T) {
				policy, err := classification.LoadPolicy(writePolicyFile(t, test.content))
				require.NoError(t, err)

				textScope := map[string]classification.TextScope{}
				for _, question := range policy.Questions {
					textScope[question.Key] = question.TextScope
				}
				assert.Equal(t, test.wantTextScope, textScope)
			})
		}
	})

	t.Run("refused", func(t *testing.T) {
		for _, test := range []struct {
			name    string
			content string
		}{
			{name: "empty string", content: policyWith(`, "textScope": ""`)},
			{name: "unknown value", content: policyWith(`, "textScope": "allText"`)},
			{name: "boolean", content: policyWith(`, "textScope": true`)},
			{name: "null", content: policyWith(`, "textScope": null`)},
			{name: "number", content: policyWith(`, "textScope": 1`)},
			{name: "with imageOnly", content: policyWith(`, "textScope": "imagePosts", "imageOnly": true`)},
			{name: "with requiresImage and imageOnly", content: policyWith(`, "textScope": "postsAndComments", "requiresImage": true, "imageOnly": true`)},
			{name: "with requiresImage alone", content: policyWith(`, "textScope": "imagePosts", "requiresImage": true`)},
			{
				name: "policy without an image-only question",
				content: `{"version": "` + version + `", "questions": [
					{"key": "kq_plain", "type": "noul", "instructions": "` + privateWording + ` plain."},
					{"key": "` + scopedKey + `", "type": "noul", "instructions": "` + privateWording + ` scoped.", "textScope": "imagePosts"}
				]}`,
			},
		} {
			t.Run(test.name, func(t *testing.T) {
				path := writePolicyFile(t, test.content)

				_, err := classification.LoadPolicy(path)

				require.Error(t, err, "the policy must be refused")
				message := strings.ReplaceAll(err.Error(), path, "<path>")
				assert.Contains(t, message, version, "the error names the policy version")
				assert.Contains(t, message, scopedKey, "the error names the question key")
				assert.NotContains(t, message, privateWording, "the error must not quote the question's instructions")
			})
		}
	})
}
