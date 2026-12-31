package oauth

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"Coves/internal/core/saves"
)

type unsaveCatalogue struct{ saves.Catalogue }

func (unsaveCatalogue) RecordSavesSpace(context.Context, saves.GrantWork, string) error { return nil }

func TestUnsavePausedGrant(t *testing.T) {
	for _, scenario := range []string{"partial", "verification", "lost grant"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			f := newSavesFixture(t)
			var challenges, refreshes atomic.Int32
			inner := f.server.Config.Handler
			f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/xrpc/com.atproto.space.deleteRecord", "/xrpc/com.atproto.space.getRecord":
					challenges.Add(1)
					w.Header().Set("WWW-Authenticate", `DPoP error="invalid_token"`)
					w.WriteHeader(http.StatusUnauthorized)
				case "/token":
					if challenges.Load() == 0 {
						inner.ServeHTTP(w, r)
						return
					}
					refreshes.Add(1)
					w.WriteHeader(http.StatusServiceUnavailable)
				default:
					inner.ServeHTTP(w, r)
				}
			})
			web := f.Session(savesOwnerDID, "web", true)
			grant := discoveryGrant(t, f, web, "fixture")
			h := f.Handler
			work, err := h.SavesReadGrant(ctx, web.DID, web.SessionID)
			require.NoError(t, err)
			ids := []saves.Identity{{Key: "3l2rf77f6ww22", CID: "a"}, {Key: "3l2rf77f6ww23", CID: "b"}}
			attempts := 0
			s := saves.SaveService{
				Tokens: saves.PageTokens{1},
				Provisioner: saves.Provisioner{Access: h, Discovery: func(string) *saves.Discovery {
					return &saves.Discovery{Catalogue: unsaveCatalogue{}, Lookup: func(context.Context, saves.GrantWork) (string, error) { return executeSpace, nil }}
				}},
				Observe: func(context.Context, saves.GrantWork, string, string) (saves.Group, error) {
					return saves.Group{Subject: savesSubject, Identities: ids}, nil
				},
				Indexed:    func(context.Context, saves.GrantWork, []string) (map[string][]saves.Identity, error) { return nil, nil },
				KeyHistory: func(context.Context, saves.GrantWork, []saves.Identity) (map[string]bool, error) { return nil, nil },
				Delete: func(ctx context.Context, w saves.GrantWork, session, key string) error {
					attempts++
					if scenario == "verification" {
						return saves.ErrOutcomeUnknown
					}
					if attempts == 1 {
						return nil
					}
					body := `{"space":"` + executeSpace + `","repo":"` + savesOwnerDID + `","collection":"social.coves.feed.bookmark","rkey":"` + key + `"}`
					err := h.WithSavesBookmark(ctx, w, session, executeRequest(t, "space.deleteRecord", body))
					if scenario == "lost grant" {
						require.NoError(t, f.Private.DeleteSession(ctx, web.DID, grant))
					}
					return err
				},
				CheckAbsent: func(ctx context.Context, w saves.GrantWork, session string, id saves.Identity) (bool, error) {
					path := "space.getRecord?space=" + executeSpace + "&repo=" + savesOwnerDID + "&collection=social.coves.feed.bookmark&rkey=" + id.Key
					return false, h.WithSavesBookmark(ctx, w, session, executeRequest(t, path, ""))
				},
			}
			got, err := s.Unsave(ctx, web.DID, web.SessionID, savesSubject, s.Tokens.Version(work, savesSubject, ids))
			require.Zero(t, got)
			require.Equal(t, int32(1), challenges.Load())
			require.Equal(t, int32(1), refreshes.Load())
			require.ErrorIs(t, h.CheckSavesPermission(ctx, web.DID, web.SessionID), ErrSavesReconnect)
			if scenario == "lost grant" {
				require.ErrorIs(t, err, ErrSavesReconnect)
			} else {
				require.ErrorIs(t, err, saves.ErrOutcomeUnknown)
			}
		})
	}
}

func TestUnsavePrivateDispatch(t *testing.T) {
	ctx := t.Context()
	f := newSavesFixture(t)
	resource := installDiscoveryResource(f, false)
	web := f.Session(savesOwnerDID, "web", true)
	discoveryGrant(t, f, web, "web-access")
	discoveryGrant(t, f, f.Session(savesOwnerDID, "mobile", true), "mobile-access")
	h := f.Handler
	w, err := h.SavesReadGrant(ctx, web.DID, web.SessionID)
	require.NoError(t, err)
	const path = "space.deleteRecord"
	const body = `{"space":"` + executeSpace + `","repo":"` + savesOwnerDID + `","collection":"social.coves.feed.bookmark","rkey":"3l2rf77f6ww22"}`
	require.NoError(t, h.WithSavesBookmark(ctx, w, "web", executeRequest(t, path, body)))
	for _, tc := range []struct{ session, method, input string }{
		{"mobile", path, body},
		{"web", "repo.deleteRecord", body},
		{"web", path, strings.Replace(body, executeSpace, "at:space/did:web:other.example/social.coves.feed.saves/self", 1)},
		{"web", path, strings.Replace(body, `"repo":"`+savesOwnerDID+`"`, `"repo":"did:web:other.example"`, 1)},
		{"web", path, strings.Replace(body, "feed.bookmark", "feed.vote", 1)},
		{"web", path, strings.Replace(body, "3l2rf77f6ww22", "self", 1)},
		{"web", path, executePost},
	} {
		require.Error(t, h.WithSavesBookmark(ctx, w, tc.session, executeRequest(t, tc.method, tc.input)))
	}
	require.Equal(t, []string{"DPoP web-access"}, resource.calls())
}
