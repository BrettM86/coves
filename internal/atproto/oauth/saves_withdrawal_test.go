package oauth

import (
	"net/http"
	"strings"
	"testing"

	indigooauth "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withdrawalTokenEndpoint answers token requests with status and body
// instead of the fixture's tokens while set.
func withdrawalTokenEndpoint(f *savesFixture) (set func(status int, body string)) {
	var status int
	var body string
	inner := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		answer, text := status, body
		f.mu.Unlock()
		if r.URL.Path == "/token" && answer != 0 {
			f.mu.Lock()
			f.tokenRequests++
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(answer)
			_, _ = w.Write([]byte(text))
			return
		}
		inner.ServeHTTP(w, r)
	})
	return func(s int, b string) {
		f.mu.Lock()
		status, body = s, b
		f.mu.Unlock()
	}
}

// After a restart, a retained grant authorizes nothing until the provider
// revalidates it, and permission checks, as on feed requests, never call the
// provider. A failed revalidation keeps access denied: an outage until a later
// revalidation succeeds, a rejection until the owner reconnects.
func TestWithdrawalRestartDeniesRetainedGrantsUntilRevalidated(t *testing.T) {
	cases := []struct {
		name             string
		status           int
		body             string
		recoveredAccess  bool
		recoveredRetries int
	}{
		{"provider confirms the grant", 0, "", true, 0},
		{"provider unavailable, then confirms", http.StatusServiceUnavailable, `{"error":"temporarily_unavailable"}`, true, 1},
		{"provider rejects the refresh", http.StatusBadRequest, `{"error":"invalid_grant"}`, false, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSavesFixture(t)
			answer := withdrawalTokenEndpoint(f)
			caller := f.Session(savesOwnerDID, "web", true)
			grantFor(t, f, caller)
			ctx := t.Context()
			require.NoError(t, f.Handler.CheckSavesPermission(ctx, caller.DID, caller.SessionID))

			_, restarted := f.newHandler()
			before := f.TokenRequests()
			assert.ErrorIs(t, restarted.CheckSavesPermission(ctx, caller.DID, caller.SessionID), ErrSavesNotAuthorized,
				"a retained grant authorizes nothing before revalidation")
			assert.Equal(t, before, f.TokenRequests(), "a permission check makes no provider call")

			answer(tc.status, tc.body)
			_ = restarted.RevalidateSavesGrants(ctx)
			assert.Greater(t, f.TokenRequests(), before, "revalidation asks the provider")
			if tc.status != 0 {
				assert.ErrorIs(t, restarted.CheckSavesPermission(ctx, caller.DID, caller.SessionID), ErrSavesNotAuthorized,
					"a failed revalidation keeps access denied")
				answer(0, "")
				for range tc.recoveredRetries {
					_ = restarted.RevalidateSavesGrants(ctx)
				}
			}

			checked := f.TokenRequests()
			permission := restarted.CheckSavesPermission(ctx, caller.DID, caller.SessionID)
			assert.Equal(t, checked, f.TokenRequests(), "a permission check makes no provider call")
			if tc.recoveredAccess {
				assert.NoError(t, permission, "a revalidated grant authorizes its own session again")
			} else {
				assert.ErrorIs(t, permission, ErrSavesNotAuthorized, "a rejected grant needs a fresh reconnect")
			}
		})
	}
}

// A clean restore keeps no consent. Credentials that survived it, even ones
// the provider would still honor, never reconstruct consent: revalidation
// uses no token, creates no authorization, removes the orphaned grant and
// leaves the owner without access.
func TestWithdrawalCleanRestoreNeverReconstructsConsentFromTokens(t *testing.T) {
	f := newSavesFixture(t)
	caller := f.Session(savesOwnerDID, "web", true)
	ctx := t.Context()
	owner := syntax.DID(savesOwnerDID)
	survivor := indigooauth.ClientSessionData{
		AccountDID: owner, SessionID: "restored-grant", HostURL: "https://example.com", AuthServerURL: "https://example.com",
		AuthServerTokenEndpoint: "https://example.com/token", Scopes: strings.Fields("atproto " + savesNormalizedScope),
		AccessToken: "still-valid-access", RefreshToken: "still-valid-refresh",
	}
	f.Private.mu.Lock()
	f.Private.sessions[owner.String()+"|"+survivor.SessionID] = true
	f.Private.mu.Unlock()
	require.NoError(t, f.Private.ClientAuthStore.SaveSession(ctx, survivor))

	_, restored := f.newHandler()
	_ = restored.RevalidateSavesGrants(ctx)
	assert.Zero(t, f.TokenRequests(), "a token without consent is never used")
	assert.ErrorIs(t, restored.CheckSavesPermission(ctx, caller.DID, caller.SessionID), ErrSavesNotAuthorized)
	records, err := f.Private.ListSavesAuthorizations(ctx, owner)
	require.NoError(t, err)
	assert.Empty(t, records, "no authorization is reconstructed")
	assert.Empty(t, f.Private.liveSessions(), "a grant without consent is removed")
}
