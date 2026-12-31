package oauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"Coves/internal/atproto/spaces"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	indigo "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"
)

func (s *fakeSavesStore) brokerMembers(ctx context.Context, origin string, owner syntax.DID) ([]SavesGrantWork, error) {
	grants, err := s.SavesGrantChecks(ctx, origin)
	for _, g := range grants {
		if g.OwnerDID == owner {
			return []SavesGrantWork{grantWork(g)}, nil
		}
	}
	return nil, err
}

func (s *fakeSavesStore) guardReply(ctx context.Context, w SavesGrantWork, reply func(SavesAuthorization, *indigo.ClientSessionData) error) error {
	a, release, err := s.lockDispatch(ctx, w.OwnerDID, w.GrantSessionID)
	if err != nil {
		return err
	}
	defer release()
	data, err := s.GetSession(ctx, w.OwnerDID, w.GrantSessionID)
	if err != nil {
		return err
	}
	return reply(a, data)
}

func TestBrokerRefreshRetirement(t *testing.T) {
	for _, change := range []string{"valid", "slow rotation", "logout", "disconnect and reconsent", "lost", "narrowed", "socket closed"} {
		t.Run(change, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			f := newSavesFixture(t)
			defer cancel()
			key, err := atcrypto.GeneratePrivateKeyP256()
			require.NoError(t, err)
			require.NoError(t, f.Client.ClientApp.Config.SetClientSecret(key, "test-key"))
			web := f.Session(savesOwnerDID, "web", true)
			grant := discoveryGrant(t, f, web, "expired")
			refresh := refreshingResource{refreshScope: "atproto " + savesScope, refreshedWith: "rotated"}
			if change == "narrowed" {
				refresh.refreshScope = "atproto"
			}
			refresh.install(f)
			inner := f.server.Config.Handler
			held, resume := make(chan struct{}, 1), make(chan struct{})
			f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/xrpc/") {
					if r.Header.Get("Authorization") != "DPoP rotated" {
						w.Header().Set("WWW-Authenticate", `DPoP error="invalid_token"`)
						w.WriteHeader(http.StatusUnauthorized)
					} else if change == "socket closed" {
						t.Error("cancelled resource request retried")
					}
					return
				}
				if r.FormValue("grant_type") == "refresh_token" {
					// Rotate now, but hold the replacement off the wire.
					response := httptest.NewRecorder()
					inner.ServeHTTP(response, r)
					held <- struct{}{}
					select {
					case <-resume:
						w.WriteHeader(response.Code)
						_, _ = w.Write(response.Body.Bytes())
					case <-t.Context().Done():
					}
					return
				}
				inner.ServeHTTP(w, r)
			})
			const uri = "at:space/" + savesOwnerDID + "/social.coves.feed.saves/self"
			done := make(chan error, 1)
			var sent string
			go func() {
				done <- f.Handler.AuthorizeSavesSpace(ctx, uri, nil, func(ctx context.Context, host string, _ syntax.DID, send SavesResourceRequest) (string, error) {
					return "fresh", discoveryGetSpaceThrough(ctx, host, send)
				}, func(p spaces.Proof) error { sent = p.DelegationToken; return nil })
			}()
			select {
			case <-held:
			case err := <-done:
				t.Fatalf("no coordinated refresh: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			switch change {
			case "slow rotation":
				// The provider spends six seconds of a live ten-second request.
				<-time.After(6 * time.Second)
			case "socket closed":
				cancel()
			case "logout":
				require.NoError(t, f.Private.LogoutSession(ctx, web.DID, web.SessionID))
			case "lost":
				require.NoError(t, f.Private.DeleteSession(ctx, web.DID, grant))
			case "disconnect and reconsent":
				f.Private.revoke(web.DID, savesOrigin)
				discoveryGrant(t, f, f.Session(savesOwnerDID, "new", true), "new")
			}
			close(resume)
			err = <-done
			if change == "valid" || change == "slow rotation" {
				require.NoError(t, err)
				require.Equal(t, "fresh", sent)
			} else {
				require.Error(t, err)
				require.Empty(t, sent)
			}
			if change == "socket closed" || change == "slow rotation" {
				data, err := f.Private.GetSession(t.Context(), savesOwnerDID, grant)
				require.NoError(t, err)
				require.Equal(t, "saves-refreshed-refresh", data.RefreshToken)
				require.Equal(t, "rotated", data.AccessToken)
			}
		})
	}
}
