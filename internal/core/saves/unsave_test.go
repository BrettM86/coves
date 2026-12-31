package saves

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type unsaveState struct {
	*SaveService
	source          *pageSource
	indexed, remote []Identity
	deleted         []string
	issue           GrantWork
}

func unsaveFixture(t *testing.T, subject string, ids ...Identity) *unsaveState {
	t.Helper()
	s, source := executeFixture(t)
	source.member = true
	source.progress.Backfilled, source.progress.Applied = true, true
	f := &unsaveState{SaveService: s, source: source, indexed: slices.Clone(ids), remote: slices.Clone(ids)}
	s.Provisioner.Visible = func(context.Context, string, string) (bool, error) {
		t.Fatal("Unsave consulted target visibility")
		return false, nil
	}
	s.Indexed = func(_ context.Context, w GrantWork, subjects []string) (map[string][]Identity, error) {
		require.Equal(t, pageGrant(), w)
		require.Equal(t, []string{subject}, subjects)
		return map[string][]Identity{subject: f.indexed}, nil
	}
	s.Observe = func(ctx context.Context, w GrantWork, session, target string) (Group, error) {
		require.Equal(t, pageGrant(), w)
		require.Equal(t, "web", session)
		require.Equal(t, subject, target)
		_, bounded := ctx.Deadline()
		require.True(t, bounded)
		if len(f.remote) == 0 {
			return Group{}, nil
		}
		return Group{Subject: subject, Identities: slices.Clone(f.remote), SavedAt: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}, nil
	}
	s.Delete = func(ctx context.Context, w GrantWork, session, key string) error {
		require.Equal(t, pageGrant(), w)
		require.Equal(t, "web", session)
		_, bounded := ctx.Deadline()
		require.True(t, bounded)
		require.NotContains(t, f.deleted, key, "replayed removal")
		f.deleted = append(f.deleted, key)
		f.remote = slices.DeleteFunc(f.remote, func(id Identity) bool { return id.Key == key })
		return nil
	}
	s.SyncIssue = func(_ context.Context, w GrantWork) { f.issue = w }
	return f
}

func TestUnsaveBeforeDispatch(t *testing.T) {
	a := Identity{Key: pageKey, CID: pageCID}
	b := Identity{Key: "3l2rf77f6ww23", CID: pageCID}
	for _, scenario := range []string{"plain session", "foreign instance", "prior generation", "prior incarnation", "wrong subject", "forged", "arbitrary key", "indexed extra", "remote extra", "replacement", "retired key", "incomplete scan", "grant replaced", "index outage", "history outage"} {
		t.Run(scenario, func(t *testing.T) {
			f := unsaveFixture(t, pageSubject, a)
			w := pageGrant()
			session, subject := "web", pageSubject
			want := ErrStaleVersion
			switch scenario {
			case "plain session":
				session, want = "plain", errDeniedPage
			case "foreign instance":
				w.Origin = "https://b.example"
			case "prior generation":
				w.Generation--
			case "prior incarnation":
				w.Incarnation = "prior"
			case "wrong subject":
				subject = provisionComment
			case "indexed extra":
				f.indexed = append(f.indexed, b)
			case "remote extra":
				f.remote = append(f.remote, b)
			case "replacement":
				f.remote[0].CID = "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"
			case "retired key":
				f.indexed = nil
				f.KeyHistory = func(context.Context, GrantWork, []Identity) (map[string]bool, error) { return nil, ErrBookmarkConflict }
			case "incomplete scan":
				want = ErrScopeRetry
				f.Observe = func(context.Context, GrantWork, string, string) (Group, error) { return Group{}, ErrScopeRetry }
			case "index outage":
				want = ErrScopeRetry
				f.Indexed = func(context.Context, GrantWork, []string) (map[string][]Identity, error) {
					return nil, context.DeadlineExceeded
				}
			case "history outage":
				want = ErrScopeRetry
				f.KeyHistory = func(context.Context, GrantWork, []Identity) (map[string]bool, error) {
					return nil, context.DeadlineExceeded
				}
			case "grant replaced":
				want = ErrGrantReplaced
				indexed := f.Indexed
				f.Indexed = func(ctx context.Context, work GrantWork, subjects []string) (map[string][]Identity, error) {
					f.source.current.GrantSessionID = "new"
					return indexed(ctx, work, subjects)
				}
			}
			version := f.Tokens.Version(w, subject, []Identity{a})
			if scenario == "forged" {
				version += "x"
			}
			if scenario == "arbitrary key" {
				version = b.Key
			}
			got, err := f.Unsave(t.Context(), pageGrant().OwnerDID, session, pageSubject, version)
			require.ErrorIs(t, err, want)
			require.Zero(t, got)
			require.Empty(t, f.deleted)
			if scenario == "replacement" || scenario == "retired key" {
				require.Equal(t, pageGrant(), f.issue)
			}
		})
	}
}

