package routes

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"Coves/internal/api/handlers/user"
	"Coves/internal/api/middleware"
	"Coves/internal/api/reqbody"
	"Coves/internal/api/xrpc"
	"Coves/internal/core/blobs"
	"Coves/internal/core/media"
	"Coves/internal/core/userblocks"
	"Coves/internal/core/users"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/go-chi/chi/v5"
)

// UserHandler handles user-related XRPC endpoints
type UserHandler struct {
	userService   users.UserService
	userBlockRepo userblocks.Repository // Optional: for hydrating viewer.blocking on profiles
}

// NewUserHandler creates a new user handler
func NewUserHandler(userService users.UserService) *UserHandler {
	return &UserHandler{
		userService: userService,
	}
}

// SetUserBlockRepo sets the user block repository for profile viewer state hydration.
// When set, GetProfile will include viewer.blocking in the response for authenticated viewers.
func (h *UserHandler) SetUserBlockRepo(repo userblocks.Repository) {
	h.userBlockRepo = repo
}

// UserRouteOptions contains optional configuration for user routes.
// Use this to inject test dependencies like custom PDS client factories.
type UserRouteOptions struct {
	// PDSClientFactory overrides the default OAuth-based PDS client creation.
	// If nil, uses OAuth with DPoP (production behavior).
	// Set this in E2E tests to use password-based authentication.
	PDSClientFactory user.PDSClientFactory

	// UserBlockRepo provides access to user block data for profile viewer state hydration.
	// When set, GetProfile includes viewer.blocking in the response for authenticated viewers.
	UserBlockRepo userblocks.Repository

	// ProfileRevGate is advanced to the commit rev of each profile the profile
	// write handlers write through, so Jetstream skips older revs of it.
	ProfileRevGate user.ProfileRevGate

	// MediaPipeline is required for profile image uploads.
	MediaPipeline *media.Pipeline

	// BlueskyProfileImagePreviewSource selects where getBlueskyProfileImport
	// points image preview URLs. The zero value is the Bluesky CDN.
	BlueskyProfileImagePreviewSource blobs.BlueskyProfileImagePreviewSource

	// VerifiedMethods, when set, adds verifiedMethods to /api/me.
	VerifiedMethods user.VerifiedMethodsReader

	// ProfileRecordRemover, when set, removes the user's bare Coves profile
	// record through their OAuth session before deleteAccount erases them.
	ProfileRecordRemover func(ctx context.Context, did, sessionID string)
}

