package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// audit_mw.go — a global admin audit trail. A per-resource audit event (with a
// PropertyChange diff) could be emitted from each service mutation; wiring that into all ~129 handlers
// is deferred (// TODO(audit) markers remain). This middleware gives the audit trail in ONE place: after any
// SUCCESSFUL (2xx) admin POST/PUT/DELETE it logs an ADMIN_AREA / PLATFORM event with the actor (from
// the token), action (method, or audit.RecordAction), resourceType (from the path) and resourceId (response data.id or an
// id-like path segment), or both from audit.RecordResource. Coarser (no field-level diff without audit.RecordSnapshots),
// but every admin mutation is now recorded and shows up in GET /admin/audit. 501s never reach 2xx → never audited. A job
// trigger (Audit) is logged when its job failed, too.

// Audit is the audit trail for operator routes that another package registers (the job triggers).
func (h *Handler) Audit(next http.Handler) http.Handler { return h.auditMiddleware(next) }

// auditMiddleware wraps the /admin routes (registered via r.Use in Routes()).
func (h *Handler) auditMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.audit == nil || !isMutation(r) || auditSkip(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		rc := httpx.RC(r.Context())
		// Carry a snapshot holder so a mutation handler can RecordSnapshots(before, after); we diff
		// them into the event's Changes (diffSnapshots(before, after)).
		ctx, holder := audit.WithSnapshotCapture(r.Context())
		r = r.WithContext(ctx)
		cap := &auditCapture{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(cap, r)
		_, job, isJob := strings.Cut(r.URL.Path, "/admin/job/")
		outcome := audit.OutcomeSuccess
		if isJob && cap.status >= http.StatusInternalServerError {
			outcome = audit.OutcomeFailure // the job ran, and what it did before the error stays
		} else if cap.status < 200 || cap.status >= 300 {
			return // failures / 501 / 4xx → not audited
		}
		if holder.Skipped() {
			return // nor a repeat that wrote nothing (audit.NoEvent)
		}
		ev := operatorEvent(rc)
		ev.EventContext = audit.ContextPlatform
		if ev.Action = holder.Action(); ev.Action == "" {
			ev.Action = methodToAction(r.Method)
		}
		if ev.ResourceType, ev.ResourceID = holder.Resource(); ev.ResourceType == "" {
			ev.ResourceType = pathResourceType(r.URL.Path)
			ev.ResourceID = bodyDataID(cap.body.Bytes())
		}
		if isJob {
			ev.Action, ev.ResourceID = audit.ActionRun, job
		}
		if ev.ResourceID == "" {
			ev.ResourceID = pathTailID(r.URL.Path)
		}
		ev.ResourceID, ev.ResourceMetadata = routeTarget(r, ev.ResourceID)
		if sub := r.URL.Query().Get("sub"); sub != "" { // the credential routes name the person here alone
			if ev.ResourceID == "" {
				ev.ResourceID = sub
			}
			if ev.ResourceMetadata == nil {
				ev.ResourceMetadata = map[string]any{}
			}
			ev.ResourceMetadata["sub"] = sub
		}
		ev.Changes = holder.Changes() // field-level diff when the handler recorded before/after
		ev.Outcome = outcome
		if ev.Actor != nil {
			ev.Actor.IPAddress = sso.ClientIP(r)
			ev.Actor.UserAgent = r.UserAgent()
		}
		h.audit.LogEvent(ev)
	})
}

// operatorEvent is an ADMIN_AREA event of the caller with the role that let them in. Actor: the OIDC subject, else the SigV4
// key id (MCP api-key principals have no Sub: without this their mutations would audit with an empty actor).
func operatorEvent(rc *httpx.RequestContext) audit.AuditEvent {
	if rc == nil {
		return audit.AdminEvent("", "")
	}
	actor := rc.Sub
	if actor == "" {
		actor = rc.SigV4KeyID
	}
	ev := audit.AdminEvent(actor, actor)
	ev.Actor.Role = rc.OperatorRole
	return ev
}

// isMutation: a re-check of a deposit or a charge is a GET and can still settle it (recordRecheck).
func isMutation(r *http.Request) bool {
	return r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodDelete ||
		r.Method == http.MethodGet && strings.Contains(r.URL.Path, "-transactions/") && strings.HasSuffix(r.URL.Path, "/sync")
}

// auditSkip drops read-via-POST admin endpoints (the Proxmox, object store and PowerDNS connection tests, the bulk attach
// preview, the managed-services preflight, the draft of a runner site, the health check of an integration, the metrics test
// and the release check of a provider, the preview of a PDF template — no state change → not an auditable mutation). A Proxmox test
// that sends the stored token secret to another address writes its own event (pveAuthAuditEvent), and so does the seed credential
// rotation (seedRotateEvent) and the check of a DNS token (dnsCheckEvent): the generic row would call them CREATE.
// The Metal handlers write their own events too, with the lease or machine and only when something changed.
func auditSkip(path string) bool {
	// Every Vault action of an installation writes its own synchronous rows.
	if _, rest, ok := strings.Cut(path, "/admin/platform/installations/"); ok && strings.Contains(rest, "/vault/") {
		return true
	}
	return strings.HasSuffix(path, "/service/proxmox/auth") || strings.HasSuffix(path, "/object-store/test") ||
		strings.HasSuffix(path, "/test-dns") || strings.HasSuffix(path, "/admin/runners/site-draft") ||
		strings.HasSuffix(path, "/bulk-attach/preview") || strings.Contains(path, "/admin/integrations/healthcheck") ||
		(strings.Contains(path, "/admin/service/") && (strings.HasSuffix(path, "/metrics-test") || strings.HasSuffix(path, "/sandbox/release-check"))) ||
		(strings.Contains(path, "/admin/pdf-templates/") && strings.HasSuffix(path, "/preview")) ||
		strings.Contains(path, "/admin/metal/") ||
		(strings.Contains(path, "/admin/dns-credentials/") && strings.HasSuffix(path, "/check")) ||
		(strings.Contains(path, "/admin/platform/installations/") && (strings.HasSuffix(path, "/preflight") || strings.HasSuffix(path, "/seed-credential/rotate")))
}

