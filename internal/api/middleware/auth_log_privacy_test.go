package middleware

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"Coves/internal/core/aggregators"

	covesoauth "Coves/internal/atproto/oauth"

	oauthlib "github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// secretFormattingValue formats as a secret literal, standing in for a
// corrupted context value whose printed form carries credentials.
type secretFormattingValue struct{}

func (secretFormattingValue) String() string { return "secret-literal-9b41e" }

func (secretFormattingValue) GoString() string { return "secret-literal-9b41e" }

// Authentication logs carry no client IP or session ID, success writes no auth
// log line at all, and getter type-assertion errors name only the type.
func TestAuthenticationLogsOmitPersonalData(t *testing.T) {
	const (
		remoteAddress = "203.0.113.77:4242"
		clientIP      = "203.0.113.77"
		sessionID     = "session-literal-5d2c8e"
		userDID       = "did:plc:logprivacy"
		apiKey        = "ckapi_test1234567890123456789012345678"
		aggregatorDID = "did:plc:aggregator123"
		serviceJWT    = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
		secretLiteral = "secret-literal-9b41e"
	)

	storeWithSession := func(accountDID string) *mockOAuthStore {
		store := newMockOAuthStore()
		store.sessions[userDID+":"+sessionID] = &oauthlib.ClientSessionData{
			AccountDID:  syntax.DID(accountDID),
			SessionID:   sessionID,
			AccessToken: "test_access_token",
		}
		return store
	}
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	serve := func(handler http.Handler, bearer string) int {
		request := httptest.NewRequest(http.MethodGet, "/api/me", nil)
		request.RemoteAddr = remoteAddress
		request.Header.Set("Authorization", "Bearer "+bearer)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Code
	}
	getterRequest := func(key contextKey) *http.Request {
		request := httptest.NewRequest(http.MethodGet, "/api/me", nil)
		request.RemoteAddr = remoteAddress
		return request.WithContext(context.WithValue(request.Context(), key, secretFormattingValue{}))
	}

	for _, testcase := range []struct {
		name        string
		run         func(client *mockOAuthClient) int
		checkStatus bool
		wantStatus  int
		success     bool
		wantLogType string
	}{
		{
			name: "oauth_require_auth_success",
			run: func(client *mockOAuthClient) int {
				middleware := NewOAuthAuthMiddleware(client, storeWithSession(userDID))
				return serve(middleware.RequireAuth(okHandler), client.createTestToken(userDID, sessionID, time.Hour))
			},
			checkStatus: true,
			wantStatus:  http.StatusOK,
			success:     true,
		},
		{
			name: "dual_auth_oauth_success",
			run: func(client *mockOAuthClient) int {
				middleware := NewDualAuthMiddleware(client, storeWithSession(userDID), &mockServiceAuthValidator{}, &mockAggregatorChecker{})
				return serve(middleware.RequireAuth(okHandler), client.createTestToken(userDID, sessionID, time.Hour))
			},
			checkStatus: true,
			wantStatus:  http.StatusOK,
			success:     true,
		},
		{
			name: "dual_auth_api_key_success",
			run: func(client *mockOAuthClient) int {
				validator := &mockAPIKeyValidator{aggregators: map[string]string{apiKey: aggregatorDID}}
				middleware := NewDualAuthMiddleware(client, newMockOAuthStore(), &mockServiceAuthValidator{}, &mockAggregatorChecker{}).WithAPIKeyValidator(validator)
				return serve(middleware.RequireAuth(okHandler), apiKey)
			},
			checkStatus: true,
			wantStatus:  http.StatusOK,
			success:     true,
		},
		{
			name: "dual_auth_service_jwt_success",
			run: func(client *mockOAuthClient) int {
				middleware := NewDualAuthMiddleware(client, newMockOAuthStore(),
					&mockServiceAuthValidator{returnDID: syntax.DID(aggregatorDID)},
					&mockAggregatorChecker{aggregators: map[string]bool{aggregatorDID: true}})
				return serve(middleware.RequireAuth(okHandler), serviceJWT)
			},
			checkStatus: true,
			wantStatus:  http.StatusOK,
			success:     true,
		},
		{
			name: "oauth_require_auth_session_not_found",
			run: func(client *mockOAuthClient) int {
				middleware := NewOAuthAuthMiddleware(client, newMockOAuthStore())
				return serve(middleware.RequireAuth(okHandler), client.createTestToken(userDID, sessionID, time.Hour))
			},
			checkStatus: true,
			wantStatus:  http.StatusUnauthorized,
			wantLogType: "session_not_found",
		},
		{
			name: "dual_auth_oauth_did_mismatch",
			run: func(client *mockOAuthClient) int {
				middleware := NewDualAuthMiddleware(client, storeWithSession("did:plc:different"), &mockServiceAuthValidator{}, &mockAggregatorChecker{})
				return serve(middleware.RequireAuth(okHandler), client.createTestToken(userDID, sessionID, time.Hour))
			},
			checkStatus: true,
			wantStatus:  http.StatusUnauthorized,
			wantLogType: "did_mismatch",
		},
		{
			name: "oauth_require_auth_session_store_failure",
			run: func(client *mockOAuthClient) int {
				store := &authenticationFailureStore{failure: errors.New("database connection unavailable")}
				middleware := NewOAuthAuthMiddleware(client, store)
				return serve(middleware.RequireAuth(okHandler), client.createTestToken(userDID, sessionID, time.Hour))
			},
			checkStatus: true,
			wantStatus:  http.StatusServiceUnavailable,
		},
		{
			name: "dual_auth_api_key_token_refresh_unavailable",
			run: func(client *mockOAuthClient) int {
				validator := &mockAPIKeyValidator{
					aggregators:  map[string]string{apiKey: aggregatorDID},
					refreshError: fmt.Errorf("failed to refresh tokens: %w", covesoauth.ErrSessionBusy),
				}
				middleware := NewDualAuthMiddleware(client, newMockOAuthStore(), &mockServiceAuthValidator{}, &mockAggregatorChecker{}).WithAPIKeyValidator(validator)
				return serve(middleware.RequireAuth(okHandler), apiKey)
			},
			checkStatus: true,
			wantStatus:  http.StatusServiceUnavailable,
		},
		{
			name: "oauth_require_auth_unseal_failed",
			run: func(client *mockOAuthClient) int {
				middleware := NewOAuthAuthMiddleware(client, storeWithSession(userDID))
				return serve(middleware.RequireAuth(okHandler), "garbage-token!")
			},
			checkStatus: true,
			wantStatus:  http.StatusUnauthorized,
			wantLogType: "unseal_failed",
		},
		{
			name: "oauth_require_auth_invalid_did",
			run: func(client *mockOAuthClient) int {
				middleware := NewOAuthAuthMiddleware(client, storeWithSession(userDID))
				return serve(middleware.RequireAuth(okHandler), client.createTestToken("not-a-did", sessionID, time.Hour))
			},
			checkStatus: true,
			wantStatus:  http.StatusUnauthorized,
			wantLogType: "invalid_did",
		},
		{
			name: "oauth_require_auth_did_mismatch",
			run: func(client *mockOAuthClient) int {
				middleware := NewOAuthAuthMiddleware(client, storeWithSession("did:plc:different"))
				return serve(middleware.RequireAuth(okHandler), client.createTestToken(userDID, sessionID, time.Hour))
			},
			checkStatus: true,
			wantStatus:  http.StatusUnauthorized,
			wantLogType: "did_mismatch",
		},
		{
			name: "dual_auth_oauth_unseal_failed",
			run: func(client *mockOAuthClient) int {
				middleware := NewDualAuthMiddleware(client, storeWithSession(userDID), &mockServiceAuthValidator{}, &mockAggregatorChecker{})
				return serve(middleware.RequireAuth(okHandler), "garbage-token!")
			},
			checkStatus: true,
			wantStatus:  http.StatusUnauthorized,
			wantLogType: "unseal_failed",
		},
		{
			name: "dual_auth_oauth_invalid_did",
			run: func(client *mockOAuthClient) int {
				middleware := NewDualAuthMiddleware(client, storeWithSession(userDID), &mockServiceAuthValidator{}, &mockAggregatorChecker{})
				return serve(middleware.RequireAuth(okHandler), client.createTestToken("not-a-did", sessionID, time.Hour))
			},
			checkStatus: true,
			wantStatus:  http.StatusUnauthorized,
			wantLogType: "invalid_did",
		},
		{
			name: "dual_auth_service_jwt_invalid",
			run: func(client *mockOAuthClient) int {
				middleware := NewDualAuthMiddleware(client, newMockOAuthStore(), &mockServiceAuthValidator{shouldFail: true}, &mockAggregatorChecker{})
				return serve(middleware.RequireAuth(okHandler), serviceJWT)
			},
			checkStatus: true,
			wantStatus:  http.StatusUnauthorized,
			wantLogType: "service_jwt_invalid",
		},
		{
			name: "dual_auth_service_jwt_aggregator_check_failed",
			run: func(client *mockOAuthClient) int {
				middleware := NewDualAuthMiddleware(client, newMockOAuthStore(),
					&mockServiceAuthValidator{returnDID: syntax.DID(aggregatorDID)},
					&mockAggregatorChecker{shouldFail: true})
				return serve(middleware.RequireAuth(okHandler), serviceJWT)
			},
			checkStatus: true,
			wantStatus:  http.StatusUnauthorized,
			wantLogType: "aggregator_check_failed",
		},
		{
			name: "dual_auth_service_jwt_not_aggregator",
			run: func(client *mockOAuthClient) int {
				middleware := NewDualAuthMiddleware(client, newMockOAuthStore(),
					&mockServiceAuthValidator{returnDID: syntax.DID(aggregatorDID)},
					&mockAggregatorChecker{aggregators: map[string]bool{}})
				return serve(middleware.RequireAuth(okHandler), serviceJWT)
			},
			checkStatus: true,
			wantStatus:  http.StatusUnauthorized,
			wantLogType: "not_aggregator",
		},
		{
			name: "dual_auth_api_key_disabled",
			run: func(client *mockOAuthClient) int {
				middleware := NewDualAuthMiddleware(client, newMockOAuthStore(), &mockServiceAuthValidator{}, &mockAggregatorChecker{})
				return serve(middleware.RequireAuth(okHandler), apiKey)
			},
			checkStatus: true,
			wantStatus:  http.StatusUnauthorized,
			wantLogType: "api_key_disabled",
		},
		{
			name: "dual_auth_api_key_invalid",
			run: func(client *mockOAuthClient) int {
				validator := &mockAPIKeyValidator{shouldFail: true}
				middleware := NewDualAuthMiddleware(client, newMockOAuthStore(), &mockServiceAuthValidator{}, &mockAggregatorChecker{}).WithAPIKeyValidator(validator)
				return serve(middleware.RequireAuth(okHandler), apiKey)
			},
			checkStatus: true,
			wantStatus:  http.StatusUnauthorized,
			wantLogType: "api_key_invalid",
		},
		{
			name: "dual_auth_api_key_token_refresh_failed",
			run: func(client *mockOAuthClient) int {
				validator := &mockAPIKeyValidator{
					aggregators:  map[string]string{apiKey: aggregatorDID},
					refreshError: fmt.Errorf("%w: %w", aggregators.ErrOAuthSessionDead, covesoauth.ErrRefreshRejected),
				}
				middleware := NewDualAuthMiddleware(client, newMockOAuthStore(), &mockServiceAuthValidator{}, &mockAggregatorChecker{}).WithAPIKeyValidator(validator)
				return serve(middleware.RequireAuth(okHandler), apiKey)
			},
			checkStatus: true,
			wantStatus:  http.StatusUnauthorized,
			wantLogType: "token_refresh_failed",
		},
		{
			name: "getter_user_access_token_type_assertion",
			run: func(*mockOAuthClient) int {
				GetUserAccessToken(getterRequest(UserAccessToken))
				return 0
			},
			checkStatus: false, // getters write no HTTP response
		},
		{
			name: "getter_user_did_type_assertion",
			run: func(*mockOAuthClient) int {
				GetUserDID(getterRequest(UserDIDKey))
				return 0
			},
			checkStatus: false, // getters write no HTTP response
		},
		{
			name: "getter_authenticated_did_type_assertion",
			run: func(*mockOAuthClient) int {
				GetAuthenticatedDID(getterRequest(UserDIDKey).Context())
				return 0
			},
			checkStatus: false, // getters write no HTTP response
		},
		{
			name: "getter_is_aggregator_auth_type_assertion",
			run: func(*mockOAuthClient) int {
				IsAggregatorAuth(getterRequest(IsAggregatorAuthKey))
				return 0
			},
			checkStatus: false, // getters write no HTTP response
		},
		{
			name: "getter_auth_method_type_assertion",
			run: func(*mockOAuthClient) int {
				GetAuthMethod(getterRequest(AuthMethodKey))
				return 0
			},
			checkStatus: false, // getters write no HTTP response
		},
	} {
		t.Run(testcase.name, func(t *testing.T) {
			var logged bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(previous) })

			status := testcase.run(newMockOAuthClient())
			output := logged.String()

			if testcase.checkStatus && status != testcase.wantStatus {
				t.Errorf("status = %d, want %d", status, testcase.wantStatus)
			}
			if strings.Contains(output, clientIP) {
				t.Errorf("log contains client IP %q:\n%s", clientIP, output)
			}
			if strings.Contains(output, sessionID) {
				t.Errorf("log contains session ID %q:\n%s", sessionID, output)
			}
			if strings.Contains(output, secretLiteral) {
				t.Errorf("log contains stored value literal %q:\n%s", secretLiteral, output)
			}
			if testcase.wantLogType != "" && !strings.Contains(output, "type="+testcase.wantLogType+" ") {
				t.Errorf("log does not contain type=%s:\n%s", testcase.wantLogType, output)
			}
			if testcase.success && strings.Contains(output, "[AUTH_") {
				t.Errorf("successful authentication wrote an auth log line:\n%s", output)
			}
		})
	}
}

