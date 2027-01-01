// Package server builds the public API router (:8080) and the management
// router (:8081). Resource-Server auth enforcement is live: protected
// /api/v1/** returns 401 for unauthenticated requests.
package server

import (
	"bufio"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/felixge/httpsnoop"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/mutex-solutions/proxcloud/internal/health"
	"github.com/mutex-solutions/proxcloud/internal/observability"
	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/affiliate"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingcallback"
	"github.com/mutex-solutions/proxcloud/internal/platform/catalog"
	"github.com/mutex-solutions/proxcloud/internal/platform/feature"
	"github.com/mutex-solutions/proxcloud/internal/platform/job"
	"github.com/mutex-solutions/proxcloud/internal/platform/mcp"
	"github.com/mutex-solutions/proxcloud/internal/platform/order"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/projectinvite"
	"github.com/mutex-solutions/proxcloud/internal/platform/promotion"
	"github.com/mutex-solutions/proxcloud/internal/platform/sse"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Redact path credentials and any project bearer pasted in place of an ID, even on an unmatched route.
var tokenPaths = regexp.MustCompile(`(/(?:nocloud|download|console|metal/iso|metal/installed|(?:project|organization)-invites(?:/accept|/decline)?)/)[^/]+|pct_[^/]+`)

// redactPath is the path as the access log may show it.
func redactPath(p string) string {
	if strings.Contains(p, "/vault/") || strings.HasSuffix(p, "/vault") {
		return "/vault"
	}
	if prefix, _, ok := strings.Cut(p, "/cloud/creates/"); ok {
		p = prefix + "/cloud/creates/REDACTED"
	}
	return tokenPaths.ReplaceAllString(p, "${1}REDACTED")
}

// requestLogger emits one structured access-log line per request (method, path, status, latency,
// response bytes, request id) so the app's own traffic is visible in the logs — otherwise only
// startup and explicit domain events are logged and successful requests leave no trace.
func requestLogger(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			m := observability.Current()
			via := "http"
			dispatch := auth.IsMCPDispatch(r.Context())
			if dispatch {
				via = "mcp"
			} else if m != nil {
				m.InFlight(1)
				defer m.InFlight(-1)
			}
			var span trace.Span
			ctx := r.Context()
			if dispatch {
				// Internal dispatch keeps the actual /mcp parent, never a caller header.
				ctx, span = observability.Start(ctx, "MCP dispatch", trace.WithSpanKind(trace.SpanKindInternal))
			} else {
				ctx, span = observability.Start(ctx, "API request", trace.WithNewRoot(), trace.WithSpanKind(trace.SpanKindServer))
			}
			if span.SpanContext().IsValid() {
				r = r.WithContext(ctx)
			}
			var traceID string
			finish := func(status int) {
				if !span.IsRecording() {
					return
				}
				method, route := observability.HTTPMethod(r.Method), requestRoute(r)
				if status == 0 {
					status = http.StatusOK
				}
				span.SetName(method + " " + route)
				span.SetAttributes(attribute.String("http.request.method", method), attribute.String("http.route", route),
					attribute.Int("http.response.status_code", status))
				if status >= 500 {
					span.SetStatus(codes.Error, "")
				}
				span.End()
			}
			if span.IsRecording() {
				traceID = span.SpanContext().TraceID().String()
				// Wrap beneath Chi so implicit headers from Write, Flush and ReadFrom
				// pass the same hook. Keep all optional writer interfaces intact.
				w = httpsnoop.Wrap(w, httpsnoop.Hooks{
					WriteHeader: func(write httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
						return func(status int) {
							write(status)
							if status == http.StatusSwitchingProtocols || status >= 200 && eventStream(w) {
								finish(status)
							}
						}
					},
					// ReverseProxy writes the 101 directly to the hijacked connection.
					Hijack: func(hijack httpsnoop.HijackFunc) httpsnoop.HijackFunc {
						return func() (net.Conn, *bufio.ReadWriter, error) {
							conn, rw, err := hijack()
							if err == nil {
								finish(http.StatusSwitchingProtocols)
							}
							return conn, rw, err
						}
					},
				})
			}
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			defer func() {
				finish(ww.Status())
				if m != nil {
					m.ObserveHTTP(r.Method, requestRoute(r), ww.Status(), via, time.Since(start), eventStream(ww))
				}
				path := redactPath(r.URL.Path)
				fields := []any{"path", path, "status", ww.Status()}
				if path != "/vault" {
					// Vault logs omit caller-supplied request IDs and value lengths.
					fields = []any{"method", r.Method, "path", path, "status", ww.Status(), "bytes", ww.BytesWritten(),
						"ms", time.Since(start).Milliseconds(), "reqid", middleware.GetReqID(r.Context())}
				}
				if traceID != "" {
					fields = append(fields, "traceId", traceID)
				}
				log.Info("request", fields...)
			}()
			next.ServeHTTP(ww, r)
		})
	}
}