func TestUnsaveFilteredIndexedKey(t *testing.T) {
	a := Identity{Key: pageKey, CID: pageCID}
	f := unsaveFixture(t, pageSubject, a)
	f.Observe = func(context.Context, GrantWork, string, string) (Group, error) {
		return Group{ObservedCIDs: map[string]string{a.Key: a.CID}, RejectedRecords: 1}, nil
	}
	version := f.Tokens.Version(pageGrant(), pageSubject, f.indexed)
	got, err := f.Unsave(t.Context(), pageGrant().OwnerDID, "web", pageSubject, version)
	require.ErrorIs(t, err, ErrScopeRetry)
	require.Zero(t, got)
	require.Empty(t, f.deleted)
}

func TestUnsaveRejectedHistory(t *testing.T) {
	a := Identity{Key: pageKey, CID: pageCID}
	r := Identity{Key: "3l2rf77f6ww23", CID: pageCID}
	f := unsaveFixture(t, pageSubject, a)
	f.remote = append(f.remote, r)
	f.KeyHistory = func(_ context.Context, _ GrantWork, ids []Identity) (map[string]bool, error) {
		require.ElementsMatch(t, []Identity{a, r}, ids)
		return map[string]bool{r.Key: true}, nil
	}
	version := f.Tokens.Version(pageGrant(), pageSubject, []Identity{a})
	got, err := f.Unsave(t.Context(), pageGrant().OwnerDID, "web", pageSubject, version)
	require.NoError(t, err)
	require.Equal(t, PageItem{Subject: pageSubject, SaveVersion: version}, got)
	require.Equal(t, []string{a.Key}, f.deleted)
	require.Equal(t, []Identity{r}, f.remote)
	require.Equal(t, pageGrant(), f.issue)
}

func TestUnsaveKnownSet(t *testing.T) {
	a := Identity{Key: pageKey, CID: pageCID}
	b := Identity{Key: "3l2rf77f6ww23", CID: pageCID}
	for _, tc := range []struct {
		name, subject string
		ids           []Identity
	}{
		{"inaccessible duplicates", pageSubject, []Identity{a, b}},
		{"legacy", "at://did:web:posts.example/social.coves.community.post/one", []Identity{a}},
		{"already absent", provisionComment, []Identity{a}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := unsaveFixture(t, tc.subject, tc.ids...)
			if tc.name == "already absent" {
				f.remote = nil
			}
			version := f.Tokens.Version(pageGrant(), tc.subject, tc.ids)
			got, err := f.Unsave(t.Context(), pageGrant().OwnerDID, "web", tc.subject, version)
			require.NoError(t, err)
			require.Equal(t, PageItem{Subject: tc.subject, SaveVersion: version}, got)
			require.Empty(t, f.remote)
			require.Equal(t, tc.ids, f.indexed)
			for _, key := range f.deleted {
				require.True(t, slices.ContainsFunc(tc.ids, func(id Identity) bool { return id.Key == key }))
			}
		})
	}
}

func TestUnsaveImmediate(t *testing.T) {
	f := unsaveFixture(t, pageSubject)
	f.Provisioner.Visible = func(context.Context, string, string) (bool, error) { return true, nil }
	f.Create = func(_ context.Context, _ GrantWork, _ string, b Bookmark) (string, error) {
		f.remote = []Identity{{Key: b.Key, CID: pageCID}}
		return pageCID, nil
	}
	saved, err := f.Save(t.Context(), pageGrant().OwnerDID, "web", pageSubject)
	require.NoError(t, err)
	require.Len(t, f.remote, 1)
	key := f.remote[0].Key
	got, err := f.Unsave(t.Context(), pageGrant().OwnerDID, "web", pageSubject, saved.SaveVersion)
	require.NoError(t, err)
	require.Equal(t, PageItem{Subject: pageSubject, SaveVersion: saved.SaveVersion}, got)
	require.Equal(t, []string{key}, f.deleted)
	require.Empty(t, f.indexed)
}

