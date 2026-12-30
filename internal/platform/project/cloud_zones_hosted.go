package project

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/idna"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// cloud_zones_hosted.go: DNS zones that stay at Cloudflare (provider kind dns-hosted). A project connects one with a token of its own,
// and the site opens the one that holds its own names. Two projects, or a project and the site, may have the same zone: the row of
// each has the external id <zone id>/<project id>, and the names engine works by the zone id alone.

const hostedBackend = "cloudflare"

var errNoDNSTokens = httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "DNS tokens are not available on this portal")

// Status of a connected zone (data.zone.status).
const (
	zoneActive   = "ACTIVE"
	zonePending  = "PENDING"   // Cloudflare has the zone, and the domain's name servers are elsewhere
	zoneNoAccess = "NO_ACCESS" // the token does not open it any more
)

func zoneData(cr *cloud.CloudResource) map[string]any {
	z, _ := cr.Data["zone"].(map[string]any)
	return z
}

func isHostedZone(cr *cloud.CloudResource) bool {
	return cr.Type == cloud.TypeDNSZone && zoneData(cr)["backend"] == hostedBackend
}

func hostedData(z dnsnames.Zone, credentialID string) map[string]any {
	ns := []any{}
	for _, n := range z.NameServers {
		ns = append(ns, n)
	}
	status := zonePending
	if z.Active {
		status = zoneActive
	}
	return map[string]any{"zone": map[string]any{"name": z.Name + ".", "status": status, "nameservers": ns,
		"backend": hostedBackend, "zoneId": z.ZoneID, "credentialId": credentialID}}
}

// hostedPlace is a connected zone as the names engine sees it.
func (h *Handler) hostedPlace(ctx context.Context, cr *cloud.CloudResource) (dnsnames.Place, error) {
	z := zoneData(cr)
	place, err := h.cloudflarePlace(ctx, cr.ProjectID, strAny(z["credentialId"]), strAny(z["zoneId"]), strAny(z["name"]))
	place.Row = cr.ID
	if list, _ := z["nameservers"].([]any); z["status"] == zonePending { // of an active one Cloudflare has looked itself
		for _, ns := range list {
			place.Servers = append(place.Servers, strings.TrimSuffix(strings.ToLower(strAny(ns)), "."))
		}
	}
	return place, err
}

// cloudflarePlace is a zone with the token that opens it. What is wrong with the token is Place.Err: other zones work without it.
func (h *Handler) cloudflarePlace(ctx context.Context, owner, credentialID, zoneID, name string) (dnsnames.Place, error) {
	if h.dnsCreds == nil {
		return dnsnames.Place{Key: dnsnames.HostedKey(zoneID), Name: powerdns.NormalizeZone(name), Err: errNoDNSTokens}, nil
	}
	place, err := h.dnsCreds.Zone(ctx, owner, credentialID, zoneID, name)
	if errors.As(err, new(*httpx.HTTPError)) {
		place.Err, err = err, nil
	}
	return place, err
}

// siteZones are the zones that the site opens itself, by the providers' config.siteZone, and those endings: the names in them are the
// site's alone, also in a larger zone that a project has too.
func (h *Handler) siteZones(ctx context.Context) (places []dnsnames.Place, endings []string, err error) {
	services, err := h.esSvc.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		return nil, nil, err
	}
	for i := range services {
		name, credentialID, zoneID, domain := services[i].SiteZone()
		if !services[i].IsHostedDNS() || name == "" {
			continue
		}
		endings = append(endings, name)
		place, err := h.cloudflarePlace(ctx, dnsnames.Site, credentialID, zoneID, domain)
		if err != nil {
			return nil, nil, err
		}
		place.Ending = name
		places = append(places, place)
	}
	return places, endings, nil
}

// asksToConnect: the head of a create asks for a zone with a DNS token.
func asksToConnect(head []byte) bool {
	var peek struct {
		Type string
		Data struct{ CredentialID string }
	}
	return json.Unmarshal(head, &peek) == nil && peek.Type == cloud.TypeDNSZone && peek.Data.CredentialID != ""
}

