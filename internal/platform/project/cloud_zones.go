package project

// cloud_zones.go — DNS zones: create and delete on the powerdns provider, record actions on the row of any zone
// (cloud_zones_hosted.go has the zones at Cloudflare).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// maxZones is how many DNS zones one project may have, over all its providers. A project that has more keeps them.
const maxZones = 50

// refuseZoneOverLimit refuses a zone more for a project that is at the limit. It counts the project's rows, and the creates
// that a DNS server did not confirm (dnsOwnership.UnconfirmedAt): such a zone may exist before a sync finds it. A zone that
// two providers of one server show counts once. With ask it first asks the servers whether the unconfirmed zones exist,
// when that decides; the create asks before it takes the global lock, and counts without a question under it.
func (h *Handler) refuseZoneOverLimit(ctx context.Context, p *Project, ask bool) error {
	rows, err := h.cloud.FindByProjectAndType(ctx, p.ID, cloud.TypeDNSZone)
	if err != nil {
		return err
	}
	var open []dnsOwnership
	if err := h.dnsOwnership.Find(ctx, pgdoc.M{"projectId": p.ID, "unconfirmedAt": pgdoc.M{"$exists": true}}, &open); err != nil {
		return err
	}
	if len(rows)+len(open) < maxZones {
		return nil
	}
	servers := map[string]string{}
	zone := func(serviceID, name string) (string, error) {
		if servers[serviceID] == "" {
			servers[serviceID] = serviceID // a provider that is gone or incomplete is a server of its own
			es, err := h.esSvc.Get(ctx, serviceID)
			if err != nil && !errors.Is(err, externalservice.ErrNotFound) {
				return "", err
			}
			if err == nil {
				if ds, err := es.PowerDNSService(); err == nil {
					servers[serviceID] = ds.Server()
				}
			}
		}
		return servers[serviceID] + " " + powerdns.NormalizeZone(name), nil
	}
	held, unconfirmed := map[string]bool{}, 0
	for i := range rows {
		key, err := zone(rows[i].ServiceID, rows[i].ExternalID)
		if err != nil {
			return err
		}
		held[key] = true
	}
	for i := range open {
		key, err := zone(open[i].ServiceID, open[i].Name)
		if err != nil {
			return err
		}
		if held[key] || ask && h.zoneNotMade(ctx, p, &open[i]) {
			continue
		}
		held[key] = true
		unconfirmed++
	}
	if len(held) < maxZones {
		return nil
	}
	msg := fmt.Sprintf("This project has %d DNS zones, and %d is the most a project can have. Delete one that you no longer need, or use another project.", len(held), maxZones)
	if unconfirmed > 0 {
		msg += fmt.Sprintf(" %d of them came from a create that the DNS server has not confirmed: try again in a minute.", unconfirmed)
	}
	return dnsConflict(msg)
}

// zoneNotMade reports that an unconfirmed create left no zone, and stops counting it. A young one may still
// arrive. A server that does not say leaves the zone counted.
func (h *Handler) zoneNotMade(ctx context.Context, p *Project, d *dnsOwnership) bool {
	if time.Since(*d.UnconfirmedAt) < dnsCreateSettle {
		return false
	}
	es, err := h.esSvc.Get(ctx, d.ServiceID)
	if err == nil {
		ds, err := es.PowerDNSService()
		if err != nil {
			return false
		}
		if _, err := ds.Records(ctx, p.ID, d.Name); !errors.Is(err, powerdns.ErrZone) {
			return false
		}
	} else if !errors.Is(err, externalservice.ErrNotFound) {
		return false
	}
	return h.zoneSettled(ctx, p, d.ServiceID, d.ID) == nil
}

// zoneSettled ends the reservation of a create whose outcome is known: the zone has its row, or there is none.
func (h *Handler) zoneSettled(ctx context.Context, p *Project, serviceID, ownershipID string) error {
	return h.dnsUpdate(ctx, p, serviceID, ownershipID, func(tc context.Context, d *dnsOwnership) error {
		// A quota check that read the rows before the insert must still see the reservation.
		if err := h.dnsOwnership.DB().LockXact(tc, zonesLock(p.ID)); err != nil {
			return err
		}
		d.UnconfirmedAt = nil
		return nil
	})
}

// zoneErr distinguishes a record limit or other user-facing refusal from a provider failure.
func zoneErr(err error) error {
	// CreateWithGate returns locally generated permission/proof refusals too;
	// preserve those safe HTTP errors rather than misreporting them as upstream.
	var he *httpx.HTTPError
	if errors.As(err, &he) {
		return he
	}
	if errors.Is(err, powerdns.ErrRecordLimit) {
		return httpx.BadRequest(strings.TrimPrefix(err.Error(), powerdns.ErrRecordLimit.Error()+": "))
	}
	if errors.Is(err, powerdns.ErrZone) {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, strings.TrimPrefix(err.Error(), powerdns.ErrZone.Error()+": "))
	}
	return upstreamErr("DNS server", err)
}