// RegisterUserRoutesWithOptions registers user-related XRPC endpoints with optional configuration.
// Use opts to inject test dependencies like custom PDS client factories.
func RegisterUserRoutesWithOptions(r chi.Router, service users.UserService, authMiddleware *middleware.OAuthAuthMiddleware, oauthClient *oauth.ClientApp, opts *UserRouteOptions) {
	h := NewUserHandler(service)

	// Wire optional dependencies from options
	if opts != nil && opts.UserBlockRepo != nil {
		h.SetUserBlockRepo(opts.UserBlockRepo)
	}

	// /api/me - returns the authenticated user's own profile (cookie or Bearer)
	var meOptions []user.MeHandlerOption
	if opts != nil && opts.VerifiedMethods != nil {
		meOptions = append(meOptions, user.WithVerifiedMethods(opts.VerifiedMethods))
	}
	meHandler := user.NewMeHandler(service, meOptions...)
	r.With(authMiddleware.RequireAuth).Get("/api/me", meHandler.HandleMe)

	// social.coves.actor.getProfile - query endpoint (public, OptionalAuth for viewer state)
	r.With(authMiddleware.OptionalAuth).Get("/xrpc/social.coves.actor.getProfile", h.GetProfile)

	// com.atproto.identity.resolveHandle - query endpoint (public, unauthenticated).
	// Part of the atProto identity contract rather than social.coves.*, so it
	// carries no auth middleware and no dedicated rate limiter.
	resolveHandleHandler := user.NewResolveHandleHandler(service)
	r.Get("/xrpc/com.atproto.identity.resolveHandle", resolveHandleHandler.HandleResolveHandle)

	// social.coves.actor.signup - procedure endpoint (public)
	r.Post("/xrpc/social.coves.actor.signup", h.Signup)

	// social.coves.actor.createAccount - creates an account on this instance's
	// PDS behind a Turnstile check. NOT a published atProto lexicon; internal
	// call between the AppView and a first-party Coves client. Each call can
	// create a PDS account and send an email, so it is rate-limited 5/min per
	// client on top of the global 100/min limit.
	createAccountLimiter := middleware.NewNamedRateLimiter("createAccount", 5, 1*time.Minute)
	createAccountHandler := user.NewCreateAccountHandler(service)
	r.With(createAccountLimiter.Middleware).Post(
		"/xrpc/social.coves.actor.createAccount",
		createAccountHandler.HandleCreateAccount,
	)

	// social.coves.actor.deleteAccount - procedure endpoint (authenticated)
	// Deletes the authenticated user's account from the Coves AppView.
	// This ONLY deletes AppView indexed data, NOT the user's atProto identity on their PDS.
	var deleteOptions []user.DeleteHandlerOption
	if opts != nil && opts.ProfileRecordRemover != nil {
		deleteOptions = append(deleteOptions, user.WithProfileRecordRemover(opts.ProfileRecordRemover))
	}
	deleteHandler := user.NewDeleteHandler(service, deleteOptions...)
	r.With(authMiddleware.RequireAuth).Post("/xrpc/social.coves.actor.deleteAccount", deleteHandler.HandleDeleteAccount)

	// social.coves.actor.updateProfile - procedure endpoint (authenticated)
	// Updates the authenticated user's profile on their PDS (avatar, banner, displayName, description).
	// This writes to the user's PDS and through to the users table, so the user's next read
	// sees the change, and advances the rev gate so the Jetstream consumer skips the record as applied.
	var updateProfileHandler *user.UpdateProfileHandler
	var mediaPipeline *media.Pipeline
	if opts != nil {
		mediaPipeline = opts.MediaPipeline
	}
	if opts != nil && opts.PDSClientFactory != nil {
		// Use custom factory (for E2E tests with password auth)
		updateProfileHandler = user.NewUpdateProfileHandlerWithFactory(opts.PDSClientFactory, mediaPipeline)
	} else {
		// Use OAuth client for DPoP-authenticated PDS requests (production)
		updateProfileHandler = user.NewUpdateProfileHandler(oauthClient, mediaPipeline)
	}
	updateProfileHandler.WithProfileIndexer(service)
	if opts != nil && opts.ProfileRevGate != nil {
		updateProfileHandler.WithProfileRevGate(opts.ProfileRevGate)
	}
	r.With(authMiddleware.RequireAuth).Post("/xrpc/social.coves.actor.updateProfile", updateProfileHandler.ServeHTTP)

	// social.coves.actor.importBlueskyProfile - procedure endpoint (authenticated)
	// Copies requested fields of the user's app.bsky.actor.profile record onto
	// their Coves profile through the same PDS client and write-through as
	// updateProfile, then records the import offer as dismissed.
	var importBlueskyProfileHandler *user.ImportBlueskyProfileHandler
	if opts != nil && opts.PDSClientFactory != nil {
		importBlueskyProfileHandler = user.NewImportBlueskyProfileHandlerWithFactory(opts.PDSClientFactory, service)
	} else {
		importBlueskyProfileHandler = user.NewImportBlueskyProfileHandler(oauthClient, service)
	}
	importBlueskyProfileHandler.WithProfileIndexer(service)
	if opts != nil && opts.ProfileRevGate != nil {
		importBlueskyProfileHandler.WithProfileRevGate(opts.ProfileRevGate)
	}
	r.With(authMiddleware.RequireAuth).Post("/xrpc/social.coves.actor.importBlueskyProfile", importBlueskyProfileHandler.ServeHTTP)

	// social.coves.actor.dismissBlueskyProfileImport - procedure endpoint (authenticated)
	dismissBlueskyProfileImportHandler := user.NewDismissBlueskyProfileImportHandler(service)
	r.With(authMiddleware.RequireAuth).Post("/xrpc/social.coves.actor.dismissBlueskyProfileImport", dismissBlueskyProfileImportHandler.ServeHTTP)

	// social.coves.actor.getBlueskyProfileImport - query endpoint (authenticated)
	// Reports which Bluesky profile fields could be imported and the offer status.
	var getBlueskyProfileImportHandler *user.GetBlueskyProfileImportHandler
	if opts != nil && opts.PDSClientFactory != nil {
		getBlueskyProfileImportHandler = user.NewGetBlueskyProfileImportHandlerWithFactory(opts.PDSClientFactory, service)
	} else {
		getBlueskyProfileImportHandler = user.NewGetBlueskyProfileImportHandler(oauthClient, service)
	}
	if opts != nil {
		getBlueskyProfileImportHandler.WithImagePreviewSource(opts.BlueskyProfileImagePreviewSource)
	}
	r.With(authMiddleware.RequireAuth).Get("/xrpc/social.coves.actor.getBlueskyProfileImport", getBlueskyProfileImportHandler.ServeHTTP)

	// social.coves.actor.getFirstSignIn - query endpoint (authenticated)
	// Reports whether the first-sign-in flow is shown to the signed-in user.
	getFirstSignInHandler := user.NewGetFirstSignInHandler(service)
	r.With(authMiddleware.RequireAuth).Get("/xrpc/social.coves.actor.getFirstSignIn", getFirstSignInHandler.ServeHTTP)

	// social.coves.actor.dismissFirstSignIn - procedure endpoint (authenticated)
	// Records that the signed-in user completed or skipped the flow.
	dismissFirstSignInHandler := user.NewDismissFirstSignInHandler(service)
	r.With(authMiddleware.RequireAuth).Post("/xrpc/social.coves.actor.dismissFirstSignIn", dismissFirstSignInHandler.ServeHTTP)
}

