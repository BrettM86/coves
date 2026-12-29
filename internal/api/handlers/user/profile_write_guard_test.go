package user

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/users"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type writeGuardKey struct{}

type guardedProfileIndex struct {
	recordingProfileIndexer
	client                  *boundedPDSClient
	prepared, late, indexed bool
	prepareErr, indexErr    error
	t                       *testing.T
}

func (g *guardedProfileIndex) PrepareProfile(ctx context.Context, did string, _ users.ProfileCommit) (context.Context, users.ProfileProgress, error) {
	g.prepared = true
	g.late = g.client.putRecordWithCommitCalled
	assert.Equal(g.t, importTestDID, did)
	if g.prepareErr != nil {
		return nil, users.ProfileProgress{}, g.prepareErr
	}
	return context.WithValue(ctx, writeGuardKey{}, g), users.ProfileProgress{}, nil
}

func (g *guardedProfileIndex) IndexProfileWrite(ctx context.Context, did, endpoint, revision, cid string, record map[string]any, input users.UpdateProfileInput) error {
	g.indexed = true
	assert.Same(g.t, g, ctx.Value(writeGuardKey{}), "use the original pre-put observation")
	assert.NoError(g.t, ctx.Err())
	deadline, _ := ctx.Deadline()
	assertBoundedDeadline(g.t, deadline)
	assert.Equal(g.t, importTestDID, did)
	assert.Equal(g.t, "https://test.pds.example", endpoint)
	assert.Equal(g.t, g.client.putRecordCommitRev, revision)
	assert.Equal(g.t, g.client.putRecordCID, cid)
	assert.Equal(g.t, g.client.putRecordValue, record)
	require.NotNil(g.t, input.DisplayName)
	assert.Equal(g.t, "Saved", *input.DisplayName)
	return g.indexErr
}

func TestProfileWriteGuard(t *testing.T) {
	for _, entry := range []string{"edit", "import"} {
		for _, scenario := range []string{"preflight failure", "confirmation failure without revision", "index failure", "disconnected", "swap conflict"} {
			t.Run(entry+"/"+scenario, func(t *testing.T) {
				existing := existingCovesProfile(nil)
				client := newImportClient(existing, blueskyProfile(map[string]any{"displayName": "Saved"}))
				client.getRecordResponse = existing
				client.putRecordCommitRev = testkit.TID()
				client.putRecordCID = "bafyreiaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
				index := &guardedProfileIndex{t: t, client: client}
				switch scenario {
				case "preflight failure":
					index.prepareErr = errors.New("preflight unavailable")
				case "confirmation failure without revision":
					client.putRecordCommitRev = ""
					client.putRecordWithCommitError = pds.ErrNoCommit
					index.indexErr = errors.New("confirmation unavailable")
				case "index failure":
					index.indexErr = errors.New("projection failed")
				case "swap conflict":
					client.putRecordWithCommitError = pds.ErrSwapConflict
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var remote pds.CommitClient = client
				if scenario == "disconnected" {
					remote = &cancelAfterCommitClient{boundedPDSClient: client, cancel: cancel}
				}
				factory := createMockFactory(remote, nil)
				var handler http.Handler
				var req *http.Request
				if entry == "import" {
					handler = NewImportBlueskyProfileHandlerWithFactory(factory, &recordingDismisser{}).WithProfileIndexer(index)
					req = importRequest(t, `{"fields":["displayName"]}`)
				} else {
					handler = NewUpdateProfileHandlerWithFactory(factory, testMediaPipeline(t)).WithProfileIndexer(index)
					req = indexTestRequest(t, UpdateProfileRequest{DisplayName: strPtr("Saved")})
				}
				req = setTestOAuthSession(req.WithContext(ctx), importTestDID, createTestOAuthSession(importTestDID))
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				assert.Equal(t, existing.CID, client.putRecordSwap)
				var out struct {
					URI, CID, Error string
					Imported        []string
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
				if scenario == "swap conflict" {
					assert.Equal(t, http.StatusConflict, w.Code)
					assert.Equal(t, "Conflict", out.Error)
				} else {
					assert.Equal(t, http.StatusOK, w.Code)
					assert.Equal(t, client.putRecordURI, out.URI)
					assert.Equal(t, client.putRecordCID, out.CID)
					if entry == "import" {
						assert.Equal(t, []string{"displayName"}, out.Imported)
					}
				}
				assert.True(t, index.prepared && !index.late, "capture the guard before PutRecord")
				assert.Zero(t, index.calls, "never fall back to an unguarded projection")
				assert.Equal(t, index.prepareErr == nil && scenario != "swap conflict", index.indexed)
			})
		}
	}
}
