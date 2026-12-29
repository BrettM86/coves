package jetstream

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"Coves/internal/core/users"

	cbor "github.com/ipfs/go-ipld-cbor"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Observe what the gated consumer admits, leaving ordering and persistence to T1.
type recoveryProjection struct {
	users.UserRepository
	user users.User
}

func (r *recoveryProjection) GetByDID(context.Context, string) (*users.User, error) {
	return &r.user, nil
}

func (r *recoveryProjection) AccountSnapshot(context.Context, string) (users.AccountSnapshot, error) {
	return users.AccountSnapshot{DID: debouncedUserDID, Version: 1, Handle: bridgedHandle, HasUser: true}, nil
}

func (*recoveryProjection) ProfileProgress(context.Context, string) (users.ProfileProgress, error) {
	return users.ProfileProgress{Source: "backfill", Populated: true}, nil
}

func (*recoveryProjection) CheckProfileMismatch(context.Context, string, users.ProfileCommit) error {
	return nil
}

func (r *recoveryProjection) UpdateProfile(_ context.Context, _ string, input users.UpdateProfileInput) (*users.User, error) {
	if input.Origin != nil {
		r.user.Origin = *input.Origin
	}
	if input.DisplayName != nil {
		r.user.DisplayName = *input.DisplayName
	}
	return &r.user, nil
}

func TestOriginRecoveryEvidence(t *testing.T) {
	for _, scenario := range []string{"timeout", "wrong subject", "wrong type", "short digest", "unsupported hash", "different host", "different username", "unverified bridge"} {
		t.Run(scenario, func(t *testing.T) {
			repo := &recoveryProjection{user: users.User{DID: debouncedUserDID, Handle: bridgedHandle, PDSURL: trustedBridgePDS, DisplayName: "local", Origin: "prior.example", IndexSource: users.IndexSourceAccount}}
			event := originProfileEvent("update")
			event.Commit.Rev = "3l3mcl2xvdk22"
			event.Commit.Record["$type"] = CovesProfileCollection
			node, err := cbor.WrapObject(event.Commit.Record, multihash.SHA2_256, -1)
			require.NoError(t, err)
			event.Commit.CID = node.Cid().String()
			// A failed attempt must preserve the previous match. Retry with
			// only the origin confirmed: neither remote name is authoritative.
			for _, attempt := range []string{scenario, "retry"} {
				fresh := freshBridgeAnswers()
				uri := "at://" + debouncedUserDID + "/social.coves.actor.profile/self"
				value := originProfileEvent("update").Commit.Record
				value["$type"], value["displayName"] = CovesProfileCollection, "current"
				hash, length := uint64(multihash.SHA2_256), -1
				switch attempt {
				case "wrong subject":
					uri = "at://did:plc:other/social.coves.actor.profile/self"
				case "wrong type":
					value["$type"] = "app.bsky.actor.profile"
				case "short digest":
					length = 16
				case "unsupported hash":
					hash, length = multihash.SHA2_512, 32
				case "different host":
					value["origin"] = "other.example"
					value["originUrl"] = "https://other.example/u/Alice_B"
				case "different username":
					value["originUsername"] = "someone_else"
				case "unverified bridge":
					fresh.documentErr = context.DeadlineExceeded
				}
				current, err := cbor.WrapObject(value, hash, length)
				require.NoError(t, err)
				body, err := json.Marshal(map[string]any{"uri": uri, "cid": current.Cid().String(), "value": value})
				require.NoError(t, err)
				client := &http.Client{Transport: didVerificationTransport(func(req *http.Request) (*http.Response, error) {
					deadline, ok := req.Context().Deadline()
					assert.True(t, ok && deadline.Before(time.Now().Add(10*time.Second)))
					assert.False(t, req.URL.Query().Has("cid"))
					if attempt == "timeout" {
						return nil, context.DeadlineExceeded
					}
					return didVerificationResponse(http.StatusOK, string(body)), nil
				})}
				service := users.NewUserService(repo, fresh, "", nil, "", users.WithProfileBackfill(client), users.WithUncachedIdentityResolver(fresh))
				feed := NewUserEventConsumer(service, fresh, WithUserRevGate(NewRevGate(nil)), WithUserUncachedIdentityResolver(fresh), WithUserBridgeTrust(NewBridgeTrust([]string{trustedBridgePDS})))
				err = feed.HandleEvent(t.Context(), event)
				if attempt == "retry" {
					require.NoError(t, err)
					assert.Equal(t, "lemmy.world", repo.user.Origin)
				} else {
					if err != nil || attempt == "timeout" || attempt == "unverified bridge" {
						assert.ErrorIs(t, err, ErrUnresolvedReference)
					}
					assert.Equal(t, "prior.example", repo.user.Origin)
				}
				assert.Equal(t, "local", repo.user.DisplayName)
			}
		})
	}
}
