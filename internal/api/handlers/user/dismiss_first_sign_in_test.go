package user

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"Coves/internal/core/users"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingFirstSignInDismisser records each completion and the context it
// ran on.
type recordingFirstSignInDismisser struct {
	err       error
	dids      []string
	ctxErrs   []error
	deadlines []time.Time
}

func (d *recordingFirstSignInDismisser) CompleteFirstSignIn(ctx context.Context, did string) error {
	d.dids = append(d.dids, did)
	d.ctxErrs = append(d.ctxErrs, ctx.Err())
	deadline, _ := ctx.Deadline()
	d.deadlines = append(d.deadlines, deadline)
	return d.err
}

// dismissFirstSignInRequest is a POST from the session's account that also
// names another account in the query and the body.
func dismissFirstSignInRequest() *http.Request {
	req := httptest.NewRequest(http.MethodPost,
		"/xrpc/social.coves.actor.dismissFirstSignIn?did="+firstSignInOtherDID,
		strings.NewReader(`{"did":"`+firstSignInOtherDID+`"}`))
	req.Header.Set("Content-Type", "application/json")
	return setTestOAuthSession(req, importTestDID, createTestOAuthSession(importTestDID))
}

func TestDismissFirstSignInHandler_CompletesForTheSessionDIDOnly(t *testing.T) {
	dismisser := &recordingFirstSignInDismisser{}
	handler := NewDismissFirstSignInHandler(dismisser)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, dismissFirstSignInRequest())

	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	assert.Empty(t, rec.Body.String())
	assert.Equal(t, []string{importTestDID}, dismisser.dids,
		"the dismisser must be called once with the session's DID, never the request's")
}

func TestDismissFirstSignInHandler_NoSessionIs401(t *testing.T) {
	dismisser := &recordingFirstSignInDismisser{}
	handler := NewDismissFirstSignInHandler(dismisser)

	req := httptest.NewRequest(http.MethodPost,
		"/xrpc/social.coves.actor.dismissFirstSignIn?did="+firstSignInOtherDID,
		strings.NewReader(`{"did":"`+firstSignInOtherDID+`"}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, "AuthRequired", decodeXRPCBody(t, rec)["error"])
	assert.Empty(t, dismisser.dids, "no write without a session")
}

func TestDismissFirstSignInHandler_GetIs405(t *testing.T) {
	dismisser := &recordingFirstSignInDismisser{}
	handler := NewDismissFirstSignInHandler(dismisser)

	req := httptest.NewRequest(http.MethodGet, "/xrpc/social.coves.actor.dismissFirstSignIn", nil)
	req = setTestOAuthSession(req, importTestDID, createTestOAuthSession(importTestDID))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusMethodNotAllowed, rec.Code, "body: %s", rec.Body.String())
	assert.Empty(t, dismisser.dids, "a GET must not write")
}

func TestDismissFirstSignInHandler_DismisserErrorsAreMapped(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{
			name:       "user not indexed",
			err:        fmt.Errorf("completing first sign-in: %w", users.ErrUserNotFound),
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
			handler := NewDismissFirstSignInHandler(&recordingFirstSignInDismisser{err: tt.err})

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, dismissFirstSignInRequest())

			require.Equal(t, tt.wantStatus, rec.Code, "body: %s", rec.Body.String())
			assert.Equal(t, tt.wantCode, decodeXRPCBody(t, rec)["error"])
		})
	}
}

// A client that goes away after asking must not lose the completion, and the
// write stays bounded because nobody is waiting on it.
func TestDismissFirstSignInHandler_SurvivesRequestCancel(t *testing.T) {
	dismisser := &recordingFirstSignInDismisser{}
	handler := NewDismissFirstSignInHandler(dismisser)

	req := dismissFirstSignInRequest()
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	handler.ServeHTTP(httptest.NewRecorder(), req.WithContext(ctx))

	require.Equal(t, []string{importTestDID}, dismisser.dids)
	assert.Equal(t, []error{nil}, dismisser.ctxErrs, "the completion runs on a context the disconnect does not cancel")
	assertBoundedDeadline(t, dismisser.deadlines[0])
}
