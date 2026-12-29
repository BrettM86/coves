//go:build integration

package jetstream

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"Coves/internal/core/users"
	"Coves/tests/fixtures"

	cbor "github.com/ipfs/go-ipld-cbor"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func plainProfile(t *testing.T, rev, name string) *JetstreamEvent {
	t.Helper()
	event := orderedEvent(t, rev, name)
	event.Commit.Record = map[string]any{"$type": CovesProfileCollection, "displayName": name}
	setProfileCID(t, event)
	return event
}

// Hold only the first answer. An inline retry and a consumer redrive both see
// the post-barrier PDS state. Acknowledging the event never triggers a replay.
func (s orderedProfiles) holdAnswer(t *testing.T, event, answer *JetstreamEvent, next *http.Client) func() {
	t.Helper()
	return s.holdAnswerWithLookup(t, event, answer, next, nil)
}

func (s orderedProfiles) holdAnswerWithLookup(t *testing.T, event, answer *JetstreamEvent, next *http.Client, fresh *profileLookup) func() {
	t.Helper()
	finish := pausedProfile(t, func(pause func(context.Context)) error {
		first := currentProfile(answer, pause)
		client := &http.Client{Transport: didVerificationTransport(func(req *http.Request) (*http.Response, error) {
			transport := first.Transport
			first = next
			return transport.RoundTrip(req)
		})}
		return s.feed(fresh, users.WithProfileBackfill(client)).HandleEvent(s.ctx, event)
	})
	return func() {
		t.Helper()
		if err := finish(); err != nil {
			require.ErrorIs(t, err, ErrUnresolvedReference)
			require.NoError(t, s.feed(fresh, users.WithProfileBackfill(next)).HandleEvent(s.ctx, event))
		}
	}
}

func TestOrderedProfileAbsentGuard(t *testing.T) {
	s := orderedStore(t)
	s.seed(t, users.IndexSourceAccount)
	rev := increasingTIDs(t, 3)
	s.initialize(t, plainProfile(t, rev[2], "A"))
	// A later, as yet undelivered delete caused the absence, not delete 12.
	absent := s.feed(nil, users.WithProfileBackfill(currentProfile(nil, nil)))
	require.NoError(t, absent.HandleEvent(s.ctx, orderedEvent(t, rev[0], "")))
	s.empty(t)
	s.bound(t, rev[0])
	require.NoError(t, absent.HandleEvent(s.ctx, plainProfile(t, rev[1], "obsolete")))
	s.empty(t)
	s.bound(t, rev[0])
}

func TestOrderedProfileReturnOverlap(t *testing.T) {
	for _, first := range []string{"A", "B"} {
		t.Run(first+" commits first", func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 3)
			a10 := plainProfile(t, rev[0], "A")
			b12 := plainProfile(t, rev[1], "B")
			a18 := plainProfile(t, rev[2], "A")
			require.Equal(t, a10.Commit.CID, a18.Commit.CID)
			require.NoError(t, s.feed(nil).HandleEvent(s.ctx, a10))
			require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
			s.login(t)
			s.bound(t, rev[0])
			// Both requests start with no application in the new lifetime.
			var reconfirmed bool
			current := currentProfile(a18, func(context.Context) { reconfirmed = true })
			finishB := s.holdAnswer(t, b12, b12, current)
			finishA := s.holdAnswer(t, a10, a18, currentProfile(a18, nil))
			wantBound := rev[0]
			if first == "A" {
				finishA()
				require.Equal(t, "A", s.row(t).DisplayName)
				finishB()
				assert.True(t, reconfirmed, "B12 remains eligible but its old confirmation is stale")
			} else {
				// No local progress intervened before B. Once accepted, 10
				// cannot supersede 12; A18 itself has not been delivered.
				finishB()
				require.Equal(t, "B", s.row(t).DisplayName)
				finishA()
				wantBound = rev[1]
			}
			assert.Equal(t, first, s.row(t).DisplayName)
			s.bound(t, wantBound)
		})
	}
}

func TestOrderedProfileRestorationDelete(t *testing.T) {
	for _, when := range []string{"during restoration", "after restoration"} {
		t.Run(when, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 3)
			a10 := plainProfile(t, rev[0], "A")
			a18 := plainProfile(t, rev[2], "A")
			require.Equal(t, a10.Commit.CID, a18.Commit.CID)
			require.NoError(t, s.feed(nil).HandleEvent(s.ctx, a10))
			require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
			s.login(t)
			s.bound(t, rev[0])
			finish := s.holdAnswer(t, a10, a18, currentProfile(a18, nil))
			if when == "after restoration" {
				finish()
				require.Equal(t, "A", s.row(t).DisplayName)
				s.bound(t, rev[0])
			}
			var fetched bool
			client := currentProfile(a18, func(context.Context) { fetched = true })
			require.NoError(t, s.feed(nil, users.WithProfileBackfill(client)).HandleEvent(s.ctx, orderedEvent(t, rev[1], "")))
			assert.True(t, fetched, "delete 12 cannot date the current profile")
			s.bound(t, rev[1])
			if when == "during restoration" {
				// Delete 12 wins. Neither the delete nor the obsolete A10
				// may project A18. A new conditional read can restore it.
				finish()
				s.empty(t)
				s.initialize(t, a18)
			} else {
				assert.Equal(t, "A", s.row(t).DisplayName)
			}
			s.bound(t, rev[1])
		})
	}
}

