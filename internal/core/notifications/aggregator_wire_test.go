package notifications_test

import (
	"encoding/json"
	"testing"

	"Coves/internal/core/notifications"
	"Coves/internal/core/posts"
	"Coves/internal/core/users"

	"github.com/stretchr/testify/require"
)

// TestAggregatorFlagJSON: every actor view a client reads writes
// "aggregator":true for an aggregator and leaves the key out otherwise.
func TestAggregatorFlagJSON(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		want  bool
	}{
		{"post author view, aggregator", posts.AuthorView{DID: "did:plc:a", Handle: "a.test", Aggregator: true}, true},
		{"post author view, plain", posts.AuthorView{DID: "did:plc:a", Handle: "a.test"}, false},
		{"notification profile view, aggregator", notifications.ProfileView{DID: "did:plc:a", Aggregator: true}, true},
		{"notification profile view, plain", notifications.ProfileView{DID: "did:plc:a"}, false},
		{"detailed profile view, aggregator", users.ProfileViewDetailed{DID: "did:plc:a", Aggregator: true}, true},
		{"detailed profile view, plain", users.ProfileViewDetailed{DID: "did:plc:a"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.value)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &fields))
			value, present := fields["aggregator"]
			if tc.want {
				require.True(t, present, "aggregator key missing: %s", raw)
				require.JSONEq(t, `true`, string(value))
			} else {
				require.False(t, present, "aggregator key must be omitted for a plain account: %s", raw)
			}
		})
	}
}
