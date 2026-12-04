package communities_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/core/communities"
)

// jwtWithExpiry is an unsigned JWT whose only claim that matters is exp, which
// is all NeedsRefresh reads.
func jwtWithExpiry(t *testing.T, expiry time.Time) string {
	t.Helper()
	encode := func(v any) string {
		raw, err := json.Marshal(v)
		require.NoError(t, err)
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	return encode(map[string]string{"alg": "none", "typ": "JWT"}) + "." +
		encode(map[string]any{"exp": expiry.Unix()}) + ".signature"
}

// TestEnsureFreshToken_PersistsRotatedTokensWhenCallerCancelsAfterRefresh pins
// that a refresh which the PDS has already honoured is persisted even if the
// caller's request context is cancelled afterwards. atProto refresh tokens are
// single use: once refreshSession answers, the stored "old-refresh-token" is
// spent, so losing the rotated pair locks the community out of its account.
//
// The cancel is deterministic: the fake repository's hook fires it at the start
// of UpdateCredentials, i.e. strictly after the refresh response was read and
// strictly before the write, modelling a client that disconnected right after
// the refresh. The fake then behaves like a database driver and refuses a write
// on a done context.
func TestEnsureFreshToken_PersistsRotatedTokensWhenCallerCancelsAfterRefresh(t *testing.T) {
	const (
		communityDID          = "did:plc:tokenrefreshpersist"
		oldRefreshToken       = "old-refresh-token"
		rotatedRefreshToken   = "rotated-refresh-token"
		refreshSessionPath    = "/xrpc/com.atproto.server.refreshSession"
		expectedAuthorization = "Bearer " + oldRefreshToken
	)
	expiredAccessToken := jwtWithExpiry(t, time.Now().Add(-time.Hour))
	rotatedAccessToken := jwtWithExpiry(t, time.Now().Add(2*time.Hour))

	var refreshCalls atomic.Int64
	pds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != refreshSessionPath {
			http.Error(w, "unexpected endpoint "+r.URL.Path, http.StatusNotFound)
			return
		}
		refreshCalls.Add(1)
		if r.Header.Get("Authorization") != expectedAuthorization {
			http.Error(w, `{"error":"InvalidToken"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accessJwt":  rotatedAccessToken,
			"refreshJwt": rotatedRefreshToken,
			"did":        communityDID,
			"handle":     "c-persist.coves.example",
		})
	}))
	t.Cleanup(pds.Close)

	repo := newFakeCommunityRepo()
	seeded := repo.seed(&communities.Community{
		DID:             communityDID,
		Handle:          "c-persist.coves.example",
		Name:            "persist",
		OwnerDID:        communityDID,
		HostedByDID:     "did:web:coves.example",
		PDSURL:          pds.URL,
		PDSAccessToken:  expiredAccessToken,
		PDSRefreshToken: oldRefreshToken,
	})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	// The client disconnects once the PDS has rotated the tokens and the
	// service is about to persist them.
	repo.beforeUpdateCredentials = func(context.Context) { cancel() }

	service := communities.NewCommunityService(repo, pds.URL, "did:web:coves.example", "coves.example",
		nil, nil, nil, nil, communities.PrivateHostOptions(true)...)

	start := time.Now()
	refreshed, err := service.EnsureFreshToken(ctx, seeded)
	t.Logf("EnsureFreshToken returned after %s", time.Since(start))

	require.Equal(t, int64(1), refreshCalls.Load(), "the PDS must be asked to refresh exactly once")
	require.Error(t, ctx.Err(), "precondition: the caller context must have been cancelled after the refresh")

	stored, getErr := repo.GetByDID(context.Background(), communityDID)
	require.NoError(t, getErr)
	assert.Equal(t, rotatedAccessToken, stored.PDSAccessToken,
		"the rotated access token must be persisted despite the caller's cancellation")
	assert.Equal(t, rotatedRefreshToken, stored.PDSRefreshToken,
		"the rotated single-use refresh token must be persisted despite the caller's cancellation")

	require.NoError(t, err, "EnsureFreshToken must succeed once the rotated tokens are persisted")
	require.NotNil(t, refreshed)
	assert.Equal(t, rotatedAccessToken, refreshed.PDSAccessToken)
	assert.Equal(t, rotatedRefreshToken, refreshed.PDSRefreshToken)
}

// TestEnsureFreshToken_RetriesPersistAfterCallerCancelsDuringBackoff pins that
// the persist retry loop waits out its backoff on its own bounded context, not
// the caller's: a transient database failure on the first write followed by a
// client disconnect must still end with the rotated tokens stored by the retry.
// It also pins that the persist context carries a deadline, so a hung database
// cannot hold the refresh open forever.
func TestEnsureFreshToken_RetriesPersistAfterCallerCancelsDuringBackoff(t *testing.T) {
	const (
		communityDID        = "did:plc:tokenrefreshretry"
		oldRefreshToken     = "old-refresh-token"
		rotatedRefreshToken = "rotated-refresh-token"
		refreshSessionPath  = "/xrpc/com.atproto.server.refreshSession"
	)
	expiredAccessToken := jwtWithExpiry(t, time.Now().Add(-time.Hour))
	rotatedAccessToken := jwtWithExpiry(t, time.Now().Add(2*time.Hour))

	pds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != refreshSessionPath || r.Header.Get("Authorization") != "Bearer "+oldRefreshToken {
			http.Error(w, `{"error":"InvalidToken"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accessJwt":  rotatedAccessToken,
			"refreshJwt": rotatedRefreshToken,
			"did":        communityDID,
			"handle":     "c-retry.coves.example",
		})
	}))
	t.Cleanup(pds.Close)

	repo := newFakeCommunityRepo()
	seeded := repo.seed(&communities.Community{
		DID:             communityDID,
		Handle:          "c-retry.coves.example",
		Name:            "retry",
		OwnerDID:        communityDID,
		HostedByDID:     "did:web:coves.example",
		PDSURL:          pds.URL,
		PDSAccessToken:  expiredAccessToken,
		PDSRefreshToken: oldRefreshToken,
	})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	transientErr := errors.New("transient database failure")
	updateCalls := 0
	var deadlineSet []bool
	repo.beforeUpdateCredentials = func(persistCtx context.Context) {
		updateCalls++
		_, hasDeadline := persistCtx.Deadline()
		deadlineSet = append(deadlineSet, hasDeadline)
		switch updateCalls {
		case 1:
			// First write fails transiently, then the client disconnects
			// while the service is backing off.
			repo.err = transientErr
			cancel()
		case 2:
			repo.err = nil
		}
	}

	service := communities.NewCommunityService(repo, pds.URL, "did:web:coves.example", "coves.example",
		nil, nil, nil, nil, communities.PrivateHostOptions(true)...)

	refreshed, err := service.EnsureFreshToken(ctx, seeded)

	require.NoError(t, err, "the retry after the backoff must persist the rotated tokens")
	assert.Equal(t, 2, updateCalls, "exactly one failed write and one successful retry")
	assert.Equal(t, []bool{true, true}, deadlineSet, "every persist attempt must run under a bounded context")

	stored, getErr := repo.GetByDID(context.Background(), communityDID)
	require.NoError(t, getErr)
	assert.Equal(t, rotatedAccessToken, stored.PDSAccessToken)
	assert.Equal(t, rotatedRefreshToken, stored.PDSRefreshToken)
	require.NotNil(t, refreshed)
	assert.Equal(t, rotatedRefreshToken, refreshed.PDSRefreshToken)
}
