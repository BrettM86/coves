package saves

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestExecuteSimultaneousSave(t *testing.T) {
	for _, change := range []string{"confirmed", "retired", "replaced"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, source := executeFixture(t)
				var live Group
				var observations, writes int
				blocked := make(chan struct{})
				s.Observe = func(context.Context, GrantWork, string, string) (Group, error) {
					observations++
					return live, nil
				}
				s.Create = func(context.Context, GrantWork, string, Bookmark) (string, error) {
					writes++
					return "", ErrOutcomeUnknown
				}
				s.Verify = func(_ context.Context, _ GrantWork, _ string, b Bookmark) (string, error) {
					<-blocked
					live = Group{Subject: pageSubject, SavedAt: time.Now().UTC(), Identities: []Identity{{Key: b.Key, CID: pageCID}}}
					return pageCID, nil
				}
				var items [2]PageItem
				var errs [2]error
				for i := range items {
					go func() { items[i], errs[i] = s.Save(t.Context(), pageGrant().OwnerDID, "web", pageSubject) }()
					synctest.Wait()
				}
				beforeRelease := observations
				var want error
				switch change {
				case "retired":
					source.loggedOut, want = true, errDeniedPage
				case "replaced":
					source.current.Incarnation, want = "new", ErrGrantReplaced
				}
				close(blocked)
				synctest.Wait()
				require.Equal(t, 1, beforeRelease, "second observation escaped reconciliation")
				require.Equal(t, 1, writes)
				for _, err := range errs {
					require.ErrorIs(t, err, want)
				}
				if want == nil {
					require.NotEmpty(t, items[0].SaveVersion)
					require.Equal(t, items[0], items[1])
				} else {
					require.Zero(t, items)
					require.Equal(t, 1, observations)
				}
			})
		})
	}
}