func TestUnsaveLostAcknowledgment(t *testing.T) {
	a := Identity{Key: pageKey, CID: pageCID}
	b := Identity{Key: "3l2rf77f6ww23", CID: pageCID}
	f := unsaveFixture(t, pageSubject, a)
	version := f.Tokens.Version(pageGrant(), pageSubject, []Identity{a})
	remove := f.Delete
	f.Delete = func(ctx context.Context, w GrantWork, session, key string) error {
		require.Equal(t, pageKey, key)
		require.NoError(t, remove(ctx, w, session, key))
		f.remote = []Identity{b}
		return ErrOutcomeUnknown
	}
	verified := false
	f.CheckAbsent = func(ctx context.Context, w GrantWork, session string, id Identity) (bool, error) {
		_, bounded := ctx.Deadline()
		require.True(t, bounded)
		require.Equal(t, pageGrant(), w)
		require.Equal(t, "web", session)
		require.Equal(t, a, id)
		verified = true
		return true, nil
	}
	unsave := func(v string) (PageItem, error) {
		return f.Unsave(t.Context(), pageGrant().OwnerDID, "web", pageSubject, v)
	}
	got, err := unsave(version)
	require.NoError(t, err)
	require.Equal(t, PageItem{Subject: pageSubject, SaveVersion: version}, got)
	require.True(t, verified)
	require.Equal(t, []Identity{b}, f.remote)
	require.Equal(t, []Identity{a}, f.indexed)
	f.indexed = []Identity{b} // private stream caught up
	_, err = unsave(version)
	require.ErrorIs(t, err, ErrStaleVersion)
	require.Equal(t, []string{pageKey}, f.deleted)
	f.Delete = remove
	fresh := f.Tokens.Version(pageGrant(), pageSubject, []Identity{b})
	got, err = unsave(fresh)
	require.NoError(t, err)
	require.Equal(t, PageItem{Subject: pageSubject, SaveVersion: fresh}, got)
	require.Empty(t, f.remote)
}

func TestUnsaveUncertainty(t *testing.T) {
	for _, scenario := range []string{"first 429", "second 429", "still present", "failed check", "replaced during check", "grant read outage", "outage after acknowledgment", "outage after second 429", "outage after check", "grant replaced during delete"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ids := []Identity{{Key: pageKey, CID: pageCID}}
				if scenario == "second 429" || scenario == "outage after second 429" {
					ids = append(ids, Identity{Key: "3l2rf77f6ww23", CID: pageCID})
				}
				f := unsaveFixture(t, pageSubject, ids...)
				version := f.Tokens.Version(pageGrant(), pageSubject, ids)
				attempted := map[string]bool{}
				remove := f.Delete
				f.Delete = func(ctx context.Context, w GrantWork, session, key string) error {
					require.False(t, attempted[key], "replayed delete")
					attempted[key] = true
					switch scenario {
					case "second 429", "outage after second 429":
						if len(attempted) == 1 {
							return remove(ctx, w, session, key)
						}
						if scenario == "outage after second 429" {
							f.source.grantErr = ErrScopeRetry
						}
						return ErrScopeRetry
					case "outage after acknowledgment":
						f.source.grantErr = ErrScopeRetry
						return remove(ctx, w, session, key)
					case "grant replaced during delete":
						f.source.current.GrantSessionID = "new"
					case "first 429":
						return ErrScopeRetry
					case "grant read outage":
						f.source.grantErr = ErrScopeRetry
					}
					return ErrOutcomeUnknown
				}
				checked := false
				f.CheckAbsent = func(ctx context.Context, _ GrantWork, _ string, id Identity) (bool, error) {
					require.True(t, attempted[id.Key])
					_, bounded := ctx.Deadline()
					require.True(t, bounded)
					require.NoError(t, ctx.Err())
					checked = true
					switch scenario {
					case "outage after check":
						f.source.grantErr = ErrScopeRetry
					case "failed check":
						return false, ErrScopeRetry
					case "replaced during check":
						return false, ErrBookmarkConflict
					}
					return false, nil
				}
				got, err := f.Unsave(t.Context(), pageGrant().OwnerDID, "web", pageSubject, version)
				want := ErrOutcomeUnknown
				switch scenario {
				case "first 429":
					want = ErrScopeRetry
				case "grant replaced during delete":
					want = ErrGrantReplaced
				}
				require.ErrorIs(t, err, want)
				require.Zero(t, got)
				require.Len(t, attempted, len(ids))
				if scenario == "still present" || scenario == "failed check" || scenario == "replaced during check" || scenario == "outage after check" {
					require.True(t, checked)
				}
				if scenario == "replaced during check" {
					require.Equal(t, pageGrant(), f.issue)
				}
			})
		})
	}
}