// errServerBuilding answers an operation on a server whose create has not finished (pve.ErrBuilding): the server will
// exist, so the caller is told to retry, not that it is missing. Retry-After says when to ask again; a build can take
// longer than one wait.
var errServerBuilding = httpx.NewError(http.StatusConflict, http.StatusConflict, "The server is still being created. Try again in a moment").WithRetryAfter(10)

// upstreamErr tells the tenant only that a backend failed: the raw error names the backend's internal address, which
// tenants must not learn. Why goes with the answer as its Cause: httpx.WriteError logs it against the request id
// ("backend request failed"), and a refused create's audit event keeps it for the operator. A handler that answers
// the error without httpx.WriteError calls httpx.LogCause itself (the admin CSI migration).
func upstreamErr(what string, err error) *httpx.HTTPError {
	if errors.Is(err, pve.ErrBuilding) { // before ErrNotInProject, which it wraps
		return errServerBuilding
	}
	if errors.Is(err, pve.ErrNotInProject) {
		return httpx.NewError(http.StatusNotFound, http.StatusNotFound, "Server not found")
	}
	return httpx.NewError(http.StatusBadGateway, http.StatusBadGateway, "The "+what+" is unavailable. Try again later.").WithCause(fmt.Errorf("%s: %w", what, err))
}

