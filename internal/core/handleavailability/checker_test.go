package handleavailability_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"Coves/internal/core/handleavailability"

	indigoidentity "github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	cacheHandle = "newcomer.coves.social"
	cacheDID    = "did:plc:newcomer4k"
)

// countingBaseDirectory answers handle not found until known is set, and
// counts the handle lookups that reach it.
type countingBaseDirectory struct {
	mu            sync.Mutex
	handleLookups int
	known         *indigoidentity.Identity
}

func (d *countingBaseDirectory) LookupHandle(_ context.Context, h syntax.Handle) (*indigoidentity.Identity, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.handleLookups++
	if d.known == nil || d.known.Handle != h.Normalize() {
		return nil, indigoidentity.ErrHandleNotFound
	}
	return d.known, nil
}

func (d *countingBaseDirectory) LookupDID(_ context.Context, did syntax.DID) (*indigoidentity.Identity, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.known == nil || d.known.DID != did {
		return nil, indigoidentity.ErrDIDNotFound
	}
	return d.known, nil
}

func (d *countingBaseDirectory) Lookup(ctx context.Context, atid syntax.AtIdentifier) (*indigoidentity.Identity, error) {
	if h, err := atid.AsHandle(); err == nil {
		return d.LookupHandle(ctx, h)
	}
	did, err := atid.AsDID()
	if err != nil {
		return nil, err
	}
	return d.LookupDID(ctx, did)
}

func (d *countingBaseDirectory) Purge(context.Context, syntax.AtIdentifier) error { return nil }

func (d *countingBaseDirectory) learn(ident *indigoidentity.Identity) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.known = ident
}

func (d *countingBaseDirectory) lookups() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.handleLookups
}

// B4: an availability check never reads or writes the OAuth client's handle
// cache, so it cannot leave a negative entry behind for a handle that is
// registered right after.
func TestChecker_DoesNotTouchOAuthHandleCache(t *testing.T) {
	ctx := context.Background()

	var registeredMu sync.Mutex
	registered := false
	pds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		registeredMu.Lock()
		known := registered
		registeredMu.Unlock()
		if r.URL.Path == "/xrpc/com.atproto.identity.resolveHandle" && known && r.URL.Query().Get("handle") == cacheHandle {
			_, _ = w.Write([]byte(`{"did":"` + cacheDID + `"}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"HandleNotFound","message":"Unable to resolve handle"}`))
	}))
	t.Cleanup(pds.Close)

	base := &countingBaseDirectory{}
	// Constructed as in internal/atproto/oauth/client.go.
	cacheDir := indigoidentity.NewCacheDirectory(base, 100_000, time.Hour*24, time.Minute*2, time.Minute*5)

	checker := handleavailability.NewChecker(pds.URL, "coves.social", &http.Client{Timeout: 5 * time.Second})
	result, err := checker.Check(ctx, cacheHandle)
	require.NoError(t, err)
	require.True(t, result.Available, "a handle the PDS does not know must be available, got %+v", result)
	require.Equal(t, 0, base.lookups(), "the availability check must not reach the OAuth directory")

	registeredMu.Lock()
	registered = true
	registeredMu.Unlock()
	base.learn(&indigoidentity.Identity{
		DID:         syntax.DID(cacheDID),
		Handle:      syntax.Handle(cacheHandle),
		AlsoKnownAs: []string{"at://" + cacheHandle},
	})

	ident, err := cacheDir.LookupHandle(ctx, syntax.Handle(cacheHandle))
	require.NoError(t, err, "the OAuth directory must not hold a negative entry from the availability check")
	assert.Equal(t, cacheDID, ident.DID.String())
	assert.Equal(t, 1, base.lookups(), "the lookup after registration must reach the base directory exactly once")
}

// A name a community on this instance holds is reported taken before the PDS
// is asked, matching the create call's refusal.
func TestChecker_CommunityNameIsTaken(t *testing.T) {
	var pdsCalls atomic.Int32
	pds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pdsCalls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"HandleNotFound"}`))
	}))
	t.Cleanup(pds.Close)

	var asked []string
	checker := handleavailability.NewChecker(pds.URL, "coves.social", &http.Client{Timeout: 5 * time.Second},
		handleavailability.WithCommunityNameCheck(func(_ context.Context, name string) (bool, error) {
			asked = append(asked, name)
			return name == "gardening", nil
		}))

	result, err := checker.Check(context.Background(), "Gardening.coves.social")
	require.NoError(t, err)
	assert.Equal(t, handleavailability.Result{Available: false, Reason: handleavailability.ReasonTaken}, result)
	assert.Equal(t, int32(0), pdsCalls.Load(), "a community's name needs no PDS lookup")

	result, err = checker.Check(context.Background(), "gardener.coves.social")
	require.NoError(t, err)
	assert.True(t, result.Available)
	assert.Equal(t, []string{"gardening", "gardener"}, asked)
	assert.Equal(t, int32(1), pdsCalls.Load())
}

// A failed community check is an error, never "available", and the PDS is not
// asked.
func TestChecker_CommunityNameCheckFailureIsAnError(t *testing.T) {
	var pdsCalls atomic.Int32
	pds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pdsCalls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"HandleNotFound"}`))
	}))
	t.Cleanup(pds.Close)

	dbDown := errors.New("database is down")
	checker := handleavailability.NewChecker(pds.URL, "coves.social", &http.Client{Timeout: 5 * time.Second},
		handleavailability.WithCommunityNameCheck(func(context.Context, string) (bool, error) {
			return false, dbDown
		}))

	result, err := checker.Check(context.Background(), "gardening.coves.social")
	require.ErrorIs(t, err, dbDown)
	assert.False(t, result.Available)
	assert.Equal(t, int32(0), pdsCalls.Load())
}
