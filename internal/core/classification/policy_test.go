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
