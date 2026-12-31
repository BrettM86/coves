//go:build integration

package oauth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"Coves/internal/core/saves"
	"Coves/tests/testkit"
)

func TestExecuteLedger(t *testing.T) {
	f := newStreamFixture(t)
	f.process(t, f.owner, streamFrame(f.owner, 1, streamKey), "")
	f.process(t, f.peer, streamFrame(f.peer, 2, streamOther), "")
	h := f.in.Handler
	for _, scenario := range []string{"indexed repeat", "foreign key", "different subject", "retired"} {
		t.Run(scenario, func(t *testing.T) {
			id := saves.Identity{Key: streamKey, CID: "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"}
			if scenario == "retired" {
				deleted := streamFrame(f.owner, 3, streamKey)
				deleted.Operation, deleted.Record, deleted.CID = "delete", nil, ""
				f.process(t, f.owner, deleted, "")
				id.CID = streamCID
			}
			if scenario == "foreign key" {
				id.Key = streamOther
			}
			subject := savesSubject
			observed := []saves.Identity{{Key: "3l2rf77f6ww24", CID: streamCID}, id}
			var indexed map[string][]saves.Identity
			if scenario == "indexed repeat" {
				subject = streamSubject
				observed = []saves.Identity{{Key: streamKey, CID: streamCID}}
				indexed = map[string][]saves.Identity{subject: observed}
			}
			var issue bool
			s := saves.SaveService{
				KeyHistory:  h.SavesKeyHistory,
				Provisioner: saves.Provisioner{Access: h, Visible: func(context.Context, string, string) (bool, error) { return true, nil }, Discovery: knownSpaceDiscovery(h)},
				Tokens:      saves.PageTokens{7},
				Observe: func(context.Context, saves.GrantWork, string, string) (saves.Group, error) {
					return saves.Group{Subject: subject, Identities: observed}, nil
				},
				Indexed: func(context.Context, saves.GrantWork, []string) (map[string][]saves.Identity, error) {
					return indexed, nil
				},
				SyncIssue: func(context.Context, saves.GrantWork) { issue = true },
			}
			got, err := s.Save(t.Context(), f.web.DID, f.web.SessionID, subject)
			if scenario == "indexed repeat" {
				require.NoError(t, err)
				require.Equal(t, s.Tokens.Version(f.owner, subject, observed), got.SaveVersion)
				require.False(t, issue)
				return
			}
			if scenario == "foreign key" {
				require.NoError(t, err)
				require.NotEmpty(t, got.SaveVersion)
				return
			}
			require.ErrorIs(t, err, saves.ErrScopeRetry)
			require.True(t, issue)
			require.Zero(t, got)
		})
	}
}

func TestExecuteFutureRejectionDoesNotAgeIntoSave(t *testing.T) {
	f := newStreamFixture(t)
	a := streamFrame(f.owner, 1, streamKey)
	a.TimeUS -= (72 * time.Hour).Microseconds()
	f.process(t, f.owner, a, "future_time")
	b := streamFrame(f.owner, 2, streamOther)
	b.Record["createdAt"] = "2024-04-03T01:02:03Z"
	b.CID = "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua"
	f.process(t, f.owner, b, "")
	first, ok := saves.BookmarkDate(a.Key, a.Record)
	require.True(t, ok)
	second, ok := saves.BookmarkDate(b.Key, b.Record)
	require.True(t, ok)
	h := f.in.Handler
	ids := []saves.Identity{{Key: a.Key, CID: a.CID}, {Key: b.Key, CID: b.CID}}
	var issue bool
	s := saves.SaveService{
		KeyHistory:  h.SavesKeyHistory,
		Provisioner: saves.Provisioner{Access: h, Visible: func(context.Context, string, string) (bool, error) { return true, nil }, Discovery: knownSpaceDiscovery(h)},
		Tokens:      saves.PageTokens{7},
		Observe: func(context.Context, saves.GrantWork, string, string) (saves.Group, error) {
			return saves.Group{Subject: streamSubject, SavedAt: first, Identities: ids, ObservedDates: map[string]time.Time{a.Key: first, b.Key: second}}, nil
		},
		SyncIssue: func(context.Context, saves.GrantWork) { issue = true },
	}
	got, err := s.Save(t.Context(), f.web.DID, f.web.SessionID, streamSubject)
	require.NoError(t, err)
	require.True(t, issue)
	require.Equal(t, second, got.SavedAt)
	require.Equal(t, s.Tokens.Version(f.owner, streamSubject, ids[1:]), got.SaveVersion)
}

func TestExecuteEnrollmentFences(t *testing.T) {
	for _, action := range []string{"logout after observation", "replacement after dispatch", "restart", "pilot off", "pilot cutoff after dispatch"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			db := testkit.DB(t)
			f := newSavesFixture(t)
			installSavesCycleProvider(t, f)
			in := newSavesCycleInstance(t, f, db)
			web := in.session(t, savesOwnerDID, "web")
			in.grant(t, web)
			if action == "restart" {
				in = newSavesCycleInstance(t, f, db)
			}
			h := in.Handler
			observed, dispatched := false, false
			service := saves.SaveService{
				Provisioner: saves.Provisioner{
					Access:    h,
					Visible:   func(context.Context, string, string) (bool, error) { return true, nil },
					Discovery: knownSpaceDiscovery(h),
				},
				Tokens: saves.PageTokens{7},
				Observe: func(context.Context, saves.GrantWork, string, string) (saves.Group, error) {
					observed = true
					if action == "logout after observation" {
						require.Equal(t, http.StatusOK, in.post(web, (*OAuthHandler).HandleLogout, "/oauth/logout", nil).Code)
					}
					return saves.Group{}, nil
				},
				Create: func(context.Context, saves.GrantWork, string, saves.Bookmark) (string, error) {
					require.False(t, dispatched)
					dispatched = true
					if action == "pilot cutoff after dispatch" {
						setPilot(t, h, "off")
						return "", saves.ErrOutcomeUnknown
					}
					require.Equal(t, "replacement after dispatch", action, "stale write")
					require.NoError(t, withdrawalConfirm(t.Context(), in))
					in.grant(t, web)
					return "bafyreigbtj4x7ip5legnfznufuopl4sg4knzc2cof6duas4b3q2fy6swua", nil
				},
				Indexed:   func(context.Context, saves.GrantWork, []string) (map[string][]saves.Identity, error) { return nil, nil },
				SyncIssue: func(context.Context, saves.GrantWork) {},
			}
			if action == "pilot off" {
				setPilot(t, h, "off")
			}
			got, err := service.Save(ctx, web.DID, web.SessionID, savesSubject)
			switch action {
			case "pilot off":
				require.ErrorIs(t, err, ErrSavesPilotOff)
			case "pilot cutoff after dispatch":
				require.ErrorIs(t, err, saves.ErrOutcomeUnknown)
			case "restart":
				require.NoError(t, h.CheckDueSavesGrants(ctx))
				_, grantErr := h.SavesReadGrant(ctx, web.DID, web.SessionID)
				require.NoError(t, grantErr)
				require.False(t, observed || dispatched, "revalidation must not resume the action")
			}
			require.Error(t, err)
			require.Zero(t, got)
			require.Equal(t, action != "restart" && action != "pilot off", observed)
			require.Equal(t, action == "replacement after dispatch" || action == "pilot cutoff after dispatch", dispatched)
		})
	}
}