func TestOrderedProfileDeleteRecordIdentity(t *testing.T) {
	for _, scenario := range []string{"other DID", "missing CID", "invalid CID", "SHA-512", "truncated SHA-256"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 2)
			a := plainProfile(t, rev[0], "A")
			s.initialize(t, a)
			answer := map[string]any{"uri": orderedURI, "cid": a.Commit.CID, "value": a.Commit.Record}
			switch scenario {
			case "other DID":
				answer["uri"] = "at://" + fixtures.DID("other") + "/" + CovesProfileCollection + "/self"
			case "missing CID":
				delete(answer, "cid")
			case "invalid CID":
				answer["cid"] = "not-a-cid"
			case "SHA-512", "truncated SHA-256":
				// Vary only the algorithm or only the digest length.
				hash, length := uint64(multihash.SHA2_256), 16
				if scenario == "SHA-512" {
					hash, length = multihash.SHA2_512, 32
				}
				node, err := cbor.WrapObject(a.Commit.Record, hash, length)
				require.NoError(t, err)
				answer["cid"] = node.Cid().String()
			}
			body, err := json.Marshal(answer)
			require.NoError(t, err)
			client := &http.Client{Transport: didVerificationTransport(func(*http.Request) (*http.Response, error) {
				return didVerificationResponse(http.StatusOK, string(body)), nil
			})}
			del := orderedEvent(t, rev[1], "")
			assert.ErrorIs(t, s.feed(nil, users.WithProfileBackfill(client)).HandleEvent(s.ctx, del), ErrUnresolvedReference)
			s.bound(t, "")
			var live bool
			require.NoError(t, s.db.QueryRowContext(s.ctx, `SELECT EXISTS(SELECT FROM profile_progress WHERE did=$1 AND live_after_delete)`, debouncedUserDID).Scan(&live))
			assert.False(t, live)
			require.Equal(t, "A", s.row(t).DisplayName)
			require.NoError(t, s.feed(nil, users.WithProfileBackfill(currentProfile(nil, nil))).HandleEvent(s.ctx, del))
			s.empty(t)
			s.bound(t, rev[1])
		})
	}
}

func TestOrderedProfileLiveAfterDelete(t *testing.T) {
	for _, scenario := range []string{"present", "present then replacement", "absent then replacement"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 3)
			current := plainProfile(t, rev[1], "A")
			deleteRev := rev[0]
			if scenario == "absent then replacement" {
				current = plainProfile(t, rev[0], "A")
				deleteRev = rev[1]
			}
			s.initialize(t, current)
			if scenario == "absent then replacement" {
				current = nil
			}
			require.NoError(t, s.feed(nil, users.WithProfileBackfill(currentProfile(current, nil))).HandleEvent(s.ctx, orderedEvent(t, deleteRev, "")))
			if current == nil {
				s.empty(t)
			} else {
				require.Equal(t, "A", s.row(t).DisplayName)
			}
			s.bound(t, deleteRev)
			if scenario != "present" {
				current = plainProfile(t, rev[2], "B")
				require.NoError(t, s.feed(nil, users.WithProfileBackfill(currentProfile(current, nil))).HandleEvent(s.ctx, current))
				require.Equal(t, "B", s.row(t).DisplayName)
				s.bound(t, deleteRev)
			}
			require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
			s.login(t)
			s.bound(t, deleteRev)
			s.initialize(t, current)
			s.bound(t, deleteRev)
		})
	}
}

func TestOrderedProfileDeleteLifetime(t *testing.T) {
	for _, state := range []string{"erased", "reinstated"} {
		t.Run(state, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 3)
			s.initialize(t, plainProfile(t, rev[0], "A"))
			b := plainProfile(t, rev[2], "B")
			var fetched bool
			client := currentProfile(b, func(context.Context) { fetched = true })
			finish := s.holdAnswer(t, orderedEvent(t, rev[1], ""), nil, client)
			require.NoError(t, s.repo.Delete(s.ctx, debouncedUserDID))
			if state == "reinstated" {
				s.login(t)
				s.initialize(t, b)
			}
			finish()
			s.bound(t, rev[1])
			if state == "erased" {
				assert.False(t, fetched, "no PDS lookup for an erased account")
				_, err := s.repo.GetByDID(s.ctx, debouncedUserDID)
				require.ErrorIs(t, err, users.ErrUserNotFound)
				s.login(t)
				s.bound(t, rev[1])
			} else {
				assert.True(t, fetched, "recheck the guarded profile after return")
				assert.Equal(t, "B", s.row(t).DisplayName, "old absence must not clear the new lifetime")
			}
		})
	}
}

