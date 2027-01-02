package auth

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// This form can never be a pk.sk or a JWT. Older servers have neither a verifier nor a table for it.
var projectTokenRe = regexp.MustCompile(`^pct_[0-9a-f]{40}$`)

// ProjectMetricsTimeout bounds the authenticated reads of a project scrape, including token lookup.
const ProjectMetricsTimeout = 5 * time.Second

// ProjectTokenLookup resolves the digest of a live token. An unknown or expired token has no subject.
type ProjectTokenLookup func(context.Context, string) (sub string, token httpx.ProjectToken, used func(), err error)

func (a *Authenticator) SetProjectTokenLookup(l ProjectTokenLookup) {
	a.mu.Lock()
	a.projectTokenLookup = l
	a.mu.Unlock()
}

func (a *Authenticator) projectToken(w http.ResponseWriter, r *http.Request, raw string, next http.Handler) {
	a.mu.RLock()
	lookup := a.projectTokenLookup
	issuer := ""
	for _, realm := range a.realms {
		if realm.Name == "main" {
			issuer = realm.IssuerURI
			break
		}
	}
	a.mu.RUnlock()
	if lookup == nil || issuer == "" {
		unauthorized(w)
		return
	}
	// Only the MCP transport is exempt. Each tool sends the bearer through here again for its own REST request.
	mcp := r.Method == http.MethodPost && routePath(r) == "/mcp"
	var target, key string
	var match chi.Context
	if !mcp {
		target, key = projectTokenRoute(r, &match)
	}
	scrape := r.Method == http.MethodGet && match.RoutePattern() == "/api/v1/project/{id}/metrics"
	if scrape {
		ctx, cancel := context.WithTimeout(r.Context(), ProjectMetricsTimeout)
		defer cancel()
		r = r.WithContext(ctx)
	}
	sub, token, used, err := lookup(r.Context(), HashClientKeySecret(raw))
	if scrape && (err != nil || r.Context().Err() != nil) {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Project metrics are unavailable.")
		return
	}
	if httpx.WriteError(w, httpx.AccessUnchecked(err)) {
		return
	}
	if sub == "" || token.ProjectID == "" || len(rbac.TokenPermissions(token.Level)) == 0 {
		unauthorized(w)
		return
	}
	token.ReadRequest, token.ScrapeRequest = patReadAllowed(r), scrape
	rc := &httpx.RequestContext{Sub: sub, Issuer: issuer, PAT: true, ProjectToken: &token}
	if !mcp {
		d := rbac.Decide(rbac.Facts{Token: &token, Project: &rbac.ProjectFacts{ID: target}}, key)
		if !d.WithinToken {
			switch {
			case target != "" && d.Code == rbac.CodeNotMember && (token.Level != "metrics" || target != token.ProjectID):
				httpx.WriteError(w, httpx.NotFound(fmt.Sprintf("The project with id %s was not found. ", target)))
			case match.RoutePattern() == "/api/v1/events/{projectId}":
				http.Error(w, "", http.StatusForbidden) // the stream's nonmember response
			default:
				httpx.WriteError(w, httpx.Forbidden("This project token does not cover this request."))
			}
			return
		}
	}
	if code := a.refusal(r, rc); code != "" {
		httpx.Err(w, http.StatusForbidden, http.StatusForbidden, code)
		return
	}
	// The MCP transport returns 200 even for a refused tool. Count only the underlying project request.
	ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
	next.ServeHTTP(ww, r.WithContext(httpx.WithRC(r.Context(), rc)))
	if !mcp && ww.Status()/100 == 2 && used != nil {
		used()
	}
}

