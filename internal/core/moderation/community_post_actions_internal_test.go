package moderation

import (
	"testing"

	"Coves/internal/atproto/pds"

	"github.com/stretchr/testify/assert"
)

// TestRecordHasModerator pins that a moderator key counts whatever its value,
// including JSON null, matching the consumer and posts.readStandingRecord.
func TestRecordHasModerator(t *testing.T) {
	for _, test := range []struct {
		name  string
		value map[string]any
		want  bool
	}{
		{"absent key", map[string]any{"code": "spam"}, false},
		{"string value", map[string]any{"moderator": "did:plc:moderator"}, true},
		{"null value", map[string]any{"moderator": nil}, true},
		{"non-string value", map[string]any{"moderator": float64(7)}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, recordHasModerator(&pds.RecordResponse{Value: test.value}))
		})
	}
}
