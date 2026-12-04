package user

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/core/users"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestHandleMe_Success(t *testing.T) {
	mockService := new(MockUserService)
	handler := NewMeHandler(mockService)

	testDID := "did:plc:testme123"
	profile := &users.ProfileViewDetailed{
		DID:         testDID,
		Handle:      "alice.test",
		CreatedAt:   time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		DisplayName: "Alice",
		Description: "Hello world",
		Avatar:      "https://cdn.example.com/avatar.jpg",
		Stats: &users.ProfileStats{
			PostCount:      10,
			CommentCount:   5,
			CommunityCount: 3,
			Reputation:     42,
		},
	}
	mockService.On("GetProfileForViewer", mock.Anything, testDID, testDID).Return(profile, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	ctx := middleware.SetTestUserDID(req.Context(), testDID)
	req = req.WithContext(ctx)

	w := httptest.NewRecorder()
	handler.HandleMe(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))

	// Unmarshal into raw map to verify wire-format JSON key names
	var raw map[string]json.RawMessage
	err := json.Unmarshal(w.Body.Bytes(), &raw)
	assert.NoError(t, err)

	// Description field has json:"description" tag — verify the wire key is "description", not "bio"
	assert.Contains(t, raw, "description", "Description should serialize as 'description' per json tag")
	assert.NotContains(t, raw, "bio", "'bio' key should not appear in JSON output")

	// Also verify typed deserialization
	var resp users.ProfileViewDetailed
	err = json.Unmarshal(w.Body.Bytes(), &resp)
	assert.NoError(t, err)
	assert.Equal(t, testDID, resp.DID)
	assert.Equal(t, "alice.test", resp.Handle)
	assert.Equal(t, "Alice", resp.DisplayName)
	assert.Equal(t, "Hello world", resp.Description)
	assert.Equal(t, 10, resp.Stats.PostCount)

	mockService.AssertExpectations(t)
}

func TestHandleMe_NilStats(t *testing.T) {
	mockService := new(MockUserService)
	handler := NewMeHandler(mockService)

	testDID := "did:plc:nostats"
	profile := &users.ProfileViewDetailed{
		DID:       testDID,
		Handle:    "bob.test",
		CreatedAt: time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC),
		Stats:     nil,
	}
	mockService.On("GetProfileForViewer", mock.Anything, testDID, testDID).Return(profile, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	ctx := middleware.SetTestUserDID(req.Context(), testDID)
	req = req.WithContext(ctx)

	w := httptest.NewRecorder()
	handler.HandleMe(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var raw map[string]json.RawMessage
	err := json.Unmarshal(w.Body.Bytes(), &raw)
	assert.NoError(t, err)

	// stats should be omitted when nil (omitempty tag)
	assert.NotContains(t, raw, "stats", "nil Stats should be omitted from JSON")

	mockService.AssertExpectations(t)
}

func TestHandleMe_Unauthenticated(t *testing.T) {
	mockService := new(MockUserService)
	handler := NewMeHandler(mockService)

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)

	w := httptest.NewRecorder()
	handler.HandleMe(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)

	// Validate the full error JSON structure
	var errResp map[string]string
	err := json.Unmarshal(w.Body.Bytes(), &errResp)
	assert.NoError(t, err)
	assert.Equal(t, "AuthRequired", errResp["error"])
	assert.Equal(t, "Authentication required", errResp["message"])

	mockService.AssertNotCalled(t, "GetProfileForViewer", mock.Anything, mock.Anything, mock.Anything)
}

func TestHandleMe_UserNotFound(t *testing.T) {
	mockService := new(MockUserService)
	handler := NewMeHandler(mockService)

	testDID := "did:plc:nonexistent"
	mockService.On("GetProfileForViewer", mock.Anything, testDID, testDID).Return(nil, users.ErrUserNotFound)

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	ctx := middleware.SetTestUserDID(req.Context(), testDID)
	req = req.WithContext(ctx)

	w := httptest.NewRecorder()
	handler.HandleMe(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "AccountNotFound")

	mockService.AssertExpectations(t)
}

func TestHandleMe_InternalError(t *testing.T) {
	mockService := new(MockUserService)
	handler := NewMeHandler(mockService)

	testDID := "did:plc:erroruser"
	mockService.On("GetProfileForViewer", mock.Anything, testDID, testDID).Return(nil, assert.AnError)

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	ctx := middleware.SetTestUserDID(req.Context(), testDID)
	req = req.WithContext(ctx)

	w := httptest.NewRecorder()
	handler.HandleMe(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, w.Body.String(), "InternalServerError")

	mockService.AssertExpectations(t)
}

func TestHandleMe_Timeout(t *testing.T) {
	mockService := new(MockUserService)
	handler := NewMeHandler(mockService)

	testDID := "did:plc:timeoutuser"
	mockService.On("GetProfileForViewer", mock.Anything, testDID, testDID).Return(nil, context.DeadlineExceeded)

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	ctx := middleware.SetTestUserDID(req.Context(), testDID)
	req = req.WithContext(ctx)

	w := httptest.NewRecorder()
	handler.HandleMe(w, req)

	assert.Equal(t, http.StatusGatewayTimeout, w.Code)
	assert.Contains(t, w.Body.String(), "Timeout")

	mockService.AssertExpectations(t)
}