func methodToAction(m string) string {
	switch m {
	case http.MethodPost:
		return audit.ActionCreate
	case http.MethodPut, http.MethodGet: // the only GET here is a re-check (isMutation)
		return audit.ActionUpdate
	case http.MethodDelete:
		return audit.ActionDelete
	default:
		return m
	}
}

// auditResourceTypes maps the first /admin/<seg> path segment to the AuditResourceType enum name.
var auditResourceTypes = map[string]string{
	"menu":                        "CUSTOM_MENU_ITEM",
	"organizations":               "ORGANIZATION",
	"project":                     "PROJECT",
	"projects":                    "PROJECT",
	"billing-profile":             "BILLING_PROFILE",
	"billing":                     "BILLING_CONFIGURATION",
	"bill":                        "BILL",
	"price-plan":                  "PRICE_PLAN",
	"price-adjustment-rules":      "PRICE_PLAN_RULE",
	"promotion-codes":             "PROMOTION_CODE",
	"promotional-credits":         "PROMOTIONAL_CREDIT",
	"account-credit":              "ACCOUNT_CREDIT",
	"account-credit-transactions": "ACCOUNT_CREDIT_TRANSACTION",
	"collect-transactions":        "COLLECT_TRANSACTION",
	"credit-card-transaction":     "CREDIT_CARD_TRANSACTION",
	"savings-plans":               "SAVINGS_PLAN",
	"savings-contracts":           "SAVINGS_CONTRACT",
	"admin-roles":                 "ADMIN_ROLE",
	"admin-permissions":           "ADMIN_PERMISSION",
	"bank-transfer":               "BANK_TRANSFER",
	"integrations":                "THIRD_PARTY_INTEGRATION",
	"service":                     "EXTERNAL_SERVICE",
	"external-resource-providers": "EXTERNAL_RESOURCE_PROVIDER",
	"cloud-resource":              "CLOUD_RESOURCE",
	"message-templates":           "MESSAGE_TEMPLATE",
	"pdf-templates":               "PDF_TEMPLATE",
	"hmac-keys":                   "HMAC_KEY",
	"instance-metadata-options":   "INSTANCE_METADATA_OPTION",
	"images":                      "IMAGE_GROUP",
	"flavor-categories":           "FLAVOR_CATEGORY",
	"user":                        "USER",
	"user-management":             "USER",
	"platform-configuration":      "PLATFORM_CONFIGURATION",
	"platform":                    "PLATFORM_INSTALLATION",
	"dns-credentials":             "DNS_CREDENTIAL",
	"migrations":                  "PVE_MIGRATION",
}

// pathResourceType maps the first segment after /api/v1/admin/ to a resource type.
func pathResourceType(path string) string {
	i := strings.Index(path, "/admin/")
	if i < 0 {
		return ""
	}
	rest := strings.Trim(path[i+len("/admin/"):], "/")
	switch {
	case strings.HasPrefix(rest, "images/categories"):
		return "IMAGE_CATEGORY"
	case strings.HasPrefix(rest, "price-plan/rule"):
		return "PRICE_PLAN_RULE"
	case strings.HasPrefix(rest, "billing-profile/validations"):
		return "BILLING_PROFILE_VALIDATION"
	}
	seg := rest
	if j := strings.IndexByte(seg, '/'); j >= 0 {
		seg = seg[:j]
	}
	if rt, ok := auditResourceTypes[seg]; ok {
		return rt
	}
	return strings.ToUpper(strings.ReplaceAll(seg, "-", "_"))
}

var idLike = regexp.MustCompile(`^([0-9a-fA-F]{24}|[0-9a-fA-F-]{36})$`)

// pathTailID returns the first id-like (hex id / UUID) segment in the path, else "".
func pathTailID(path string) string {
	for _, seg := range strings.Split(path, "/") {
		if idLike.MatchString(seg) {
			return seg
		}
	}
	return ""
}

// routeTarget names what the route's parameters name. id stays when it is known; else it is the first parameter, for keys
// that do not look like an id (an API key, a flavor's slug). The others go to the metadata: without them the delete of a
// role or of a member would name the organization alone.
func routeTarget(r *http.Request, id string) (string, map[string]any) {
	rctx := chi.RouteContext(r.Context())
	if rctx == nil {
		return id, nil
	}
	var rest map[string]any
	for i, k := range rctx.URLParams.Keys {
		v := rctx.URLParams.Values[i]
		switch {
		case k == "*" || v == "" || v == id: // "*" is the rest of the path at a mounted router
		case id == "":
			id = v
		default:
			if rest == nil {
				rest = map[string]any{}
			}
			rest[k] = v
		}
	}
	return id, rest
}

// bodyDataID extracts data.id from a CustomHttpResponse body (the created/updated doc), else "".
func bodyDataID(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	var env struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(b, &env) == nil {
		return env.Data.ID
	}
	return ""
}

// auditCapture records the response status + a bounded copy of the body (to read data.id).
type auditCapture struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (c *auditCapture) WriteHeader(s int) {
	c.status = s
	c.ResponseWriter.WriteHeader(s)
}

func (c *auditCapture) Write(b []byte) (int, error) {
	if c.body.Len() < 8192 {
		c.body.Write(b)
	}
	return c.ResponseWriter.Write(b)
}
