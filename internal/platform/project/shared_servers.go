package project

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) sharedServerRoutes(r chi.Router) {
	r.Get("/shared-servers", h.sharedServers)
	r.Get("/shared-servers/{resourceId}", h.sharedServer)
	r.Post("/shared-servers/{resourceId}/action", h.sharedServer)
}

var errNoSharedServer = httpx.NotFound("Shared server not found")

// Cluster machines and load balancer appliances also have SERVER billing rows.
func shareableServer(cr *cloud.CloudResource) bool {
	if cr == nil || cr.Type != cloud.TypeServer || cr.ServiceID == "" || cr.PendingCreate() || cr.PendingMigration != "" {
		return false
	}
	server, _ := cr.Data["server"].(map[string]any)
	return strAny(server[pve.DataK8sCluster]) == "" && strAny(server["loadBalancerId"]) == ""
}

func (h *Handler) sharedServerProvider(ctx context.Context, cr *cloud.CloudResource) (*externalservice.ExternalService, error) {
	if !shareableServer(cr) {
		return nil, errNoSharedServer
	}
	es, err := h.esSvc.Get(ctx, cr.ServiceID)
	if err != nil && !errors.Is(err, externalservice.ErrNotFound) {
		return nil, httpx.AccessUnchecked(err)
	}
	if es == nil || !es.IsProxmox() {
		return nil, errNoSharedServer
	}
	return es, nil
}

type sharedServerView struct {
	ID               string     `json:"id"`
	Name             string     `json:"name"`
	Status           string     `json:"status"`
	Addresses        []string   `json:"addresses"`
	VCPUs            int        `json:"vcpus"`
	MemoryMB         int        `json:"memoryMB"`
	DiskGB           int        `json:"diskGB"`
	ProjectName      string     `json:"projectName"`
	OrganizationName string     `json:"organizationName"`
	Level            string     `json:"level"`
	ExpiresAt        *time.Time `json:"expiresAt,omitempty"`
}

type sharedServerRow struct {
	server           cloud.CloudResource
	project          Project
	organizationName string
}

func (s *sharedServerRow) view(g rbac.Grant) sharedServerView {
	server, _ := s.server.Data["server"].(map[string]any)
	flavor, _ := server["flavor"].(map[string]any)
	addresses := serverAddresses(server, false)
	slices.Sort(addresses)
	return sharedServerView{
		ID: s.server.ID, Name: strAny(server["name"]), Status: strAny(server["status"]), Addresses: addresses,
		VCPUs: intAny(flavor["vcpus"]), MemoryMB: intAny(flavor["ram"]), DiskGB: intAny(flavor["disk"]),
		ProjectName: s.project.Name, OrganizationName: s.organizationName, Level: g.Level, ExpiresAt: g.ExpiresAt,
	}
}