func requestRoute(r *http.Request) string {
	rc := chi.RouteContext(r.Context())
	route := rc.RoutePattern()
	// Chi clears the wildcard when entering a mount. With no matching child,
	// only the mount remains; a real wildcard handler keeps its value.
	if route == "" || strings.HasSuffix(route, "/*") && rc.URLParam("*") == "" {
		return "none"
	}
	return route
}

func eventStream(w http.ResponseWriter) bool {
	media, _, _ := strings.Cut(w.Header().Get("Content-Type"), ";")
	return strings.EqualFold(strings.TrimSpace(media), "text/event-stream")
}

// exposeRequestID returns the request id as a response header, so httpx.WriteError can log an
// internal error against it and a user can quote it.
func exposeRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(httpx.RequestIDHeader, middleware.GetReqID(r.Context()))
		next.ServeHTTP(w, r)
	})
}

// apiLevelHeader is on every answer to an authenticated caller. The level is one number for what the API can do: it
// goes up by one with each change a client can depend on (docs/api.md, "API level", lists them) and never down, so a
// client checks "at least N" once instead of guessing from a release name, which a project token cannot read.
const (
	apiLevelHeader = "X-Proxcloud-Api-Level"
	apiLevel       = "12"
)

// exposeAPILevel sets apiLevelHeader for a caller the authenticator let through as somebody. It runs after
// authentication: an anonymous caller, and one whose credential was refused there, learn nothing.
func exposeAPILevel(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if principalKey(r) != "" {
			w.Header().Set(apiLevelHeader, apiLevel)
		}
		next.ServeHTTP(w, r)
	})
}

