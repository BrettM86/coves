package user

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/blobs"
	"Coves/internal/core/users"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingProfileIndexer struct {
	err      error
	did      string
	input    users.UpdateProfileInput
	calls    int
	ctxErr   error
	deadline time.Time
}

func (r *recordingProfileIndexer) UpdateProfile(ctx context.Context, did string, input users.UpdateProfileInput) (*users.User, error) {
	r.calls++
	r.did = did
	r.input = input
	r.ctxErr = ctx.Err()
	r.deadline, _ = ctx.Deadline()
	return &users.User{DID: did}, r.err
}

const indexedAvatarCID = "bafkreifgzin5g3aeh5d6f6v54pcj66g425f5lwwjfj6d4ctc23xjeqyd6q"

func indexTestRequest(t *testing.T, body UpdateProfileRequest) *http.Request {
	t.Helper()
	payload, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/xrpc/social.coves.actor.updateProfile", strings.NewReader(string(payload)))
	req.Header.Set("Content-Type", "application/json")
	const testDID = "did:plc:testuser123"
	return setTestOAuthSession(req, testDID, createTestOAuthSession(testDID))
}

func indexTestPDSClient() *mockPDSClient {
	return &mockPDSClient{
		getRecordError: pds.ErrNotFound,
		uploadBlobRef: &blobs.BlobRef{
			Type:     "blob",
			Ref:      map[string]string{"$link": indexedAvatarCID},
			MimeType: "image/png",
			Size:     100,
		},
		putRecordURI: "at://did:plc:testuser123/social.coves.actor.profile/self",
		putRecordCID: "bafyupdated",
	}
}

// The AppView only learns of a profile write when Jetstream indexes it, so a
// client that refetches its own profile right after saving would read the old
// avatar. The handler writes the change through to the users table itself.
func TestUpdateProfileHandler_IndexesTheWrittenProfile(t *testing.T) {
	indexer := &recordingProfileIndexer{}
	handler := NewUpdateProfileHandlerWithFactory(createMockFactory(indexTestPDSClient(), nil), testMediaPipeline(t)).
		WithProfileIndexer(indexer)
	displayName := "New name"
	description := "New bio"

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, indexTestRequest(t, UpdateProfileRequest{
		DisplayName:    &displayName,
		Description:    &description,
		AvatarBlob:     testkit.TestPNG(4, 4),
		AvatarMimeType: "image/png",
	}))

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, 1, indexer.calls)
	assert.Equal(t, "did:plc:testuser123", indexer.did)
	require.NotNil(t, indexer.input.DisplayName)
	assert.Equal(t, displayName, *indexer.input.DisplayName)
	require.NotNil(t, indexer.input.Description)
	assert.Equal(t, description, *indexer.input.Description)
	require.NotNil(t, indexer.input.AvatarCID)
	assert.Equal(t, indexedAvatarCID, *indexer.input.AvatarCID)
	require.NotNil(t, indexer.input.BannerCID)
	assert.Empty(t, *indexer.input.BannerCID, "the record has no banner, so the indexed one is cleared")
	assert.Nil(t, indexer.input.Origin, "a user edit must not touch bridge origin fields")
}

// Jetstream may skip this commit as already applied, so the write-through
// must carry the whole record, including fields the request left unchanged.
func TestUpdateProfileHandler_IndexesTheWholeCommittedRecord(t *testing.T) {
	const existingBannerCID = "bafkreicxaeeaokhsdh4tafqquirxkclbhkog3ab7wh7o5mod7rqnsccr4m"
	client := indexTestPDSClient()
	client.getRecordError = nil
	client.getRecordResponse = &pds.RecordResponse{
		CID: "bafyexisting",
		Value: map[string]any{
			"$type":       CovesProfileCollection,
			"displayName": "Old name",
			"description": "Kept bio",
			"banner": map[string]any{
				"$type":    "blob",
				"ref":      map[string]any{"$link": existingBannerCID},
				"mimeType": "image/png",
				"size":     float64(100),
			},
		},
	}
	indexer := &recordingProfileIndexer{}
	handler := NewUpdateProfileHandlerWithFactory(createMockFactory(client, nil), testMediaPipeline(t)).
		WithProfileIndexer(indexer)
	displayName := "Only the name"

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, indexTestRequest(t, UpdateProfileRequest{DisplayName: &displayName}))

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, 1, indexer.calls)
	require.NotNil(t, indexer.input.DisplayName)
	assert.Equal(t, displayName, *indexer.input.DisplayName)
	require.NotNil(t, indexer.input.Description)
	assert.Equal(t, "Kept bio", *indexer.input.Description)
	require.NotNil(t, indexer.input.BannerCID)
	assert.Equal(t, existingBannerCID, *indexer.input.BannerCID)
	require.NotNil(t, indexer.input.AvatarCID)
	assert.Empty(t, *indexer.input.AvatarCID, "the record has no avatar, so the indexed one is cleared")
	assert.Nil(t, indexer.input.Origin)
}