// Read the current place together with the server. A grant made before a project
// moved must not reveal even the server's name to the former organization.
func (h *Handler) sharedServerRows(ctx context.Context, ids []string) ([]sharedServerRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	db := h.cloud.DB()
	rows, err := db.QueryTables(ctx, []*pgdoc.Store{db.C("cloudResource"), db.C("project"), db.C("organization")}, `
		SELECT c.id, c.doc, p.doc, coalesce(o.doc->>'name', '') FROM "cloudResource" c
		JOIN "project" p ON p.id = c.doc->>'projectId'
		JOIN "organization" o ON o.id = p.doc->>'organizationId'
		WHERE c.id = ANY($1) AND c.doc->>'type' = $2 ORDER BY c.id`, ids, cloud.TypeServer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sharedServerRow
	for rows.Next() {
		var s sharedServerRow
		var id string
		if err := rows.Scan(&id, &s.server, &s.project, &s.organizationName); err != nil {
			return nil, err
		}
		s.server.ID, s.project.ID = id, s.server.ProjectID
		if shareableServer(&s.server) && s.project.Status != StatusDeleted {
			out = append(out, s)
		}
	}
	return out, rows.Err()
}

// Several grants can reach one server. Show the strongest live level and when
// that level ends, not the end of a weaker grant that may outlast it.
func (s *sharedServerRow) bestGrant(grants []rbac.Grant, now time.Time) rbac.Grant {
	var best rbac.Grant
	for _, g := range grants {
		if g.ProjectID != s.project.ID || g.ResourceID != s.server.ID || !g.Active(now) || (g.Level != "read" && g.Level != "operate") {
			continue
		}
		if best.Level == "" || g.Level == "operate" && best.Level == "read" ||
			g.Level == best.Level && best.ExpiresAt != nil && (g.ExpiresAt == nil || g.ExpiresAt.After(*best.ExpiresAt)) {
			best = g
		}
	}
	return best
}

func (h *Handler) sharedServers(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if !allowsUnscopedAccess(ctx) {
		h.fail(w, httpx.Forbidden("This project token does not cover this request."))
		return
	}
	members, err := h.svc.orgRepo.MembersForSub(ctx, u.Sub)
	if err != nil {
		h.fail(w, httpx.AccessUnchecked(err))
		return
	}
	var ms []access.Membership
	for _, m := range members {
		ms = append(ms, access.Membership{OrganizationID: m.OrganizationID, ID: m.ID})
	}
	now := time.Now()
	places, err := h.svc.orgRepo.Access().Places(ctx, ms, now)
	if err != nil {
		h.fail(w, err)
		return
	}
	var ids []string
	type serverKey struct{ org, id string }
	byServer := make(map[serverKey][]rbac.Grant)
	for _, g := range places.Servers {
		ids = append(ids, g.ResourceID)
		key := serverKey{g.OrganizationID, g.ResourceID}
		byServer[key] = append(byServer[key], g.Grant)
	}
	rows, err := h.sharedServerRows(ctx, ids)
	if err != nil {
		h.fail(w, httpx.AccessUnchecked(err))
		return
	}
	out := []sharedServerView{}
	for i := range rows {
		s := &rows[i]
		key := serverKey{s.project.OrganizationID, s.server.ID}
		if g := s.bestGrant(byServer[key], now); g.Level != "" {
			out = append(out, s.view(g))
			if len(out) == 200 {
				break
			}
		}
	}
	httpx.List(w, r, out)
}

func (h *Handler) sharedServer(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	rows, err := h.sharedServerRows(ctx, []string{chi.URLParam(r, "resourceId")})
	if err != nil {
		h.fail(w, httpx.AccessUnchecked(err))
		return
	}
	if len(rows) == 0 {
		h.fail(w, errNoSharedServer)
		return
	}
	s := &rows[0]
	key := rbac.ProjectCloudResourceRead
	if r.Method == http.MethodPost {
		key = rbac.ServerPower
	}
	facts, err := h.policy.facts(ctx, u.Sub, &s.project)
	if err != nil {
		h.fail(w, err)
		return
	}
	if !facts.MayUseGrants(key) {
		h.fail(w, errNoSharedServer)
		return
	}
	q := access.Query{OrganizationID: s.project.OrganizationID, MembershipID: facts.MembershipID, ProjectID: s.project.ID, ResourceID: s.server.ID}
	now := time.Now()
	grants, err := h.svc.orgRepo.Access().Live(ctx, q, now)
	if err != nil {
		h.fail(w, err)
		return
	}
	// This surface is grant-only. Even a project role with a wildcard must not
	// turn a read grant into a power grant or reveal an unshared server.
	g := s.bestGrant(grants, now)
	facts.Role, facts.Patterns = "", nil
	facts.Project.Member, facts.Project.Owner = false, false
	facts.Resource, facts.Now, facts.Grants = s.server.ID, now, []rbac.Grant{g}
	d := rbac.Decide(facts, key)
	if !d.Visible {
		h.fail(w, errNoSharedServer)
		return
	}
	if !d.Allowed {
		h.fail(w, httpx.Forbidden("You cannot change the power state of this server.").WithDetails(d.Refusal(key, nil, nil)))
		return
	}
	if r.Method == http.MethodGet {
		httpx.OK(w, s.view(g))
		return
	}
	if err := h.sharedPower(r, u, &s.project, &s.server); err != nil {
		h.fail(w, err)
		return
	}
	httpx.Empty(w)
}

func (h *Handler) sharedPower(r *http.Request, u *user.User, p *Project, cr *cloud.CloudResource) error {
	var in struct {
		Action string `json:"action"`
	}
	if json.UnmarshalRead(r.Body, &in, json.RejectUnknownMembers(true)) != nil ||
		(in.Action != "START" && in.Action != "STOP" && in.Action != "REBOOT") {
		return httpx.BadRequest("Expected only an action of START, STOP or REBOOT.")
	}
	es, err := h.sharedServerProvider(r.Context(), cr)
	if err != nil {
		return err
	}
	if err := h.refuseAction(r.Context(), p, es.ID, cr, in.Action, nil); err != nil {
		return err
	}
	ctx, release, err := h.pveAdmit(context.WithoutCancel(r.Context()), p, es, cr, in.Action, nil)
	defer release()
	if err != nil {
		return err
	}
	// Admission can wait behind a deletion. Never apply this grant to a new
	// server which took the old VM number while the request waited.
	current, err := h.ownedResourceRow(ctx, cr.ID, p.ID)
	if err != nil {
		return err
	}
	if !shareableServer(current) || current.ServiceID != es.ID || current.ExternalID != cr.ExternalID {
		return errNoSharedServer
	}
	if h.pveFor == nil {
		return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "proxmox service not configured")
	}
	ps, err := h.pveFor(es)
	if err != nil || ps == nil {
		return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "proxmox client not ready")
	}
	if err := h.pvePower(ctx, ps, u, p, es, current, in.Action); err != nil {
		// A project-facing task fault can include a VM name or number.
		var he *httpx.HTTPError
		if errors.As(err, &he) {
			return httpx.NewError(he.Status, he.Code, "The power action could not be completed.")
		}
		return err
	}
	return nil
}
