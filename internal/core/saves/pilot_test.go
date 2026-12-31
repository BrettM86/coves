package saves

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSavesPilotDelayedPage(t *testing.T) {
	w := pageGrant()
	for _, tc := range []struct {
		name                     string
		member, complete, hidden bool
		state                    string
		items                    int
	}{
		{"verified", true, true, false, "delayed", 1},
		{"first import", true, false, false, "syncing", 0},
		{"rebuilding", true, true, true, "syncing", 0},
		{"confirmed absence", false, false, false, "delayed", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &pageSource{current: w, member: tc.member, progress: Progress{
				Authorized: true, Delayed: true, Hidden: tc.hidden, PreviouslyComplete: tc.complete, Applied: tc.complete, Backfilled: tc.complete,
			}}
			s := PageService{
				Access: source, Tokens: PageTokens{1}, Discovery: &Discovery{Catalogue: source, Lookup: func(context.Context, GrantWork) (string, error) { return "", nil }},
				Groups: func(context.Context, GrantWork, string, int, Position) ([]Group, Position, error) {
					return []Group{{Subject: pageSubject, Identities: []Identity{{Key: pageKey, CID: pageCID}}}}, Position{}, nil
				},
			}
			page, err := s.Read(t.Context(), w.OwnerDID, "web", "all", 1, "")
			require.NoError(t, err)
			require.Equal(t, tc.state, page.SyncState)
			require.Len(t, page.Items, tc.items)
		})
	}
}