// failingResponseWriter records headers and status but fails every body write
// with the error net/http returns after a client disconnects, whose text names
// the peer address.
type failingResponseWriter struct {
	*httptest.ResponseRecorder
}

func (failingResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("write tcp 10.0.0.5:8081->203.0.113.77:4242: write: broken pipe")
}

// A failed error-response write logs a fixed message, never the write error's
// text, because that text carries the client's address.
func TestAuthenticationResponseWriteFailureLogsOmitClientAddress(t *testing.T) {
	const (
		clientIP      = "203.0.113.77"
		sessionID     = "session-literal-5d2c8e"
		userDID       = "did:plc:logprivacy"
		apiKey        = "ckapi_test1234567890123456789012345678"
		aggregatorDID = "did:plc:aggregator123"
	)

	okHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	for _, testcase := range []struct {
		name       string
		handler    func(client *mockOAuthClient) http.Handler
		bearer     func(client *mockOAuthClient) string
		wantStatus int
	}{
		{
			name: "auth_error_unauthorized",
			handler: func(client *mockOAuthClient) http.Handler {
				return NewOAuthAuthMiddleware(client, newMockOAuthStore()).RequireAuth(okHandler)
			},
			bearer: func(client *mockOAuthClient) string {
				return client.createTestToken(userDID, sessionID, time.Hour)
			},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name: "session_store_failure",
			handler: func(client *mockOAuthClient) http.Handler {
				store := &authenticationFailureStore{failure: errors.New("database connection unavailable")}
				return NewOAuthAuthMiddleware(client, store).RequireAuth(okHandler)
			},
			bearer: func(client *mockOAuthClient) string {
				return client.createTestToken(userDID, sessionID, time.Hour)
			},
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name: "token_refresh_unavailable",
			handler: func(client *mockOAuthClient) http.Handler {
				validator := &mockAPIKeyValidator{
					aggregators:  map[string]string{apiKey: aggregatorDID},
					refreshError: fmt.Errorf("failed to refresh tokens: %w", covesoauth.ErrSessionBusy),
				}
				return NewDualAuthMiddleware(client, newMockOAuthStore(), &mockServiceAuthValidator{}, &mockAggregatorChecker{}).
					WithAPIKeyValidator(validator).RequireAuth(okHandler)
			},
			bearer:     func(*mockOAuthClient) string { return apiKey },
			wantStatus: http.StatusServiceUnavailable,
		},
	} {
		t.Run(testcase.name, func(t *testing.T) {
			var logged bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(previous) })

			client := newMockOAuthClient()
			request := httptest.NewRequest(http.MethodGet, "/api/me", nil)
			request.Header.Set("Authorization", "Bearer "+testcase.bearer(client))
			response := failingResponseWriter{httptest.NewRecorder()}
			testcase.handler(client).ServeHTTP(response, request)
			output := logged.String()

			if response.Code != testcase.wantStatus {
				t.Errorf("status = %d, want %d", response.Code, testcase.wantStatus)
			}
			if !strings.Contains(output, "Failed to write") {
				t.Errorf("log does not contain the write-failure message:\n%s", output)
			}
			if strings.Contains(output, clientIP) {
				t.Errorf("log contains client IP %q:\n%s", clientIP, output)
			}
		})
	}
}