// Use chi's match, not the decoded path or a prefix. A new route has no key until named here.
// These are minimum keys: the handler checks the actual operation (e.g. connecting a hosted zone needs api_access).
func projectTokenRoute(r *http.Request, match *chi.Context) (string, string) {
	router := chi.RouteContext(r.Context())
	if router == nil || router.Routes == nil {
		return "", ""
	}
	pattern := router.Routes.Find(match, r.Method, routePath(r))
	suffix, ok := strings.CutPrefix(pattern, "/api/v1/project/{id}")
	if !ok {
		// These routes look up a project too. Keep its nonmember response, but give them no key.
		switch {
		case pattern == "/api/v1/init/{projectId}", pattern == "/api/v1/search/{projectId}",
			strings.HasPrefix(pattern, "/api/v1/project/{projectId}/"), strings.HasPrefix(pattern, "/api/v1/pricing/{projectId}/"),
			strings.HasPrefix(pattern, "/api/v1/project-invites/project/{projectId}"):
			return match.URLParam("projectId"), ""
		case strings.HasPrefix(pattern, "/api/v1/affiliate/project/{id}/"):
			return match.URLParam("id"), ""
		}
		return "", ""
	}
	id := match.URLParam("id")
	switch r.Method + " " + suffix {
	case "GET /metrics", "GET /resources/counts", "GET /resource-types", "GET /quota-usage", "GET /gpu-capacity", "GET /public-networks", "GET /public-addresses",
		"GET /apps", "GET /apps/{rid}", "GET /apps/{rid}/vpn/status",
		"GET /certificates", "GET /certificates/{certId}", "GET /certificate-options", "GET /dns-credentials", "GET /dns-names",
		"GET /functions", "GET /functions/{fn}", "GET /functions/{fn}/deployments", "GET /functions/{fn}/logs", "GET /functions/{fn}/domain",
		"GET /registry", "GET /registry/repositories", "GET /registry/tags", "GET /registry/mirrors",
		"GET /registry/lifecycle", "POST /registry/lifecycle/preview", "GET /registry/lifecycle/runs", "GET /registry/lifecycle/runs/{run}",
		"GET /registry/image-report", "GET /baremetal", "GET /baremetal/offers", "GET /baremetal/{server}",
		"GET /cloud/{resourceId}", "GET /cloud/{resourceId}/records", "GET /cloud/creates/{key}", "GET /media", "GET /media/capabilities",
		"GET /network-peerings", "POST /resource", "POST /cloud/action":
		return id, rbac.ProjectCloudResourceRead
	case "POST /cloud", "DELETE /cloud/{resourceId}", "POST /cloud/{resourceId}/action", "POST /cloud/{resourceId}/upload-bucket-file", "POST /cloud/{resourceId}/upload-server-disk/{slot}",
		"POST /apps/check", "POST /apps/{rid}/vpn/sign-in", "POST /certificates", "POST /certificates/check", "POST /certificates/{certId}/renew", "PUT /certificates/{certId}", "DELETE /certificates/{certId}",
		"POST /functions", "PATCH /functions/{fn}", "DELETE /functions/{fn}", "POST /functions/{fn}/rollback", "POST /functions/{fn}/action", "DELETE /functions/{fn}/domain",
		"GET /sandbox-paused", "POST /sandbox-paused/{sandboxID}/resume", "DELETE /sandbox-paused/{sandboxID}", "DELETE /registry/tags", "PUT /registry/lifecycle",
		"PUT /registry/mirrors/{host}", "DELETE /registry/mirrors/{host}",
		"GET /sandbox-templates", "GET /sandbox-templates/capabilities", "POST /sandbox-templates/import", "POST /sandbox-templates/{templateId}/aliases",
		"DELETE /sandbox-templates/{templateId}/aliases", "GET /sandbox-templates/{templateId}/prepare", "POST /sandbox-templates/{templateId}/prepare",
		"POST /sandbox-templates/builds", "POST /sandbox-templates/{templateId}/builds", "GET /sandbox-templates/{templateId}/builds/{buildId}/logs", "DELETE /sandbox-templates/{templateId}",
		"POST /dns-ownership", "GET /dns-ownership/{ownershipId}", "POST /dns-ownership/{ownershipId}/verify", "DELETE /dns-ownership/{ownershipId}",
		"POST /network-peerings", "POST /network-peerings/{peeringId}/accept", "POST /network-peerings/{peeringId}/reject", "DELETE /network-peerings/{peeringId}",
		"POST /baremetal", "POST /baremetal/{server}/power", "DELETE /baremetal/{server}",
		"GET /baremetal/{server}/iso", "POST /baremetal/{server}/iso", "POST /baremetal/{server}/installed",
		"POST /dns-lookup", "POST /dns-names/{nameId}/put-back",
		"PUT /public-addresses/{serviceId}/{ip}/reverse", "DELETE /public-addresses/{serviceId}/{ip}/reverse", "POST /media", "DELETE /media/{mediaId}":
		return id, rbac.ProjectCloudResourceManage
	case "POST /apps/{rid}/reveal", "GET /s3-credentials", "GET /s3-keys", "DELETE /s3-keys/{keyId}", "POST /dns-credentials", "PUT /dns-credentials/{credId}",
		"DELETE /dns-credentials/{credId}", "POST /dns-credentials/{credId}/check", "POST /functions/{fn}/domain":
		return id, rbac.ProjectCloudResourceAPIAcc
	}
	return id, "" // includes account and billing data, access management, and every credential issuer
}
