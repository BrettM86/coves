package saves

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"
)

func executeFixture(t *testing.T) (*SaveService, *pageSource) {
	t.Helper()
	p, source := provisionFixture(t)
	p.Discovery("web").Lookup = func(context.Context, GrantWork) (string, error) { return pageSpace, nil }
	return &SaveService{
		Provisioner: p, Tokens: PageTokens{7},
		Observe: func(ctx context.Context, w GrantWork, session, subject string) (Group, error) {
			require.Equal(t, pageGrant(), w)
			require.Equal(t, "web", session)
			_, bounded := ctx.Deadline()
			require.True(t, bounded)
			return Group{}, nil
		},
		Create: func(context.Context, GrantWork, string, Bookmark) (string, error) {
			t.Fatal("unexpected write")
			return "", nil
		},
		Verify: func(context.Context, GrantWork, string, Bookmark) (string, error) {
			t.Fatal("unexpected verification")
			return "", nil
		},
		Indexed:    func(context.Context, GrantWork, []string) (map[string][]Identity, error) { return nil, nil },
		KeyHistory: func(context.Context, GrantWork, []Identity) (map[string]bool, error) { return nil, nil },
		SyncIssue:  func(context.Context, GrantWork) {},
	}, source
}

func TestExecuteObservedSave(t *testing.T) {
	for _, state := range []string{"unindexed", "stale projection", "conflicting replacement"} {
		t.Run(state, func(t *testing.T) {
			s, source := executeFixture(t)
			w := pageGrant()
			ids := []Identity{{Key: pageKey, CID: pageCID}, {Key: "3l2rf77f6ww23", CID: "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"}}
			date := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
			s.Observe = func(_ context.Context, work GrantWork, session, subject string) (Group, error) {
				require.Equal(t, w, work)
				require.Equal(t, "web", session)
				require.Equal(t, pageSubject, subject)
				return Group{Subject: pageSubject, SavedAt: date, Identities: ids}, nil
			}
			old := Identity{Key: "3l2rf77f6ww24", CID: pageCID}
			if state == "conflicting replacement" {
				old.Key = "3l2rf77f6ww23"
			}
			indexed := map[string][]Identity{}
			if state != "unindexed" {
				source.progress.Backfilled = true
				source.progress.Applied = true
				indexed[pageSubject] = []Identity{old}
			}
			s.Indexed = func(_ context.Context, work GrantWork, subjects []string) (map[string][]Identity, error) {
				require.Equal(t, w, work)
				require.Equal(t, []string{pageSubject}, subjects)
				return indexed, nil
			}
			var issue GrantWork
			s.SyncIssue = func(_ context.Context, work GrantWork) { issue = work }
			got, err := s.Save(t.Context(), w.OwnerDID, "web", pageSubject)
			if state != "unindexed" {
				require.Equal(t, w, issue)
				require.Equal(t, []Identity{old}, indexed[pageSubject])
			} else {
				require.Empty(t, indexed)
			}
			if state == "conflicting replacement" {
				require.ErrorIs(t, err, ErrScopeRetry)
				require.Zero(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, pageSubject, got.Subject)
			require.Equal(t, date, got.SavedAt)
			require.NoError(t, s.Tokens.CheckVersion(w, pageSubject, ids, got.SaveVersion))
		})
	}
}

func TestExecuteFreshSave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := executeFixture(t)
		w := pageGrant()
		used := map[string]bool{}
		var live Group
		observe := s.Observe
		s.Observe = func(ctx context.Context, work GrantWork, session, subject string) (Group, error) {
			_, err := observe(ctx, work, session, subject)
			return live, err
		}
		s.Create = func(ctx context.Context, work GrantWork, session string, b Bookmark) (string, error) {
			require.Equal(t, w, work)
			require.Equal(t, "web", session)
			_, bounded := ctx.Deadline()
			require.True(t, bounded)
			_, err := syntax.ParseTID(b.Key)
			require.NoError(t, err)
			require.False(t, used[b.Key], "reused immutable record key")
			used[b.Key] = true
			date, err := syntax.ParseDatetimeTime(b.CreatedAt)
			require.NoError(t, err)
			require.True(t, date.Equal(time.Now().UTC()))
			require.Regexp(t, `(Z|\+00:00)$`, b.CreatedAt)
			live = Group{Subject: b.Subject, SavedAt: date, Identities: []Identity{{Key: b.Key, CID: pageCID}}}
			return pageCID, nil
		}
		for _, subject := range []string{pageSubject, pageSubject, provisionComment} {
			live = Group{} // removed on the PDS; clock has not advanced
			got, err := s.Save(t.Context(), w.OwnerDID, "web", subject)
			require.NoError(t, err)
			require.Equal(t, subject, live.Subject)
			require.Equal(t, subject, got.Subject)
			require.NoError(t, s.Tokens.CheckVersion(w, subject, live.Identities, got.SaveVersion))
			repeat, err := s.Save(t.Context(), w.OwnerDID, "web", subject)
			require.NoError(t, err)
			require.Equal(t, got, repeat)
		}
		require.Len(t, used, 3)
	})
}

func TestExecuteNoDispatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{{"no permission", errDeniedPage}, {"no longer visible", ErrInvalidSubject}, {"incomplete observation", ErrScopeRetry}} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := executeFixture(t)
			session := "web"
			if tc.want == errDeniedPage {
				session = "plain"
			}
			if tc.want == ErrInvalidSubject {
				s.Provisioner.Visible = func(context.Context, string, string) (bool, error) { return false, nil }
			}
			s.Observe = func(context.Context, GrantWork, string, string) (Group, error) {
				require.Equal(t, ErrScopeRetry, tc.want)
				return Group{}, ErrScopeRetry
			}
			got, err := s.Save(t.Context(), pageGrant().OwnerDID, session, pageSubject)
			require.ErrorIs(t, err, tc.want)
			require.Zero(t, got)
		})
	}
}

func TestExecuteLateChanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"withdrawal during projection failure", errDeniedPage}, {"removed during observation", ErrInvalidSubject}, {"visibility outage", ErrScopeRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, source := executeFixture(t)
			s.Observe = func(context.Context, GrantWork, string, string) (Group, error) {
				if tc.want == errDeniedPage {
					source.stateErr = errDeniedPage
					source.afterState = func() { source.loggedOut = true }
				} else {
					s.Provisioner.Visible = func(context.Context, string, string) (bool, error) {
						if tc.want == ErrScopeRetry {
							return false, context.DeadlineExceeded
						}
						return false, nil
					}
				}
				return Group{}, nil
			}
			got, err := s.Save(t.Context(), pageGrant().OwnerDID, "web", pageSubject)
			require.ErrorIs(t, err, tc.want)
			require.Zero(t, got)
		})
	}
}

func TestExecuteReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"present after absence", nil},
		{"still absent", ErrOutcomeUnknown},
		{"verification unavailable", ErrOutcomeUnknown},
		{"verification conflict", ErrOutcomeUnknown},
		{"grant read unavailable", ErrOutcomeUnknown},
		{"lost reply then same grant paused", ErrOutcomeUnknown},
		{"rejected", ErrScopeRetry},
		{"accepted then grant outage", ErrOutcomeUnknown},
		{"unsupported", ErrSpacesUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, source := executeFixture(t)
			var attempted Bookmark
			s.Create = func(_ context.Context, _ GrantWork, _ string, b Bookmark) (string, error) {
				require.Zero(t, attempted, "no replacement write")
				attempted = b
				if tc.name == "accepted then grant outage" {
					source.grantErr = ErrScopeRetry
					return pageCID, nil
				}
				if tc.name == "unsupported" {
					return "", ErrSpacesUnsupported
				}
				if tc.name == "rejected" {
					return "", ErrScopeRetry
				}
				if tc.name == "grant read unavailable" {
					source.grantErr = ErrScopeRetry
				}
				if tc.name == "lost reply then same grant paused" {
					source.grantErr = &GrantPause{Work: pageGrant(), Cause: errDeniedPage}
				}
				return "", ErrOutcomeUnknown
			}
			checks := 0
			issues := 0
			s.SyncIssue = func(context.Context, GrantWork) { issues++ }
			s.Verify = func(ctx context.Context, w GrantWork, session string, b Bookmark) (string, error) {
				require.Equal(t, pageGrant(), w)
				require.Equal(t, "web", session)
				require.Equal(t, attempted, b)
				_, bounded := ctx.Deadline()
				require.True(t, bounded)
				checks++
				require.LessOrEqual(t, checks, 10, "unbounded exact verification")
				switch tc.name {
				case "present after absence":
					if checks > 1 {
						return pageCID, nil
					}
				case "still absent":
				case "verification unavailable":
					return "", ErrScopeRetry
				case "verification conflict":
					return "", ErrBookmarkConflict
				default:
					t.Fatal("verification after rejection or unverified permission")
				}
				return "", nil
			}
			got, err := s.Save(t.Context(), pageGrant().OwnerDID, "web", pageSubject)
			require.NotEmpty(t, attempted.Key)
			require.ErrorIs(t, err, tc.want)
			if tc.name == "verification conflict" {
				require.Equal(t, 1, checks)
				require.Equal(t, 1, issues)
			} else {
				require.Zero(t, issues)
			}
			if tc.name == "still absent" || tc.name == "verification unavailable" {
				require.Positive(t, checks)
			}
			if tc.want != nil {
				require.Zero(t, got)
				return
			}
			require.Equal(t, pageSubject, got.Subject)
			require.NoError(t, s.Tokens.CheckVersion(pageGrant(), pageSubject, []Identity{{Key: attempted.Key, CID: pageCID}}, got.SaveVersion))
		})
	}
}