// GetProfile handles social.coves.actor.getProfile
// Query endpoint that retrieves a user profile by DID or handle
// Returns profileViewDetailed with stats per lexicon specification
func (h *UserHandler) GetProfile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Get actor parameter (DID, handle, or a bridged user's name@host)
	actor := r.URL.Query().Get("actor")
	if actor == "" {
		writeXRPCError(w, "InvalidRequest", "actor parameter is required", http.StatusBadRequest)
		return
	}

	// Resolve actor to DID. A DID needs no lookup. Only an actually-absent
	// user is a 404. Reporting a DNS outage or a broken PLC directory as "user
	// not found" tells the caller their handle is wrong and hides the outage
	// from anyone watching 5xx.
	did := actor
	if !strings.HasPrefix(actor, "did:") {
		resolvedDID, err := h.userService.ResolveActorIdentifierToDID(ctx, actor)
		if err != nil {
			var invalidHandle *users.InvalidHandleError
			switch {
			case errors.Is(err, users.ErrAmbiguousUser):
				writeXRPCError(w, "AmbiguousActor",
					"More than one user matches this name and host; address them by DID or handle instead",
					http.StatusConflict)
			case errors.Is(err, users.ErrUserNotFound):
				writeXRPCError(w, "ProfileNotFound", "user not found", http.StatusNotFound)
			case errors.As(err, &invalidHandle):
				writeXRPCError(w, "InvalidRequest", "actor is not a valid handle, DID, or name@host", http.StatusBadRequest)
			default:
				log.Printf("Failed to resolve actor %s: %v", actor, err)
				writeXRPCError(w, "InternalError", "failed to resolve actor", http.StatusInternalServerError)
			}
			return
		}
		did = resolvedDID
	}

	// Get the profile with stats as this viewer sees it
	viewerDID := middleware.GetUserDID(r)
	profile, err := h.userService.GetProfileForViewer(ctx, did, viewerDID)
	if err != nil {
		if errors.Is(err, users.ErrUserNotFound) {
			writeXRPCError(w, "ProfileNotFound", "user not found", http.StatusNotFound)
			return
		}
		log.Printf("Failed to get profile for %s: %v", did, err)
		writeXRPCError(w, "InternalError", "failed to get profile", http.StatusInternalServerError)
		return
	}

	// Hydrate viewer state (blocking) when authenticated
	if viewerDID != "" && viewerDID != did && h.userBlockRepo != nil {
		block, blockErr := h.userBlockRepo.GetBlock(ctx, viewerDID, did)
		if blockErr == nil && block != nil {
			profile.Viewer = &users.ProfileViewerState{
				Blocking: &block.RecordURI,
			}
		} else if blockErr != nil && !userblocks.IsNotFound(blockErr) {
			// Log unexpected DB errors (connection timeout, pool exhaustion, etc.)
			// but don't fail the profile request — viewer.blocking is best-effort
			log.Printf("WARNING: failed to check block state for viewer %s on profile %s: %v", viewerDID, did, blockErr)
		}
	}

	// Marshal to bytes first to avoid partial writes on encoding errors
	responseBytes, err := json.Marshal(profile)
	if err != nil {
		log.Printf("Failed to marshal profile response: %v", err)
		writeXRPCError(w, "InternalError", "failed to encode response", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(responseBytes); err != nil {
		log.Printf("Failed to write response: %v", err)
	}
}

// writeXRPCError writes a standardized XRPC error response.
//
// Argument order differs from xrpc.WriteError to match this file's existing
// call sites.
func writeXRPCError(w http.ResponseWriter, errorName, message string, statusCode int) {
	xrpc.WriteError(w, statusCode, errorName, message)
}

// Signup handles social.coves.actor.signup
// Procedure endpoint that registers a new account on the Coves instance
func (h *UserHandler) Signup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Parse request body. Signup is unauthenticated, so this cap is the
	// tightest bound between a bot and a giant allocation (the router-wide
	// backstop and rate limiter sit above it).
	var req users.RegisterAccountRequest
	if !xrpc.DecodeJSON(w, r, reqbody.LimitTiny, &req) {
		return
	}

	// Call service to register account
	resp, err := h.userService.RegisterAccount(ctx, req)
	if err != nil {
		// Map service errors to lexicon error types with proper HTTP status codes
		respondWithLexiconError(w, err)
		return
	}

	// Return response matching lexicon output schema
	response := map[string]interface{}{
		"did":        resp.DID,
		"handle":     resp.Handle,
		"accessJwt":  resp.AccessJwt,
		"refreshJwt": resp.RefreshJwt,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("Failed to encode response: %v", err)
	}
}

// respondWithLexiconError maps domain errors to lexicon error types and HTTP status codes
// Error names match the lexicon definition in social.coves.actor.signup
func respondWithLexiconError(w http.ResponseWriter, err error) {
	var (
		statusCode int
		errorName  string
		message    string
	)

	// Map domain errors to lexicon error types
	var invalidHandleErr *users.InvalidHandleError
	var handleNotAvailableErr *users.HandleNotAvailableError
	var invalidInviteCodeErr *users.InvalidInviteCodeError
	var invalidEmailErr *users.InvalidEmailError
	var weakPasswordErr *users.WeakPasswordError
	var pdsErr *users.PDSError

	switch {
	case errors.As(err, &invalidHandleErr):
		statusCode = http.StatusBadRequest
		errorName = "InvalidHandle"
		message = invalidHandleErr.Error()

	case errors.As(err, &handleNotAvailableErr):
		statusCode = http.StatusBadRequest
		errorName = "HandleNotAvailable"
		message = handleNotAvailableErr.Error()

	case errors.As(err, &invalidInviteCodeErr):
		statusCode = http.StatusBadRequest
		errorName = "InvalidInviteCode"
		message = invalidInviteCodeErr.Error()

	case errors.As(err, &invalidEmailErr):
		statusCode = http.StatusBadRequest
		errorName = "InvalidEmail"
		message = invalidEmailErr.Error()

	case errors.As(err, &weakPasswordErr):
		statusCode = http.StatusBadRequest
		errorName = "WeakPassword"
		message = weakPasswordErr.Error()

	case errors.As(err, &pdsErr):
		// PDS errors get mapped based on status code
		statusCode = pdsErr.StatusCode
		errorName = "PDSError"
		message = pdsErr.Message

	default:
		// Generic error handling (avoid leaking internal details). The service's
		// errors carry no email or password (PDS answers are redacted before
		// they are wrapped), so the error is safe to log.
		slog.Error("signup: unexpected error", slog.String("error", err.Error()))
		statusCode = http.StatusInternalServerError
		errorName = "InternalServerError"
		message = "An error occurred while processing your request"
	}

	// XRPC error response format
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"error":   errorName,
		"message": message,
	}); err != nil {
		log.Printf("Failed to encode error response: %v", err)
	}
}
