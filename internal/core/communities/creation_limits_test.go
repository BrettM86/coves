package communities_test

import (
	"strings"
	"testing"

	"Coves/internal/core/communities"
)

// A creation limit refusal's message names the limit without claiming how many
// communities the user made, since pending and failed attempts count too, and
// an unrecognised code is never described as the per-account limit.
func TestCreationLimitError_Message(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		err      *communities.CreationLimitError
		wantHave []string
		wantLack []string
	}{
		{
			name:     "per-account weekly limit",
			err:      &communities.CreationLimitError{Code: communities.CreationLimitAccountWeekly, Limit: 3},
			wantHave: []string{"3 community creations per account in 7 days", "retry it with the same name"},
		},
		{
			name:     "unrecognised code",
			err:      &communities.CreationLimitError{Code: "something-else", Limit: 5},
			wantHave: []string{"community creation limit"},
			wantLack: []string{"per account"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			message := test.err.Error()
			for _, phrase := range test.wantHave {
				if !strings.Contains(message, phrase) {
					t.Errorf("the message should mention %q, got %q", phrase, message)
				}
			}
			for _, phrase := range test.wantLack {
				if strings.Contains(message, phrase) {
					t.Errorf("the message should not mention %q, got %q", phrase, message)
				}
			}
		})
	}
}