func (h *Handler) zoneCreate(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, es *externalservice.ExternalService, req providers.CreateRequest) {
	if req.Type != cloud.TypeDNSZone {
		h.fail(w, httpx.BadRequest("This provider serves DNS zones only"))
		return
	}
	if h.dnsOwnership == nil {
		h.fail(w, httpx.NewError(503, 503, "DNS ownership verification is unavailable. Contact your operator."))
		return
	}
	// Native cloud and MCP both land here. No boolean, arbitrary token or
	// previously existing zone substitutes for a fresh durable scoped proof.
	name, err := powerdns.CanonicalZone(strAny(req.Data["name"]))
	if err != nil {
		h.fail(w, zoneErr(err))
		return
	}
	id := strAny(req.Data["ownershipId"])
	if id == "" {
		h.fail(w, dnsConflict("Verify domain ownership first. Start a DNS ownership challenge, publish its TXT record at your current DNS host, then verify it before creating the zone."))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	// Reject absent/pending/foreign proofs before a tenant can occupy the global
	// create lock or cause any PowerDNS I/O. Revalidate atomically when consumed.
	preflight, err := h.dnsLoad(ctx, proj, es.ID, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	if preflight.Name != name || preflight.state(time.Now().UTC()) != "VERIFIED" {
		h.fail(w, dnsConflict("A fresh verified ownership challenge for this exact domain is required."))
		return
	}
	if err := h.refuseZoneOverLimit(ctx, proj, true); err != nil {
		h.fail(w, err)
		return
	}
	var saved *cloud.CloudResource
	acquired, err := h.dnsOwnership.DB().WithAdvisoryLock(ctx, dnsCreateLock, true, func() error {
		// Refresh binding/availability under the create lock. The explicit
		// provider selector must never silently fall back to another provider.
		freshProject, err := h.svc.getProject(ctx, u.Sub, proj.ID, rbac.ProjectCloudResourceManage)
		if err != nil {
			return err
		}
		if err := h.policy.RequireProjectPermission(ctx, u.Sub, freshProject, rbac.ProjectCloudResourceManage); err != nil {
			return err
		}
		if err := refuseNewUsage(freshProject); err != nil {
			return err
		}
		current, err := h.dnsProvider(ctx, freshProject, es.ID)
		if err != nil {
			return err
		}
		if selected := r.Header.Get("x-service-id"); selected != "" && selected != es.ID {
			return httpx.NotFound("DNS service not found on this project")
		}
		if selected := r.URL.Query().Get("serviceId"); selected != "" && selected != es.ID {
			return httpx.NotFound("DNS service not found on this project")
		}
		ds, _, binding, err := dnsConfig(current)
		if err != nil {
			return upstreamErr("DNS verification configuration", err)
		}
		freshProof, err := h.dnsLoad(ctx, freshProject, current.ID, id)
		if err != nil {
			return err
		}
		if freshProof.Name != name || freshProof.Binding != binding || freshProof.state(time.Now().UTC()) != "VERIFIED" {
			return dnsConflict("Ownership proof expired or DNS provider settings changed. Start a new challenge.")
		}
		if err := h.refuseZoneOverLimit(ctx, proj, false); err != nil {
			return err
		}
		// One project's valid proofs must not repeatedly monopolize the global
		// namespace lock on a slow backend. Commit cooldown before upstream I/O;
		// a busy lock or invalidated proof above never burns this attempt budget.
		markCreateDispatch(ctx, es.ID, cloud.TypeDNSZone, "")
		if err := h.dnsCreateCooldown(ctx, proj.ID); err != nil {
			return err
		}
		z, err := ds.CreateWithGate(ctx, proj.ID, name, func() error {
			return h.consumeDNSProof(ctx, u, proj, current, name, id, binding)
		})
		// The create counts against the limit from the moment it was sent. A failure to say that it is settled leaves it
		// counted once: by its row, or until a server is asked.
		settle := func() {
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = h.zoneSettled(sctx, proj, current.ID, id)
		}
		if err != nil {
			if errors.Is(err, powerdns.ErrZone) { // the server refused it, or it was taken back
				settle()
			}
			return zoneErr(err)
		}
		// The server had no such zone, so a row under its name is of one that is gone. The new zone gets a row of its own:
		// with the age of the old one, a sync that listed the server before this create would take it for vanished.
		now := time.Now().UTC()
		old, err := h.cloud.FindByServiceIDAndExternalID(ctx, es.ID, z.Name)
		if err != nil {
			return err
		}
		if old != nil {
			if err := h.cloud.DeleteAndArchive(ctx, old, now); err != nil {
				return err
			}
		}
		saved, err = h.cloud.Insert(ctx, &cloud.CloudResource{
			ServiceID: es.ID, ProjectID: proj.ID, Region: es.CephRegion(), Type: cloud.TypeDNSZone,
			ExternalID: z.Name, Data: ds.ZoneData(z), CreatedAt: &now, UpdatedAt: &now,
		})
		if err == nil {
			settle()
		}
		return err
	})
	if err == nil && !acquired {
		err = dnsConflict("Another DNS zone is being created. No proof was consumed; wait and retry.")
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_CREATE", "", saved)
	httpx.OK(w, *saved)
}

func (h *Handler) zoneDelete(ctx context.Context, es *externalservice.ExternalService, proj *Project, cr *cloud.CloudResource) error {
	ds, err := es.PowerDNSService()
	if err != nil {
		return err
	}
	place, err := h.zonePlace(ctx, proj, cr)
	if err != nil {
		return err
	}
	// Under the zone's lock, so that no record is written into a zone that goes. What the portal looked after there becomes a
	// to-do for wherever the domain is served then.
	if err := h.dnsNames.Disconnect(ctx, place, proj.ID, func(ctx context.Context) error { return ds.Delete(ctx, proj.ID, cr.ExternalID) }, nil); err != nil {
		return zoneErr(err)
	}
	return nil
}

// zoneRecords is GET /project/{id}/cloud/{resourceId}/records: the records of a DNS zone, for everybody who may read the
// project's cloud resources. Who may change them may read them too: a role can hold the one permission without the other, and
// the action LIST_RECORDS, which needs the manage permission like every action, answers the same.
func (h *Handler) zoneRecords(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	proj, err := h.svc.getProject(r.Context(), u.Sub, chi.URLParam(r, "id"), rbac.ProjectCloudResourceRead)
	if err == nil {
		var manage bool
		if manage, err = h.policy.HasProjectPermission(r.Context(), u.Sub, proj, rbac.ProjectCloudResourceManage); err == nil && !manage {
			err = h.policy.RequireProjectPermission(r.Context(), u.Sub, proj, rbac.ProjectCloudResourceRead)
		}
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	cr, err := h.ownedResource(r.Context(), chi.URLParam(r, "resourceId"), proj)
	if err != nil {
		h.fail(w, err)
		return
	}
	if cr == nil || cr.Type != cloud.TypeDNSZone {
		h.fail(w, httpx.NotFound("DNS zone not found"))
		return
	}
	rows, err := h.markedRecords(r.Context(), proj, cr)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, rows)
}

// markedRecords are the records of a zone, with what the portal looks after in them.
func (h *Handler) markedRecords(ctx context.Context, proj *Project, cr *cloud.CloudResource) ([]dnsnames.Set, error) {
	place, err := h.zonePlace(ctx, proj, cr)
	if err == nil {
		err = place.Err
	}
	if err != nil {
		return nil, zoneErr(err)
	}
	rows, err := place.Backend.Records(ctx)
	if err != nil {
		return nil, zoneErr(err)
	}
	return h.dnsNames.Mark(ctx, place, proj.ID, rows)
}

// zoneAction: LIST_RECORDS, SET_RECORD {name, type, ttl?, records[]} replaces one name and type, DELETE_RECORD {name, type}.
func (h *Handler) zoneAction(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, cr *cloud.CloudResource, action string, data map[string]any) bool {
	ctx := r.Context()
	// An edit runs under the zone's lock and keeps what the portal wrote there (dnsnames.Engine.Edit). kept names the values
	// that stayed although they were not sent.
	edit := func(contents []string, write func(ctx context.Context, zone dnsnames.Editor, merge powerdns.Merge) error) {
		place, err := h.zonePlace(ctx, proj, cr)
		var kept []string
		if err == nil {
			kept, err = h.dnsNames.Edit(ctx, place, proj.ID, func(ctx context.Context, zone dnsnames.Backend, merge powerdns.Merge) error {
				return write(ctx, zone.(dnsnames.Editor), merge) // dnsPlacesByRow makes no other
			})
		}
		if err != nil {
			h.fail(w, zoneErr(err))
			return
		}
		h.audit.LogAsync(newZoneRecordEvent(u, proj, action, cr, data, contents))
		result := map[string]any{}
		if len(kept) > 0 {
			result["kept"] = kept
		}
		httpx.OK(w, map[string]any{"result": result})
	}
	switch action {
	case "LIST_RECORDS":
		rows, err := h.markedRecords(ctx, proj, cr)
		if err != nil {
			h.fail(w, err)
			return true
		}
		httpx.OK(w, map[string]any{"result": rows})
	case "SET_RECORD":
		var contents []string
		if list, ok := data["records"].([]any); ok {
			for _, v := range list {
				if s, ok := v.(string); ok {
					contents = append(contents, s)
				}
			}
		}
		ttl, herr := wholeField(data["ttl"], "ttl")
		if herr != nil {
			h.fail(w, herr)
			return true
		}
		edit(contents, func(ctx context.Context, zone dnsnames.Editor, merge powerdns.Merge) error {
			return zone.SetRecord(ctx, strAny(data["name"]), strAny(data["type"]), ttl, contents, merge)
		})
	case "DELETE_RECORD":
		edit(nil, func(ctx context.Context, zone dnsnames.Editor, merge powerdns.Merge) error {
			return zone.DeleteRecord(ctx, strAny(data["name"]), strAny(data["type"]), merge)
		})
	default:
		return false
	}
	return true
}

// newZoneRecordEvent is the audit event of a record write. It carries the record, since "zone changed" cannot trace a
// repointed MX.
func newZoneRecordEvent(u *user.User, p *Project, action string, cr *cloud.CloudResource, data map[string]any, contents []string) audit.AuditEvent {
	ev := newCloudResourceEvent(u, p, "CLOUD_RESOURCE_ACTION", action, cr)
	record := map[string]any{"name": strAny(data["name"]), "type": strAny(data["type"])}
	if contents != nil {
		record["ttl"] = intAny(data["ttl"])
		if proofRecord(strAny(data["name"]), strAny(data["type"])) {
			record["recordsRedacted"] = true
		} else {
			record["records"] = contents
		}
	}
	ev.ResourceMetadata["record"] = record
	return ev
}

// powerDNSServices lists the project's DNS providers.
func (h *Handler) powerDNSServices(ctx context.Context, p *Project) ([]*externalservice.ExternalService, error) {
	var out []*externalservice.ExternalService
	for _, svcID := range p.ServiceIDs() {
		es, err := h.esSvc.Get(ctx, svcID)
		if errors.Is(err, externalservice.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if es.IsPowerDNS() {
			out = append(out, es)
		}
	}
	return out, nil
}

// teardownZones removes the project's zones and their rows; the rest of rows stays for the caller.
func (h *Handler) teardownZones(ctx context.Context, p *Project, es *externalservice.ExternalService, rows []cloud.CloudResource) ([]cloud.CloudResource, error) {
	ds, err := es.PowerDNSService()
	if err != nil {
		return rows, err
	}
	list, err := ds.List(ctx, p.ID)
	if err != nil {
		return rows, err
	}
	for i := range list {
		if err := ds.Delete(ctx, p.ID, list[i].Name); err != nil {
			return rows, err
		}
	}
	now := time.Now().UTC()
	var left []cloud.CloudResource
	for i := range rows {
		if rows[i].ServiceID != es.ID || h.cloud.DeleteAndArchive(ctx, &rows[i], now) != nil {
			left = append(left, rows[i])
		}
	}
	return left, nil
}
