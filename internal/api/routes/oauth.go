package routes

import (
	"net/http"
	"strings"
	"time"

	"Coves/internal/api/middleware"
	"Coves/internal/atproto/oauth"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
)

// RegisterOAuthRoutes registers OAuth-related endpoints on the router with dedicated rate limiting
// OAuth endpoints have stricter rate limits to prevent:
// - Credential stuffing attacks on login endpoints
// - OAuth state exhaustion
// - Refresh token abuse
func RegisterOAuthRoutes(r chi.Router, handler *oauth.OAuthHandler, allowedOrigins []string) {
	// Create stricter rate limiters for OAuth endpoints
	// Login endpoints: 10 req/min per IP (credential stuffing protection)
	loginLimiter := middleware.NewRateLimiter(10, 1*time.Minute)

	// Refresh endpoint: 20 req/min per IP (slightly higher for legitimate token refresh)
	refreshLimiter := middleware.NewRateLimiter(20, 1*time.Minute)

	// Logout endpoint: 10 req/min per IP
	logoutLimiter := middleware.NewRateLimiter(10, 1*time.Minute)

	// OAuth metadata endpoints - public, no extra rate limiting (use global limit)
	// Serve at root /oauth-client-metadata.json so OAuth screens show clean brand domain
	r.Get("/oauth-client-metadata.json", handler.HandleClientMetadata)
	r.Get("/oauth-client-keys.json", handler.HandleClientJWKS)
	r.Get("/.well-known/oauth-protected-resource", handler.HandleProtectedResourceMetadata)

	// OAuth flow endpoints - stricter rate limiting for authentication attempts
	r.With(loginLimiter.Middleware).Get("/oauth/login", handler.HandleLogin)
	r.With(loginLimiter.Middleware).Get("/oauth/mobile/login", handler.HandleMobileLogin)

	// OAuth callback - needs CORS for potential cross-origin redirects from PDS
	// Use login limiter since callback completes the authentication flow
	r.With(corsMiddleware(allowedOrigins), privateNoStore, loginLimiter.Middleware).Get("/oauth/callback", handler.HandleCallback)

	// Saves Settings. Keep the router's own 404 and 405 answers private too.
	savesLimiter := middleware.NewRateLimiter(20, 1*time.Minute)
	r.Route("/oauth/authorize", func(authorize chi.Router) {
		authorize.Use(privateNoStore, savesLimiter.Middleware)
		authorize.Get("/", handler.HandleAuthorizationDisclosure)
		authorize.Get("/retention", handler.HandleSavesRetention)
	})

	// Session management - dedicated rate limits
	r.With(logoutLimiter.Middleware).Post("/oauth/logout", handler.HandleLogout)
	r.With(refreshLimiter.Middleware).Post("/oauth/refresh", handler.HandleRefresh)

	// Mobile code exchange: called by the native app only, so no CORS. Its own
	// 20 req/min per IP bucket, separate from refresh.
	mobileTokenLimiter := middleware.NewRateLimiter(20, 1*time.Minute)
	r.With(mobileTokenLimiter.Middleware).Post("/oauth/mobile/token", handler.HandleMobileToken)
}

// privateNoStore marks auth responses, including errors, private and uncacheable.
func privateNoStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		next.ServeHTTP(w, r)
	})
}

const (
	GetSavedPath       = "/xrpc/social.coves.actor.getSaved"
	CreateBookmarkPath = "/xrpc/social.coves.feed.bookmark.create"
	DeleteBookmarkPath = "/xrpc/social.coves.feed.bookmark.delete"
)

// PrivateAuthResponses marks OAuth and saved-state responses private, no-store. Mount
// it ahead of routing and the global limiter, so their 404, 405 and 429
// answers carry the policy as well as the handlers' own responses.
func PrivateAuthResponses(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch path := r.URL.Path; {
		case strings.HasPrefix(path, "/oauth/"), path == GetSavedPath, path == CreateBookmarkPath, path == DeleteBookmarkPath,
			path == "/xrpc/social.coves.actor.getPosts",
			path == "/xrpc/social.coves.actor.getComments",
			path == "/xrpc/social.coves.actor.getLikes",
			path == "/xrpc/social.coves.community.comment.getComments",
			path == "/xrpc/social.coves.feed.searchComments",
			path == "/xrpc/social.coves.feed.searchPosts",
			path == "/xrpc/social.coves.community.post.get",
			path == "/xrpc/social.coves.feed.getFeed",
			path == "/xrpc/social.coves.feed.getTimeline",
			path == "/xrpc/social.coves.feed.getDiscover",
			path == "/xrpc/social.coves.communityFeed.getCommunity":
			w.Header().Set("Cache-Control", "private, no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// corsMiddleware creates a CORS middleware for OAuth callback with specific allowed origins
func corsMiddleware(allowedOrigins []string) func(next http.Handler) http.Handler {
	return cors.Handler(cors.Options{
		AllowedOrigins: allowedOrigins, // Only allow specific origins for OAuth callback
		AllowedMethods: []string{"GET", "POST", "OPTIONS"},
		AllowedHeaders: []string{
			"Accept",
			"Authorization",
			"Content-Type",
			"X-CSRF-Token",
		},
		ExposedHeaders:   []string{"Link"},
		AllowCredentials: true,
		MaxAge:           300, // 5 minutes
	})
}
