package routes

import (
	"log/slog"
	"net/http"
	"sync"
	"time"

	"Coves/internal/api/handlers/adminreport"
	"Coves/internal/api/middleware"
	"Coves/internal/api/xrpc"
	"Coves/internal/core/adminreports"

	"github.com/go-chi/chi/v5"
)

// RegisterAdminReportRoutes registers admin report XRPC endpoints on the router
// Implements social.coves.admin.* lexicon endpoints for content reporting
// All endpoints require authentication and are rate limited
func RegisterAdminReportRoutes(r chi.Router, service adminreports.Service, authMiddleware *middleware.OAuthAuthMiddleware) {
	// Initialize handlers
	submitHandler := adminreport.NewSubmitHandler(service)

	// Create rate limiter for report submission
	// Allow 10 reports per minute per user to prevent abuse
	// This is intentionally restrictive since report submission is a sensitive operation
	reportRateLimiter := middleware.NewRateLimiter(10, time.Minute)

	// Procedure endpoints (POST) - require authentication and rate limiting
	// social.coves.admin.submitReport - submit a report for admin review
	r.With(
		reportRateLimiter.Middleware,
		authMiddleware.RequireAuth,
	).Post(
		"/xrpc/social.coves.admin.submitReport",
		submitHandler.HandleSubmit)
}

// RegisterCommunityReportQueueRoutes registers social.coves.community.listReports
// and social.coves.community.dismissReports. Both require an authenticated
// caller; the service decides community authority.
func RegisterCommunityReportQueueRoutes(r chi.Router, adminAuth *middleware.InstanceAdminMiddleware,
	service adminreport.CommunityQueueService, viewer adminreport.ReportSubjectViewer,
) {
	list := adminreport.NewListCommunityReportsHandler(service, viewer)
	dismiss := adminreport.NewDismissCommunityReportsHandler(service)
	authenticated := r.With(adminAuth.RequireAuthenticated)
	authenticated.Get("/xrpc/social.coves.community.listReports", list.HandleListReports)
	authenticated.Post("/xrpc/social.coves.community.dismissReports", dismiss.HandleDismissReports)
}

// RegisterAppealQueueRoutes registers social.coves.moderation.listAppeals and
// social.coves.moderation.denyAppeal for instance admins.
func RegisterAppealQueueRoutes(r chi.Router, adminAuth *middleware.InstanceAdminMiddleware,
	service adminreports.AppealQueueService, viewer adminreport.ReportSubjectViewer,
) {
	list := adminreport.NewListAppealsHandler(service, viewer)
	deny := adminreport.NewDenyAppealHandler(service)
	admin := r.With(adminAuth.RequireInstanceAdmin)
	admin.Get("/xrpc/social.coves.moderation.listAppeals", list.HandleListAppeals)
	admin.Post("/xrpc/social.coves.moderation.denyAppeal", deny.HandleDenyAppeal)
}

// RegisterCreateReportRoute registers com.atproto.moderation.createReport, the
// appeal intake. labelerValidators accept service JWTs issued for the
// instance's #atproto_labeler service audience.
func RegisterCreateReportRoute(r chi.Router, adminAuth *middleware.InstanceAdminMiddleware,
	service adminreports.Service, labelerValidators ...middleware.ServiceAuthValidator,
) {
	handler := adminreport.NewCreateReportHandler(service)
	// A PDS proxying appeals sends every one of its authors' requests from its
	// own address, so the address limit is set for a whole PDS's traffic. The
	// per-author budget is keyed by the authenticated DID and runs after
	// authentication.
	createReportAddressRateLimiter := middleware.NewNamedRateLimiter("createReport", 120, time.Minute)
	createReportAuthorRateLimiter := newPerDIDRateLimiter(10, time.Minute)
	r.With(
		createReportAddressRateLimiter.Middleware,
		adminAuth.RequireAuthenticatedWithServiceValidators(labelerValidators...),
		createReportAuthorRateLimiter.middleware,
	).Post("/xrpc/com.atproto.moderation.createReport", handler.HandleCreateReport)
}

// perDIDRateLimiter is a fixed-window limiter keyed by the authenticated DID.
// It must run after an authentication middleware that sets the DID; without
// one it refuses every request with a 500. Expired
// windows are dropped once per window, on the next request, so memory is
// bounded by the authors seen in about two windows.
type perDIDRateLimiter struct {
	windows   map[string]*didWindow
	nextSweep time.Time
	requests  int
	window    time.Duration
	mu        sync.Mutex
}

type didWindow struct {
	resetTime time.Time
	count     int
}

func newPerDIDRateLimiter(requests int, window time.Duration) *perDIDRateLimiter {
	return &perDIDRateLimiter{
		windows:  make(map[string]*didWindow),
		requests: requests,
		window:   window,
	}
}

func (l *perDIDRateLimiter) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		did := middleware.GetUserDID(r)
		if did == "" {
			// Authentication runs first and always sets the DID, so an empty
			// one means the chain is misordered. Refuse rather than let the
			// request through unlimited.
			slog.Error("per-DID rate limiter reached without an authenticated DID",
				slog.String("path", r.URL.Path))
			xrpc.WriteError(w, http.StatusInternalServerError, "InternalServerError", "Internal server error")
			return
		}
		if !l.allow(did, time.Now()) {
			slog.Warn("rate limit exceeded",
				slog.String("limiter", "createReportPerDID"),
				slog.String("did", did),
				slog.String("path", r.URL.Path),
				slog.Int("limit", l.requests),
				slog.Duration("window", l.window),
			)
			xrpc.WriteError(w, http.StatusTooManyRequests, "RateLimitExceeded",
				"Too many reports. Please try again later.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (l *perDIDRateLimiter) allow(did string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if now.After(l.nextSweep) {
		for key, entry := range l.windows {
			if now.After(entry.resetTime) {
				delete(l.windows, key)
			}
		}
		l.nextSweep = now.Add(l.window)
	}

	entry, exists := l.windows[did]
	if !exists || now.After(entry.resetTime) {
		l.windows[did] = &didWindow{count: 1, resetTime: now.Add(l.window)}
		return true
	}
	if entry.count < l.requests {
		entry.count++
		return true
	}
	return false
}

// RegisterCommunityAppealRoutes registers
// social.coves.community.appealContentLabel and
// social.coves.community.denyAppeal. An appeal takes a Coves session only,
// never a service JWT; a denial takes any authenticated caller, and the
// service decides community authority.
func RegisterCommunityAppealRoutes(r chi.Router, sessionAuth *middleware.OAuthAuthMiddleware,
	adminAuth *middleware.InstanceAdminMiddleware, service adminreports.Service, denials adminreport.CommunityAppealDenier,
) {
	appeal := adminreport.NewCommunityAppealHandler(service)
	deny := adminreport.NewCommunityDenyAppealHandler(denials)
	r.With(sessionAuth.RequireAuth).Post("/xrpc/social.coves.community.appealContentLabel", appeal.HandleAppealContentLabel)
	r.With(adminAuth.RequireAuthenticated).Post("/xrpc/social.coves.community.denyAppeal", deny.HandleDenyAppeal)
}