// corsMiddleware allows the browser FE origins (the UI + admin SPAs, which are served from
// different subdomains than the api) to call the api cross-origin. The SPAs run on separate
// subdomains from the api, so cross-origin support is required. Credentialed (Bearer) → echo
// the specific Origin, never "*".
// Preflight OPTIONS is answered here (204) BEFORE auth enforcement so it never 401/405s.
func corsMiddleware(allowedOrigins []string) func(http.Handler) http.Handler {
	allowed := map[string]bool{}
	for _, o := range allowedOrigins {
		if o = strings.TrimRight(strings.TrimSpace(o), "/"); o != "" {
			allowed[o] = true
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			if origin != "" && allowed[origin] {
				h := w.Header()
				h.Set("Access-Control-Allow-Origin", origin)
				h.Add("Vary", "Origin")
				h.Set("Access-Control-Allow-Credentials", "true")
				h.Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, DELETE, PATCH, OPTIONS")
				if req := r.Header.Get("Access-Control-Request-Headers"); req != "" {
					h.Set("Access-Control-Allow-Headers", req)
				} else {
					h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, X-Requested-With")
				}
				h.Set("Access-Control-Max-Age", "3600")
				// A browser hides every answer header outside the CORS safelist from a script on another
				// origin. The consoles read Retry-After (a 409 for an Idempotency-Key that still runs).
				h.Set("Access-Control-Expose-Headers", "Retry-After, Idempotency-Replayed, Upload-Offset")
			}
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// AppRouter is the public API on :8080.
func AppRouter(log *slog.Logger, corsOrigins []string, authn *auth.Authenticator, acct *account.Handler, orgH *org.Handler, roleH *org.RoleHandler, orgAuditH *org.AuditHandler, billingH *org.BillingHandler, billingCfgH *billing.ConfigHandler, projectH *project.Handler, pcfgH *platformconfig.Handler, featureH *feature.Handler, promotionH *promotion.Handler, affiliateH *affiliate.Handler, catalogH *catalog.Handler, orderH *order.Handler, inviteH *projectinvite.Handler, adminH *admin.Handler, adminAPIH *adminapi.Handler, sseH *sse.Handler, jobH *job.Handler, mcpH *mcp.Handler, ssoH *sso.Handler, limits ...Limits) http.Handler {
	var lim Limits
	if len(limits) > 0 {
		lim = limits[0]
	}
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(exposeRequestID)
	r.Use(requestLogger(log)) // access log: method/path/status/latency per request (JSON, one line each)
	r.Use(middleware.Recoverer)
	r.Use(corsMiddleware(corsOrigins)) // CORS + preflight, BEFORE auth (preflight must not 401)
	r.Use(bodyLimit(lim.MaxBodyBytes)) // body cap, BEFORE auth (a signed request's body is read to verify it)
	r.Use(authn.Enforce)               // 401 for unauthenticated protected paths
	r.Use(exposeAPILevel)              // after auth: only for an authenticated caller
	if lim.WriteRatePerMinute > 0 {
		r.Use(writeRateLimit(newWriteLimiter(lim.WriteRatePerMinute, lim.WriteBurst))) // after auth: per principal
	}

	// 404/405 carry the response envelope (for public unmatched paths).
	r.NotFound(httpx.NotFoundHandler())
	r.MethodNotAllowed(httpx.MethodNotAllowedHandler())

	// Ingress prefixes routed to proxcloud-api. /.well-known + /oauth2/* belong to
	// Keycloak, not served here.
	r.Route("/api/v1", func(r chi.Router) {
		acct.Routes(r)        // account/user slice
		orgH.Routes(r)        // organization slice
		roleH.Routes(r)       // custom org roles slice
		orgAuditH.Routes(r)   // org audit log
		billingH.Routes(r)    // billing-profile read (BillingSummary)
		billingCfgH.Routes(r) // billing-configuration read (public config)
		projectH.Routes(r)    // project slice
		pcfgH.Routes(r)       // platform configuration (public read, whitelisted)
		featureH.Routes(r)    // feature flags
		promotionH.Routes(r)  // promotion (deposit config)
		affiliateH.Routes(r)  // affiliate (cfy check + project config/log)
		catalogH.Routes(r)    // cloud catalog config (flavor-categories + image groups)
		orderH.Routes(r)      // order by-id (404 under seed; happy path when orders exist)
		inviteH.Routes(r)     // project-invite by-token (empty {} under seed)
		adminH.Routes(r)      // /admin/** surface (admin-permission gated)
		sseH.Routes(r)        // SSE real-time stream (/events/{projectId}); source connected later
		// operator job triggers (/admin/job/*; admin credential, see pkg/auth), in the operator's audit log as adminH's own
		jobH.Routes(r.With(adminH.Audit))
		if ssoH != nil {
			ssoH.Routes(r) // per-organization SSO
		}
	})
	// Public Admin API: SigV4 (hmac_keys) or the admin-api OIDC realm.
	r.Route("/admin-api/v1", adminAPIH.Routes)
	// E2B-compatible sandbox API (X-API-Key = a project sandbox API key; public in pkg/auth).
	r.Route("/e2b", projectH.E2BRoutes)

	// OpenAPI 3.1 document of the customer API (public).
	r.Get("/openapi.json", serveOpenAPI)
	// Liveness target for the management probe (public, static).
	r.Get("/livez", livez)

	// MCP endpoint (/mcp) + RFC 9728 resource metadata. The mcp handler does its
	// own dual-scheme gate (both paths are public-listed for Enforce); tool calls
	// dispatch back through this router, so wire it as the dispatch root.
	if mcpH != nil {
		mcpH.Routes(r)
		mcpH.SetRoot(r)
	}

	return r
}

// MgmtRouter serves Actuator-compatible health on :8081 + a build/debug probe.
func MgmtRouter(h *health.Handler, jobsDebug map[string]http.HandlerFunc, billingCB *billingcallback.Handler, authn *auth.Authenticator, adminH *admin.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /actuator/health", h.Liveness)
	// Callbacks the billing service invokes to make proxcloud suspend/resume clouds, activate
	// projects or send mail. Mounted here rather than on the API port because they are
	// service-to-service and can pause a customer's fleet; nil (no token configured) mounts nothing.
	billingCB.Routes(mux)
	// Only PROXCLOUD_JOBS_DEBUG_TRIGGERS mounts these development triggers.
	operatorJobs := map[string]string{
		"run-project-deletion": "admin:project:delete",
		"run-network-peerings": "admin:service:manage",
	}
	for name, fn := range jobsDebug {
		var handler http.Handler = fn
		if permission := operatorJobs[name]; permission != "" {
			// This port can mint an Admin API key. Require a signed-in operator instead.
			handler = http.MaxBytesHandler(authn.Enforce(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rc := httpx.RC(r.Context())
				if rc == nil || rc.Sub == "" || rc.PAT || rc.SigV4KeyID != "" {
					httpx.WriteError(w, httpx.Forbidden("An operator session is required"))
					return
				}
				if adminH.Require(w, r, permission) {
					fn(w, r)
				}
			})), 0)
		}
		mux.Handle("POST /debug/"+name, handler)
	}
	mux.HandleFunc("GET /actuator/health/readiness", h.Readiness)
	mux.HandleFunc("GET /actuator/info", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"app":"proxcloud-api","impl":"go"}`))
	})
	// Build/debug probe (mgmt port, not the protected /api/v1 surface).
	mux.HandleFunc("GET /__build", func(w http.ResponseWriter, r *http.Request) {
		httpx.OK(w, map[string]any{
			"service": "proxcloud-api (go)",
		})
	})
	return mux
}
