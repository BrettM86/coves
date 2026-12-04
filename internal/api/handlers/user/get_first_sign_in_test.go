package user

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"Coves/internal/core/users"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// firstSignInOtherDID is a second account a request may try to name.
const firstSignInOtherDID = "did:plc:firstsigninother"

// recordingFirstSignInReader answers with fixed values and records the DIDs
// it was asked about.
type recordingFirstSignInReader struct {
	show bool
	err  error
	dids []string
}

func (r *recordingFirstSignInReader) ShouldShowFirstSignIn(_ context.Context, did string) (bool, error) {
	r.dids = append(r.dids, did)
	return r.show, r.err
}

// TestGetFirstSignInHandler answers {"show": ...} for the session's account
// only, whatever DID the request names.
func TestGetFirstSignInHandler(t *testing.T) {
	tests := []struct {
		name     string
		show     bool
		wantBody string
	}{
		{name: "flow shown", show: true, wantBody: `{"show":true}`},
		{name: "flow not shown", show: false, wantBody: `{"show":false}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := &recordingFirstSignInReader{show: tt.show}
			handler := NewGetFirstSignInHandler(reader)

			req := httptest.NewRequest(http.MethodGet,
				"/xrpc/social.coves.actor.getFirstSignIn?did="+firstSignInOtherDID, nil)
			req = setTestOAuthSession(req, importTestDID, createTestOAuthSession(importTestDID))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
			assert.JSONEq(t, tt.wantBody, rec.Body.String())
			assert.Equal(t, []string{importTestDID}, reader.dids,
				"the reader must be asked once, about the session's DID only")
		})
	}
}

func TestGetFirstSignInHandler_NoSessionIs401(t *testing.T) {
	reader := &recordingFirstSignInReader{show: true}
	handler := NewGetFirstSignInHandler(reader)

	req := httptest.NewRequest(http.MethodGet,
		"/xrpc/social.coves.actor.getFirstSignIn?did="+firstSignInOtherDID, nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, "AuthRequired", decodeXRPCBody(t, rec)["error"])
	assert.Empty(t, reader.dids, "no read without a session")
}

func TestGetFirstSignInHandler_ReaderErrorsAreMapped(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{
			name:       "user not indexed",
			err:        fmt.Errorf("reading first sign-in state: %w", users.ErrUserNotFound),
			wantStatus: http.StatusNotFound,
			wantCode:   "AccountNotFound",
		},
		{
			name:       "database unavailable",
			err:        errors.New("database unavailable"),
			wantStatus: http.StatusInternalServerError,
			wantCode:   "InternalServerError",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := NewGetFirstSignInHandler(&recordingFirstSignInReader{err: tt.err})

			req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.getFirstSignIn", nil)
			req = setTestOAuthSession(req, importTestDID, createTestOAuthSession(importTestDID))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			require.Equal(t, tt.wantStatus, rec.Code, "body: %s", rec.Body.String())
			assert.Equal(t, tt.wantCode, decodeXRPCBody(t, rec)["error"])
		})
	}
}