func TestOrderedProfileDocumentMove(t *testing.T) {
	for _, scenario := range []string{"stale update", "delete absent only at old PDS", "delete absent only at new PDS"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 2)
			live := plainProfile(t, rev[1], "current")
			s.initialize(t, live)
			fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
			fresh.document.PDSURL = untrustedPDS
			fresh.identities[debouncedUserDID].PDSURL = untrustedPDS
			event := orderedEvent(t, rev[0], "")
			var oldAnswer *JetstreamEvent
			newAnswer := live
			wantBound := rev[0]
			switch scenario {
			case "stale update":
				event = plainProfile(t, rev[0], "obsolete")
				oldAnswer = event
				wantBound = ""
			case "delete absent only at new PDS":
				oldAnswer, newAnswer = live, nil
			}
			client := &http.Client{Transport: didVerificationTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Scheme+"://"+req.URL.Host == trustedBridgePDS {
					return currentProfile(oldAnswer, nil).Transport.RoundTrip(req)
				}
				return currentProfileAt(untrustedPDS, newAnswer, nil).Transport.RoundTrip(req)
			})}
			feed := s.feed(fresh, users.WithProfileBackfill(client))
			if err := feed.HandleEvent(s.ctx, event); err != nil {
				require.ErrorIs(t, err, ErrUnresolvedReference)
				require.Equal(t, "current", s.row(t).DisplayName)
				s.bound(t, "")
				require.NoError(t, feed.HandleEvent(s.ctx, event))
			}
			if newAnswer == nil {
				s.empty(t)
			} else {
				assert.Equal(t, "current", s.row(t).DisplayName)
			}
			s.bound(t, wantBound)
			s.checkProfileRoute(t, untrustedPDS, bridgedHandle, false)
		})
	}
}

func TestOrderedProfileDeleteContradictedPair(t *testing.T) {
	s := orderedStore(t)
	s.seed(t, users.IndexSourceAccount)
	_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS)
	require.NoError(t, err)
	rev := increasingTIDs(t, 2)
	s.initialize(t, plainProfile(t, rev[0], "current"))
	s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, true)

	fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
	fresh.document.DeclaredHandle = "another.tdpl.io"
	feed := s.feed(fresh, users.WithProfileBackfill(currentProfile(nil, nil)))
	del := orderedEvent(t, rev[1], "")
	if err := feed.HandleEvent(s.ctx, del); err != nil {
		require.ErrorIs(t, err, ErrUnresolvedReference)
		s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, false)
		require.NoError(t, feed.HandleEvent(s.ctx, del))
	}
	s.empty(t)
	s.bound(t, rev[1])
	s.checkProfileRoute(t, trustedBridgePDS, bridgedHandle, false)
}

func TestOrderedProfileDocumentOutage(t *testing.T) {
	for _, scenario := range []string{"update", "delete", "unguarded"} {
		t.Run(scenario, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			rev := increasingTIDs(t, 3)
			fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
			fresh.documentErr = context.DeadlineExceeded
			event := plainProfile(t, rev[1], "replacement")
			if scenario == "unguarded" {
				feed := s.feed(fresh)
				require.NoError(t, feed.HandleEvent(s.ctx, event))
				assert.Equal(t, "replacement", s.row(t).DisplayName)
				require.NoError(t, feed.HandleEvent(s.ctx, orderedEvent(t, rev[2], "")))
				s.empty(t)
				assert.Zero(t, fresh.reads.Load())
				return
			}
			s.initialize(t, plainProfile(t, rev[0], "current"))
			answer := event
			if scenario == "delete" {
				event, answer = orderedEvent(t, rev[1], ""), nil
			}
			feed := s.feed(fresh, users.WithProfileBackfill(currentProfile(answer, nil)))
			assert.ErrorIs(t, feed.HandleEvent(s.ctx, event), ErrUnresolvedReference)
			assert.Equal(t, "current", s.row(t).DisplayName)
			s.bound(t, "")
		})
	}
}

func TestOrderedProfileMovedMismatch(t *testing.T) {
	s := orderedStore(t)
	s.seed(t, users.IndexSourceAccount)
	rev := increasingTIDs(t, 2)
	a := plainProfile(t, rev[0], "A")
	s.initialize(t, a)
	b := plainProfile(t, rev[1], "B")
	var fetched bool
	client := currentProfileAt(untrustedPDS, b, func(context.Context) { fetched = true })
	fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
	finish := s.holdAnswerWithLookup(t, b, a, client, fresh)
	fresh.document.DeclaredHandle, fresh.document.PDSURL = "moved.example.com", untrustedPDS
	fresh.identities[debouncedUserDID].Handle, fresh.identities[debouncedUserDID].PDSURL = "moved.example.com", untrustedPDS
	_, err := s.repo.UpdateVerifiedIdentity(s.ctx, debouncedUserDID, "moved.example.com", untrustedPDS)
	require.NoError(t, err)
	finish()
	assert.True(t, fetched, "new endpoint must confirm B")
	row := s.row(t)
	assert.Equal(t, untrustedPDS, row.PDSURL)
	assert.Equal(t, "B", row.DisplayName)
	assert.Empty(t, row.Origin)
	s.bound(t, "")
}
