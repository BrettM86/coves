package tests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/atdata"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSavesOAuthOwnerSpaceScopeCallback characterizes the common Coves backend
// OAuth step (one client, one /oauth/callback, shared by web and mobile) against
// the pinned github.com/bluesky-social/indigo/atproto/auth/oauth package, using a
// loopback httptest TLS server as the PAR and token peer.
//
// Provenance: the space scope is adapted from the Jetstream Spaces guide, section 3,
// with the demo wildcard replaced by owner-only authority=self&skey=self as in
// trailfeed/auth_scope_test.go. The owner DID matches the authority of the
// testdata/saves Jetstream Spaces captures.
func TestSavesOAuthOwnerSpaceScopeCallback(t *testing.T) {
	const (
		ownerDID   = "did:plc:aaaaaaaaaaaaaaaaaaaaaaaa"
		otherDID   = "did:plc:bbbbbbbbbbbbbbbbbbbbbbbb"
		spaceScope = "space:com.example.board?authority=self&skey=self&action=read"
	)
	requestedScopes := []string{"atproto", spaceScope}

	grants := map[string]struct {
		subject string
		scope   string
		access  string
	}{
		"owner full grant":         {subject: ownerDID, scope: "atproto " + spaceScope, access: "fixture-owner"},
		"owner reduced grant":      {subject: ownerDID, scope: "atproto", access: "fixture-reduced"},
		"other subject is refused": {subject: otherDID, scope: "atproto " + spaceScope, access: "fixture-other"},
	}

	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	callbackURL := srv.URL + "/oauth/callback"

	mux.HandleFunc("/oauth/par", func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, r.ParseForm())
		assert.Equal(t, "atproto "+spaceScope, r.PostForm.Get("scope"))
		assert.Equal(t, ownerDID, r.PostForm.Get("login_hint"))
		assert.Equal(t, callbackURL, r.PostForm.Get("redirect_uri"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"request_uri":"urn:ietf:params:oauth:request_uri:fixture","expires_in":60}`))
	})
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, r.ParseForm())
		grant, ok := grants[r.PostForm.Get("code")]
		assert.True(t, ok, "unknown authorization code")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  grant.access,
			"token_type":    "DPoP",
			"expires_in":    3600,
			"refresh_token": "fixture-refresh-token",
			"scope":         grant.scope,
			"sub":           grant.subject,
		})
	})

	// Jetstream Spaces 7916fc1dad44, spaces/auth_test.go,
	// TestExplicitDelegationAndExchangeUseCallerClientsAndSigners: use the
	// resumed DPoP session instead of a bearer stand-in. Model a second proof
	// for renewal and a PDS denial (not a client-side scope check).
	var issued atomic.Int32
	mux.HandleFunc("GET /xrpc/com.atproto.space.getDelegationToken", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, url.Values{"space": {"at:space/did:plc:aaaaaaaaaaaaaaaaaaaaaaaa/com.example.board/self"}}, r.URL.Query())
		assert.NotEmpty(t, r.Header.Get("DPoP"))
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") == "DPoP fixture-reduced" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"Forbidden"}`))
			return
		}
		assert.Equal(t, "DPoP fixture-owner", r.Header.Get("Authorization"))
		if issued.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"token":"delegation-token"}`))
		} else {
			_, _ = w.Write([]byte(`{"token":"renewed-token"}`))
		}
	})

	directory := identity.NewMockDirectory()
	for _, account := range []struct{ did, handle string }{{ownerDID, "owner.test"}, {otherDID, "other.test"}} {
		directory.Insert(identity.Identity{
			DID:      syntax.DID(account.did),
			Handle:   syntax.Handle(account.handle),
			Services: map[string]identity.ServiceEndpoint{"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: srv.URL}},
		})
	}

	config := oauth.NewPublicConfig(srv.URL+"/oauth/client-metadata.json", callbackURL, requestedScopes)
	store := oauth.NewMemStore()
	app := oauth.NewClientApp(&config, store)
	app.Client = srv.Client()
	app.Dir = directory

	authMeta := &oauth.AuthServerMetadata{
		Issuer:                             srv.URL,
		AuthorizationEndpoint:              srv.URL + "/oauth/authorize",
		TokenEndpoint:                      srv.URL + "/oauth/token",
		PushedAuthorizationRequestEndpoint: srv.URL + "/oauth/par",
	}
	owner := syntax.DID(ownerDID)

	tests := []struct {
		code       string
		wantErr    bool
		wantScopes []string
	}{
		{code: "owner full grant", wantScopes: []string{"atproto", spaceScope}},
		{code: "owner reduced grant", wantScopes: []string{"atproto"}},
		{code: "other subject is refused", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.code, func(t *testing.T) {
			ctx := t.Context()
			info, err := app.SendAuthRequest(ctx, authMeta, requestedScopes, ownerDID)
			require.NoError(t, err)
			info.AccountDID = &owner
			require.NoError(t, store.SaveAuthRequestInfo(ctx, *info))

			sess, err := app.ProcessCallback(ctx, url.Values{
				"state": {info.State},
				"iss":   {srv.URL},
				"code":  {tc.code},
			})
			if tc.wantErr {
				require.Error(t, err)
				require.True(t, sess == nil, "refused callback must not yield a session")
				return
			}
			require.NoError(t, err)
			require.True(t, sess != nil, "callback must yield a session")
			require.Equal(t, ownerDID, sess.AccountDID.String())
			require.Equal(t, tc.wantScopes, sess.Scopes)

			resumed, err := app.ResumeSession(ctx, owner, sess.SessionID)
			require.NoError(t, err)
			require.Equal(t, owner, resumed.Data.AccountDID)
			require.Equal(t, tc.wantScopes, resumed.Data.Scopes)
			client := resumed.APIClient()
			params := map[string]any{"space": "at:space/" + resumed.Data.AccountDID.String() + "/com.example.board/self"}
			for _, want := range []string{"delegation-token", "renewed-token"} {
				var reply struct {
					Token string `json:"token"`
				}
				err := client.Get(ctx, "com.atproto.space.getDelegationToken", params, &reply)
				if tc.code == "owner reduced grant" {
					var denied *atclient.APIError
					require.ErrorAs(t, err, &denied)
					require.Equal(t, http.StatusForbidden, denied.StatusCode)
					require.Empty(t, reply.Token)
					return
				}
				require.NoError(t, err)
				require.Equal(t, want, reply.Token)
			}
		})
	}
}

// TestSavesJetstreamSpacesCaptures decodes literal captures from Jetstream Spaces
// commit 7916fc1dad4476a09818550f9e52c7899ec26946, jetstream/scoped_protocol_test.go,
// TestSpacesClientArchiveAndCompressedLive: filtered segment rows serialized by
// subscribe.EncodeV2 before compression. 2.json is the archived row serialized as a
// frame (not segment bytes), 7.json the live scoped sync, 9.json the replacement.
func TestSavesJetstreamSpacesCaptures(t *testing.T) {
	const (
		space     = "at:space/did:plc:aaaaaaaaaaaaaaaaaaaaaaaa/com.example.board/self"
		authority = "did:plc:aaaaaaaaaaaaaaaaaaaaaaaa"
		writer    = "did:plc:author"
		recordCID = "bafyreifxwp6eb27bvdhfdnpjkm4fa6kwn4pvwxerrxk665kwaaugc4jdgm"
	)

	tests := []struct {
		file     string
		wantType string
		wantSeq  int64
		wantRkey string
		wantTime string
	}{
		{file: "2.json", wantType: "network.bsky.jetstream.subscribeEvents#commit", wantSeq: 2, wantRkey: "same-original-key", wantTime: "2024-10-27T03:33:20.000001Z"},
		{file: "7.json", wantType: "network.bsky.jetstream.subscribeEvents#sync", wantSeq: 7, wantTime: "2024-10-27T03:33:20.000006Z"},
		{file: "9.json", wantType: "network.bsky.jetstream.subscribeEvents#commit", wantSeq: 9, wantRkey: "after-live-reset", wantTime: "2024-10-27T03:33:20.000008Z"},
	}
	for _, tc := range tests {
		t.Run(tc.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", "saves", tc.file))
			require.NoError(t, err)

			message, err := atdata.UnmarshalJSON(raw)
			require.NoError(t, err)
			require.Equal(t, "message", message["$type"])
			payload, ok := message["payload"].(map[string]any)
			require.True(t, ok, "payload must be an object")

			require.Equal(t, tc.wantType, payload["$type"])
			require.Equal(t, tc.wantSeq, payload["seq"])
			require.Equal(t, space, payload["space"])
			require.Equal(t, writer, payload["did"])
			require.NotEqual(t, authority, payload["did"])
			require.Equal(t, tc.wantTime, payload["time"])

			if tc.wantRkey == "" {
				sync, ok := payload["sync"].(map[string]any)
				require.True(t, ok, "sync must be an object")
				require.Equal(t, int64(0), sync["seq"])
				require.Equal(t, writer, sync["did"])
				require.Equal(t, "3l3qo2vutsw2b", sync["rev"])
				return
			}

			require.Equal(t, "create", payload["operation"])
			require.Equal(t, "app.bsky.feed.post", payload["collection"])
			require.Equal(t, tc.wantRkey, payload["rkey"])
			require.Equal(t, "3l3qo2vutsw2b", payload["rev"])
			require.Equal(t, recordCID, payload["cid"])

			record, ok := payload["record"].(map[string]any)
			require.True(t, ok, "record must be an object")
			encoded, err := atdata.MarshalCBOR(record)
			require.NoError(t, err)
			wire, err := cid.Decode(recordCID)
			require.NoError(t, err)
			require.Equal(t, uint64(1), wire.Prefix().Version)
			require.Equal(t, uint64(cid.DagCBOR), wire.Prefix().Codec)
			computed, err := wire.Prefix().Sum(encoded)
			require.NoError(t, err)
			require.Equal(t, recordCID, computed.String())
		})
	}

	t.Run("fractional outer seq is rejected", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join("testdata", "saves", "7.json"))
		require.NoError(t, err)
		malformed := strings.Replace(string(raw), `"seq":7`, `"seq":7.5`, 1)
		require.NotEqual(t, string(raw), malformed)

		_, err = atdata.UnmarshalJSON([]byte(malformed))
		require.Error(t, err)
	})
}