// hostedDNSOf is the provider of the project that connects zones, "" when it has none.
func (h *Handler) hostedDNSOf(ctx context.Context, p *Project) string {
	for _, id := range p.ServiceIDs() {
		if es, err := h.esSvc.Get(ctx, id); err == nil && es != nil && es.IsHostedDNS() {
			return id
		}
	}
	return ""
}

// zoneConnect is the create of a DNS_ZONE {name, credentialId} on a dns-hosted provider: the project may from then on read and write
// the zone here. The token proves control, by a test record that is written and removed. Again with another credential: that one is
// used from then on.
func (h *Handler) zoneConnect(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, es *externalservice.ExternalService, req providers.CreateRequest) {
	allowed := func(ctx context.Context) error {
		fresh, err := h.svc.getProject(ctx, u.Sub, proj.ID, rbac.ProjectCloudResourceAPIAcc)
		if err != nil {
			return err
		}
		// Not manage alone: the project acts with somebody's credential at another company.
		if err := h.policy.RequireProjectPermission(ctx, u.Sub, fresh, rbac.ProjectCloudResourceAPIAcc); err != nil {
			return err
		}
		if !fresh.HasService(es.ID) {
			return httpx.NotFound("DNS service not found on this project")
		}
		return refuseNewUsage(fresh)
	}
	ctx := r.Context()
	name, err := idna.Lookup.ToASCII(strings.TrimSuffix(strings.TrimSpace(strAny(req.Data["name"])), "."))
	name = strings.ToLower(name)
	// A connect can replace the token of a domain the project has. Refuse a
	// new name before the proof writes a test record. Check the actual zone
	// id again under the lock: the old connection may have gone meanwhile.
	refusal := requireOffer(es, "dns")
	if refusal != nil {
		rows, readErr := h.cloud.FindByProjectAndType(ctx, proj.ID, cloud.TypeDNSZone)
		if readErr != nil {
			h.fail(w, readErr)
			return
		}
		if !slices.ContainsFunc(rows, func(row cloud.CloudResource) bool {
			return row.ServiceID == es.ID && isHostedZone(&row) && zoneData(&row)["name"] == name+"."
		}) {
			h.fail(w, refusal)
			return
		}
	}
	credentialID := strAny(req.Data["credentialId"])
	switch {
	case req.Type != cloud.TypeDNSZone:
		err = httpx.BadRequest("This provider serves DNS zones only")
	case es.IsDisabled() || !es.ServiceEnabledInRegion("dns", es.CephRegion()):
		err = httpx.NotFound("DNS service not found on this project")
	case h.dnsCreds == nil || h.dnsOwnership == nil:
		err = errNoDNSTokens
	case err != nil || name == "" || credentialID == "":
		err = httpx.BadRequest("Send the domain as name, such as example.org, and the id of a DNS token of this project as credentialId")
	default:
		err = allowed(ctx)
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	markCreateDispatch(ctx, es.ID, cloud.TypeDNSZone, "")
	cred, check, err := h.dnsCreds.CheckZone(ctx, proj.ID, credentialID, name, "")
	if err == nil && !check.OK {
		err = dnsConflict(check.Message)
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	zone := cred.Holding(name)
	if zone.Name != name {
		h.fail(w, httpx.BadRequest(name+" is part of the domain "+zone.Name+" at Cloudflare. Connect that one"))
		return
	}
	now := time.Now().UTC()
	row := &cloud.CloudResource{ServiceID: es.ID, ProjectID: proj.ID, Region: es.CephRegion(), Type: cloud.TypeDNSZone,
		ExternalID: zone.ZoneID + "/" + proj.ID, Data: hostedData(zone, credentialID), CreatedAt: &now, UpdatedAt: &now}
	// The transaction reads both, and there a missing table is an error.
	if err := errors.Join(h.dnsOwnership.Ensure(ctx), h.cloud.Ensure(ctx)); err != nil {
		h.fail(w, err)
		return
	}
	var saved *cloud.CloudResource
	err = h.cloud.DB().WithTx(ctx, func(tc context.Context) error {
		// One connect of the project at a time, and none that its teardown does not see.
		if err := h.cloud.DB().LockXact(tc, zonesLock(proj.ID)); err != nil {
			return err
		}
		if err := allowed(tc); err != nil {
			return err
		}
		// One connection for each domain: with two, the end of the first would take out the records that the second still needs.
		rows, err := h.cloud.FindByProjectAndType(tc, proj.ID, cloud.TypeDNSZone)
		if err != nil {
			return err
		}
		have := false
		for i := range rows {
			if !isHostedZone(&rows[i]) || zoneData(&rows[i])["zoneId"] != zone.ZoneID {
				continue
			}
			if have = true; rows[i].ServiceID != es.ID {
				return dnsConflict(name + " is connected already, by the provider " + rows[i].ServiceID + ". Name that one as x-service-id to change the token, or disconnect the domain first")
			}
		}
		if !have {
			if refusal != nil {
				return refusal
			}
			if err := h.refuseZoneOverLimit(tc, proj, false); err != nil {
				return err
			}
		}
		if err := h.dnsCreds.Hold(tc, proj.ID, credentialID, zone.ZoneID); err != nil {
			return err
		}
		saved, err = h.cloud.UpsertOwn(tc, row, nil)
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_CREATE", "", saved)
	httpx.OK(w, *saved)
}

// zonesLock is the lock of how many zones a project has: whoever counts them and then makes one more holds it, on every kind of provider.
func zonesLock(projectID string) string { return "dns-zones:" + projectID }

// zoneDisconnect takes the portal's own records out of a connected zone and then the zone from the project. At Cloudflare the zone and
// everything else in it stay. It needs the same right as connecting.
func (h *Handler) zoneDisconnect(ctx context.Context, u *user.User, proj *Project, cr *cloud.CloudResource) error {
	if err := h.policy.RequireProjectPermission(ctx, u.Sub, proj, rbac.ProjectCloudResourceAPIAcc); err != nil {
		return err
	}
	return h.disconnect(ctx, proj.ID, cr)
}

func (h *Handler) disconnect(ctx context.Context, projectID string, cr *cloud.CloudResource) error {
	place, err := h.hostedPlace(ctx, cr)
	if err != nil {
		return err
	}
	// The row goes under the lock of the zone, after the records: whoever waits for the lock finds the zone gone (Engine.now).
	if err := h.dnsNames.Disconnect(ctx, place, projectID, nil, func(ctx context.Context) error {
		return h.cloud.DeleteAndArchive(ctx, cr, time.Now().UTC())
	}); err != nil {
		return zoneErr(err)
	}
	return nil
}

// teardownHostedZones disconnects every zone the project has at Cloudflare, also one that was connected while the teardown began.
// After an error a re-run goes on.
func (h *Handler) teardownHostedZones(ctx context.Context, projectID string) error {
	if err := h.cloud.Ensure(ctx); err != nil {
		return err
	}
	var zones []cloud.CloudResource
	if err := h.cloud.DB().WithTx(ctx, func(tc context.Context) (err error) {
		if err = h.cloud.DB().LockXact(tc, zonesLock(projectID)); err != nil {
			return err
		}
		zones, err = h.cloud.FindByProjectAndType(tc, projectID, cloud.TypeDNSZone)
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for i := range zones {
		if !isHostedZone(&zones[i]) {
			continue
		}
		if err := h.disconnect(ctx, projectID, &zones[i]); !errors.Is(err, dnsnames.ErrNoZone) { // somebody was faster
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// dnsTokenFree refuses to delete a token that a connected zone is opened with.
func (h *Handler) dnsTokenFree(ctx context.Context, projectID, credentialID string) error {
	// It runs in a transaction, where a missing table is an error: the site may have no resource yet.
	if err := h.cloud.DB().C("cloudResource").Ensure(ctx); err != nil {
		return err
	}
	rows, err := h.cloud.FindByProjectAndType(ctx, projectID, cloud.TypeDNSZone)
	if err != nil {
		return err
	}
	for i := range rows {
		if z := zoneData(&rows[i]); isHostedZone(&rows[i]) && z["credentialId"] == credentialID {
			return dnsConflict("The zone " + strings.TrimSuffix(strAny(z["name"]), ".") + " is opened with this token. Disconnect the zone first, connect it again with another token, or enter a new token here")
		}
	}
	return nil
}

// ErrHostedDown: Cloudflare did not say what became of the zones.
var ErrHostedDown = errors.New("cloudflare does not answer")

// RefreshHostedZones brings the state of a project's zones at Cloudflare up to date, for the services sync. A row never goes on the
// word of a list: a token that is limited to fewer domains, or withdrawn, still belongs to a zone the project has here.
func (h *Handler) RefreshHostedZones(ctx context.Context, projectID, serviceID string) (updated int, err error) {
	rows, err := h.cloud.FindByProjectAndService(ctx, projectID, serviceID)
	if err != nil || h.dnsCreds == nil {
		return 0, err
	}
	type answer struct {
		zones []dnsnames.Zone
		err   error
	}
	asked := map[string]*answer{}
	var errs []error
	for i := range rows {
		if !isHostedZone(&rows[i]) {
			continue
		}
		id := strAny(zoneData(&rows[i])["credentialId"])
		if asked[id] == nil {
			a := &answer{}
			a.zones, a.err = h.dnsCreds.Domains(ctx, projectID, id)
			if errors.Is(a.err, dnsnames.ErrUnavailable) {
				return updated, errors.Join(ErrHostedDown, a.err)
			}
			if errors.Is(a.err, dnsnames.ErrToken) {
				a.err = nil // it opens nothing
			}
			errs = append(errs, a.err)
			asked[id] = a
		}
		if asked[id].err != nil { // nothing is known of what it opens
			continue
		}
		ok, err := h.hostedState(ctx, &rows[i], id, asked[id].zones)
		if err != nil {
			return updated, err
		}
		if ok {
			updated++
		}
	}
	return updated, errors.Join(errs...)
}

// hostedState stores what the domains that a token sees say of a connected zone. Not when it was connected with another token meanwhile.
func (h *Handler) hostedState(ctx context.Context, cr *cloud.CloudResource, credentialID string, seen []dnsnames.Zone) (changed bool, err error) {
	z := zoneData(cr)
	status, ns := zoneNoAccess, z["nameservers"]
	for _, d := range seen {
		if d.ZoneID == z["zoneId"] {
			fresh, _ := hostedData(d, credentialID)["zone"].(map[string]any)
			status, ns = strAny(fresh["status"]), fresh["nameservers"]
		}
	}
	if status == z["status"] && reflect.DeepEqual(ns, z["nameservers"]) {
		return false, nil
	}
	return h.cloud.SetHostedZoneState(ctx, cr.ID, credentialID, status, ns)
}

// tokenReplaced brings the zones of a token up to date after it was changed, without waiting for the sync.
func (h *Handler) tokenReplaced(ctx context.Context, projectID string, c *dnsnames.Credential) {
	rows, err := h.cloud.FindByProjectAndType(ctx, projectID, cloud.TypeDNSZone)
	for i := range rows {
		if isHostedZone(&rows[i]) && zoneData(&rows[i])["credentialId"] == c.ID && err == nil {
			_, err = h.hostedState(ctx, &rows[i], c.ID, c.Zones)
		}
	}
	if err != nil {
		slog.Warn("the zones of a changed DNS token: the services sync brings their state up to date", "project", projectID, "credential", c.ID, "err", err)
	}
}