// The record is already on the PDS, and Jetstream indexes it later, so a
// failed write-through must not report the save as failed.
func TestUpdateProfileHandler_IndexFailureStillSucceeds(t *testing.T) {
	indexer := &recordingProfileIndexer{err: errors.New("database unavailable")}
	handler := NewUpdateProfileHandlerWithFactory(createMockFactory(indexTestPDSClient(), nil), testMediaPipeline(t)).
		WithProfileIndexer(indexer)
	displayName := "New name"

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, indexTestRequest(t, UpdateProfileRequest{DisplayName: &displayName}))

	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 1, indexer.calls)
}

func TestUpdateProfileHandler_PDSFailureIsNotIndexed(t *testing.T) {
	indexer := &recordingProfileIndexer{}
	client := indexTestPDSClient()
	client.putRecordWithCommitError = errors.New("pds down")
	handler := NewUpdateProfileHandlerWithFactory(createMockFactory(client, nil), testMediaPipeline(t)).
		WithProfileIndexer(indexer)
	displayName := "New name"

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, indexTestRequest(t, UpdateProfileRequest{DisplayName: &displayName}))

	assert.NotEqual(t, http.StatusOK, w.Code)
	assert.Equal(t, 0, indexer.calls)
}

// A client that disconnects after the write has committed must not cancel the
// write-through: the record is on the PDS, so the user's next read must see it.
func TestUpdateProfileHandler_WriteThroughSurvivesRequestCancelAfterWrite(t *testing.T) {
	displayName := "New name"
	req := indexTestRequest(t, UpdateProfileRequest{DisplayName: &displayName})
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	req = req.WithContext(ctx)
	client := &cancelAfterCommitClient{boundedPDSClient: newImportClient(nil, nil), cancel: cancel}

	indexer := &recordingProfileIndexer{}
	handler := NewUpdateProfileHandlerWithFactory(createMockFactory(client, nil), testMediaPipeline(t)).
		WithProfileIndexer(indexer)

	handler.ServeHTTP(httptest.NewRecorder(), req)

	require.Equal(t, 1, indexer.calls)
	assert.NoError(t, indexer.ctxErr, "the write-through runs on a context the disconnect does not cancel")
	assertBoundedDeadline(t, indexer.deadline)
}

type recordingProfileRevGate struct {
	uri   string
	rev   string
	calls int
}

func (r *recordingProfileRevGate) Advance(_ context.Context, uri, rev string) error {
	r.calls++
	r.uri, r.rev = uri, rev
	return nil
}

// The write-through puts the committed rev in the same ordering domain as
// Jetstream: once the users table holds the record, the rev gate must hold its
// commit rev, or a lagging feed's older rev could still be applied over it.
func TestUpdateProfileHandler_WriteThroughAdvancesRevGate(t *testing.T) {
	const commitRev = "3lcommitrev2a"
	for _, test := range []struct {
		name      string
		client    func() *mockPDSClient
		indexErr  error
		wantCalls int
	}{
		{
			name: "committed rev advances the gate",
			client: func() *mockPDSClient {
				client := indexTestPDSClient()
				client.putRecordCommitRev = commitRev
				return client
			},
			wantCalls: 1,
		},
		{
			name: "write with no commit rev leaves the gate",
			client: func() *mockPDSClient {
				client := indexTestPDSClient()
				client.putRecordWithCommitError = pds.ErrNoCommit
				return client
			},
		},
		{
			name: "failed write-through leaves the gate",
			client: func() *mockPDSClient {
				client := indexTestPDSClient()
				client.putRecordCommitRev = commitRev
				return client
			},
			indexErr: errors.New("database unavailable"),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			gate := &recordingProfileRevGate{}
			indexer := &recordingProfileIndexer{err: test.indexErr}
			handler := NewUpdateProfileHandlerWithFactory(createMockFactory(test.client(), nil), testMediaPipeline(t)).
				WithProfileIndexer(indexer).
				WithProfileRevGate(gate)
			displayName := "New name"

			w := httptest.NewRecorder()
			handler.ServeHTTP(w, indexTestRequest(t, UpdateProfileRequest{DisplayName: &displayName}))

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Equal(t, 1, indexer.calls)
			require.Equal(t, test.wantCalls, gate.calls)
			if test.wantCalls == 1 {
				assert.Equal(t, "at://did:plc:testuser123/social.coves.actor.profile/self", gate.uri)
				assert.Equal(t, commitRev, gate.rev)
			}
		})
	}
}
