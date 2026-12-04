package communities_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"Coves/internal/core/communities"
)

// UpdateCommunityRequest.ContentWarnings is tri-state: nil keeps the current
// warnings, an empty slice clears them, and a non-empty slice replaces them.
func TestService_UpdateCommunityContentWarnings(t *testing.T) {
	description := "Updated description"
	for _, testCase := range []struct {
		name         string
		existing     []string
		request      []string
		description  *string
		wantWarnings []string
	}{
		{name: "empty list clears existing warnings", existing: []string{"nsfw"}, request: []string{}},
		{name: "omitted field keeps existing warnings", existing: []string{"nsfw"}, request: nil, description: &description, wantWarnings: []string{"nsfw"}},
		{name: "list sets warnings on a community with none", existing: nil, request: []string{"nsfw"}, wantWarnings: []string{"nsfw"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			repo := newFakeCommunityRepo()
			var mutex sync.Mutex
			var writtenRecord map[string]any
			currentProfile := map[string]any{"$type": "social.coves.community.profile", "name": "gardening"}
			if testCase.existing != nil {
				currentProfile["contentWarnings"] = testCase.existing
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mutex.Lock()
				defer mutex.Unlock()
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/xrpc/com.atproto.repo.getRecord":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"uri": "at://" + mediaCommunityDID + "/social.coves.community.profile/self", "cid": "bafycurrent", "value": currentProfile,
					})
				case "/xrpc/com.atproto.repo.putRecord":
					var body struct {
						Record map[string]any `json:"record"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode putRecord body: %v", err)
					}
					writtenRecord = body.Record
					_ = json.NewEncoder(w).Encode(map[string]any{"uri": "at://" + mediaCommunityDID + "/social.coves.community.profile/self", "cid": "bafytestrecord"})
				default:
					t.Errorf("unexpected PDS endpoint %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			community := repo.seed(&communities.Community{
				DID: mediaCommunityDID, Name: "gardening", Handle: "c-gardening." + fakeInstanceDomain,
				OwnerDID: mediaCommunityDID, CreatedByDID: aValidCreateRequest().CreatedByDID, HostedByDID: fakeInstanceDID,
				PDSAccessToken: mediaPipelineJWT(t), PDSRefreshToken: "community-refresh-token", PDSURL: server.URL,
				ContentWarnings: testCase.existing, CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			})
			authz := newRoleAuthorizationFixture(
				ownerRow(mediaCommunityDID, community.CreatedByDID, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))
			authz.hosted[mediaCommunityDID] = true
			service := communities.NewCommunityService(repo, server.URL, fakeInstanceDID, fakeInstanceDomain,
				communities.NewPDSAccountProvisioner(fakeInstanceDomain, server.URL, communities.PrivateHostOptions(true)...),
				nil, nil, nil, append(communities.PrivateHostOptions(true), authz.option())...)

			updated, err := service.UpdateCommunity(context.Background(), communities.UpdateCommunityRequest{
				CommunityDID: community.DID, UpdatedByDID: community.CreatedByDID,
				Description: testCase.description, ContentWarnings: testCase.request,
			})
			require.NoError(t, err)

			mutex.Lock()
			defer mutex.Unlock()
			require.NotNil(t, writtenRecord, "the update must write the profile record")
			recordWarnings := []string{}
			if raw, present := writtenRecord["contentWarnings"]; present {
				for _, warning := range raw.([]any) {
					recordWarnings = append(recordWarnings, warning.(string))
				}
			}
			if testCase.wantWarnings == nil {
				assert.Empty(t, recordWarnings, "the written profile record must carry no content warnings")
				assert.Empty(t, updated.ContentWarnings, "the returned community must carry no content warnings")
			} else {
				assert.Equal(t, testCase.wantWarnings, recordWarnings, "the written profile record's content warnings")
				assert.Equal(t, testCase.wantWarnings, updated.ContentWarnings, "the returned community's content warnings")
			}
		})
	}
}
