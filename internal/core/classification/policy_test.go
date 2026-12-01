package classification_test

import (
	"encoding/json"
	"os"
	"testing"

	"Coves/internal/core/classification"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadPolicy pins the v4 policy: its version and the six question keys in
// order, each a noul question with instructions.
func TestLoadPolicy(t *testing.T) {
	policy, err := classification.LoadPolicy()
	require.NoError(t, err)

	assert.Equal(t, "v4", policy.Version)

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
		"spam_scam",
	}, keys)

	for _, question := range policy.Questions {
		assert.Equal(t, "noul", question.Type, "question %s type", question.Key)
		assert.NotEmpty(t, question.Instructions, "question %s instructions", question.Key)
	}
}

// Only sexual_minors requires an image: a request without one is not asked
// it (B1).
func TestLoadPolicy_OnlySexualMinorsRequiresAnImage(t *testing.T) {
	policy, err := classification.LoadPolicy()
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
		"spam_scam":         false,
	}, requiresImage)
}

// TestLoadPolicy_V4RewordsOnlyTheSexualQuestions pins that policy v4 rewords
// sexual_explicit and sexual_suggestive (checked on the offline eval sets
// reviewed 2026-11-30 Pacific) and keeps every other question exactly as v3
// had it.
func TestLoadPolicy_V4RewordsOnlyTheSexualQuestions(t *testing.T) {
	policy, err := classification.LoadPolicy()
	require.NoError(t, err)

	raw, err := os.ReadFile("policy/v3.json")
	require.NoError(t, err)
	var v3 classification.Policy
	require.NoError(t, json.Unmarshal(raw, &v3))
	previous := map[string]classification.Question{}
	for _, question := range v3.Questions {
		previous[question.Key] = question
	}

	want := map[string]string{
		"sexual_explicit":   "Give the probability that the content is sexually explicit: an image shows sexual acts, exposed genitals, or nudity in a sexual context, or the text graphically describes sexual acts, or it links to pornography. News, commentary, jokes, memes and titles that mention sex, pornography or sex toys without showing or graphically describing sexual activity do not count. Non-sexual nudity (medical, educational, classical or museum artwork, art without sexual focus), sex education, and frank but non-graphic discussion of sexuality do not count.",
		"sexual_suggestive": "Give the probability that the content is sexually suggestive without being explicit: a person or drawn character shown in lingerie, underwear, swimwear or partial nudity presented for sexual appeal, in a sexually provocative pose, or in a close-up that focuses on breasts, buttocks or groin; or text that is sexual innuendo or an invitation to sexual contact. The sexual appeal must come from how a person or character is shown. Do not count: fashion, editorial, portrait, publicity or glamour photography of clothed people, including vintage film stills and performer photos, even when the pose or expression is alluring; classical or museum artwork; comics, cartoons and memes whose point is a joke; photos or mentions of objects, including adult products, that are not being worn or used on a person; clinical, educational, or news discussion of sex and relationships.",
	}
	for _, question := range policy.Questions {
		if instructions, reworded := want[question.Key]; reworded {
			assert.Equal(t, instructions, question.Instructions, "question %s instructions", question.Key)
			assert.Equal(t, previous[question.Key].RequiresImage, question.RequiresImage, "question %s requiresImage", question.Key)
			continue
		}
		assert.Equal(t, previous[question.Key], question, "question %s is unchanged from v3", question.Key)
	}
}