func TestHandleMe_ContextCanceled(t *testing.T) {
	mockService := new(MockUserService)
	handler := NewMeHandler(mockService)

	testDID := "did:plc:canceluser"
	mockService.On("GetProfileForViewer", mock.Anything, testDID, testDID).Return(nil, context.Canceled)

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	ctx := middleware.SetTestUserDID(req.Context(), testDID)
	req = req.WithContext(ctx)

	w := httptest.NewRecorder()
	handler.HandleMe(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "RequestCanceled")

	mockService.AssertExpectations(t)
}

// DoD 9: /api/me reports verifiedMethods from the verification repository
// for a viewer on the Coves PDS, and leaves it out for a viewer on another
// PDS. emailConfirmed is never reported, and the PDS is never asked.
func TestHandleMe_VerifiedMethods(t *testing.T) {
	tests := []struct {
		name     string
		hostURL  string
		verified []string
		wantKey  bool
		wantJSON string
	}{
		{name: "hosted viewer with an email verification", hostURL: verificationHostedPDS, verified: []string{"email"}, wantKey: true, wantJSON: `["email"]`},
		{name: "hosted viewer without a verification", hostURL: verificationHostedPDS, wantKey: true, wantJSON: `[]`},
		{name: "viewer on another PDS", hostURL: verificationOtherPDS, verified: []string{"email"}, wantKey: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockService := new(MockUserService)
			mockService.On("GetProfileForViewer", mock.Anything, verificationTestDID, verificationTestDID).Return(&users.ProfileViewDetailed{
				DID:       verificationTestDID,
				Handle:    "carol.coves.social",
				CreatedAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			}, nil)
			h := newVerificationHarness(t)
			if tt.verified != nil {
				h.repo.verified[verificationTestDID] = tt.verified
			}
			handler := NewMeHandler(mockService, WithVerifiedMethods(h.service))

			session := verificationSession(tt.hostURL)
			req := setTestOAuthSession(httptest.NewRequest(http.MethodGet, "/api/me", nil), verificationTestDID, session)
			w := httptest.NewRecorder()
			handler.HandleMe(w, req)

			require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
			var raw map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
			assert.JSONEq(t, `"did:plc:emailverifyhandler"`, string(raw["did"]), "profile fields still render")
			assert.JSONEq(t, `"carol.coves.social"`, string(raw["handle"]), "profile fields still render")
			assert.NotContains(t, raw, "emailConfirmed", "/api/me must not report emailConfirmed")
			if tt.wantKey {
				require.Contains(t, raw, "verifiedMethods")
				assert.JSONEq(t, tt.wantJSON, string(raw["verifiedMethods"]))
			} else {
				assert.NotContains(t, raw, "verifiedMethods")
			}
			assert.Empty(t, h.reader.calls(), "/api/me must not read the account from the PDS")
		})
	}
}

// TestHandleMe_HasNoFirstSignInState guards that the first-sign-in state stays
// private UI state: /api/me for a fully populated profile carries no key
// naming it.
func TestHandleMe_HasNoFirstSignInState(t *testing.T) {
	const testDID = "did:plc:mefirstsignin"
	expiresAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	blocking := "at://did:plc:mefirstsignin/social.coves.actor.block/3kabc"
	mockService := new(MockUserService)
	mockService.On("GetProfileForViewer", mock.Anything, testDID, testDID).Return(&users.ProfileViewDetailed{
		DID:            testDID,
		Handle:         "dana.coves.social",
		CreatedAt:      time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		Stats:          &users.ProfileStats{PostCount: 1, CommentCount: 2, CommunityCount: 3, MembershipCount: 4, Reputation: 5},
		DisplayName:    "Dana",
		Description:    "Hello",
		Avatar:         "https://cdn.example.com/avatar.jpg",
		Banner:         "https://cdn.example.com/banner.jpg",
		Viewer:         &users.ProfileViewerState{Blocking: &blocking},
		Origin:         "lemmy.example",
		OriginUsername: "dana",
		OriginURL:      "https://lemmy.example/u/dana",
		OriginSoftware: "lemmy",
		AccountStatus:  "suspended",
		BanNotice:      &users.AccountBanNotice{Reason: "spam", ExpiresAt: &expiresAt},
	}, nil)
	handler := NewMeHandler(mockService, WithVerifiedMethods(newVerificationHarness(t).service))

	req := setTestOAuthSession(httptest.NewRequest(http.MethodGet, "/api/me", nil), testDID, createTestOAuthSession(testDID))
	w := httptest.NewRecorder()
	handler.HandleMe(w, req)

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.NotRegexp(t, `(?i)"[^"]*first.?sign.?in[^"]*"\s*:`, w.Body.String(),
		"/api/me must not carry the first-sign-in state")
}
