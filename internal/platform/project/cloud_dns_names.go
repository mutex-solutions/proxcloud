package project

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/reversedns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// cloud_dns_names.go: the records the portal writes for the things of a project (internal/cloud/dnsnames). Here is which
// zones a project has, and the routes.

// dnsLookupsPerMinute is how many domains one project may look up in a minute, over all replicas, and how often it may have the names of
// a certificate checked. The form of a certificate asks again every ten seconds, which is six for each that is open.
const dnsLookupsPerMinute = 20

// DNSNames is the names engine. Every write to a customer's zone goes through it.
func (h *Handler) DNSNames() *dnsnames.Engine { return h.dnsNames }

func (h *Handler) dnsNamesStore() *pgdoc.Store {
	if h.dnsNames == nil {
		return nil
	}
	return h.dnsNames.Store
}

// allowDNSLookup counts one more lookup of a project, over all replicas, and refuses it past the limit. what has a count of its own: "" for
// a domain, "certificates" for a check.
func (h *Handler) allowDNSLookup(ctx context.Context, projectID, what string) error {
	id, ok := strings.TrimSuffix(projectID+"/"+what, "/"), false
	minute := time.Now().Unix() / 60
	store := h.dnsLookups
	if err := store.Ensure(ctx); err != nil {
		return err
	}
	err := store.DB().WithTx(ctx, func(ctx context.Context) error {
		if err := store.DB().LockXact(ctx, "dns-lookup:"+id); err != nil {
			return err
		}
		var n struct {
			ProjectID string `json:"projectId"`
			Minute    int64  `json:"minute"`
			Count     int    `json:"count"`
		}
		if _, err := store.Get(ctx, id, &n); err != nil {
			return err
		}
		if n.Minute < minute { // a clock that is behind goes on counting in the minute of the others
			n.Minute, n.Count = minute, 0
		}
		if n.Count >= dnsLookupsPerMinute {
			return nil
		}
		ok, n.ProjectID, n.Count = true, projectID, n.Count+1
		return store.Upsert(ctx, id, &n)
	})
	if err == nil && !ok {
		err = httpx.NewError(http.StatusTooManyRequests, http.StatusTooManyRequests, "Too many lookups. Wait a minute and try again")
	}
	return err
}

// dnsServerNames gives every PowerDNS server one name that stays, whichever provider shows it, in whatever order they come, and when an
// operator changes the address in the provider of a server: the lock and the rows of a zone hang on it. The name is the id of the
// provider that was seen first.
type dnsServerNames struct {
	store *pgdoc.Store
	names map[string]string // of "server/<address>" and "provider/<id>"
}

func (h *Handler) dnsServerNames(ctx context.Context) (*dnsServerNames, error) {
	n := &dnsServerNames{store: h.dnsServers, names: map[string]string{}}
	var rows []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := n.store.Find(ctx, pgdoc.M{}, &rows); err != nil {
		return nil, err
	}
	for _, r := range rows {
		n.names[r.ID] = r.Name
	}
	return n, nil
}

// of is the name of the server behind a provider. address is "" when the settings of the provider do not say it.
func (n *dnsServerNames) of(ctx context.Context, provider, address string) (string, error) {
	mine := cmp.Or(n.names["provider/"+provider], provider)
	if address == "" {
		return mine, nil
	}
	server := "server/" + address
	if n.names[server] == "" {
		if _, err := n.store.InsertOne(ctx, pgdoc.M{"id": server, "name": mine}); pgdoc.IsDup(err) {
			var was struct {
				Name string `json:"name"`
			}
			if _, err := n.store.Get(ctx, server, &was); err != nil {
				return "", err
			}
			mine = cmp.Or(was.Name, mine)
		} else if err != nil {
			return "", err
		}
		n.names[server] = mine
	}
	name := n.names[server]
	if n.names["provider/"+provider] != name {
		if err := n.store.Upsert(ctx, "provider/"+provider, pgdoc.M{"id": "provider/" + provider, "name": name}); err != nil {
			return "", err
		}
		n.names["provider/"+provider] = name
	}
	return name, nil
}

// ReverseZonePlace gives site reverse records the same physical zone key as the DNS editor, without an automatic ending.
func (h *Handler) ReverseZonePlace(ctx context.Context, z reversedns.Zone, ds *powerdns.Service) (dnsnames.Place, error) {
	servers, err := h.dnsServerNames(ctx)
	if err != nil {
		return dnsnames.Place{}, err
	}
	return reverseZonePlace(ctx, servers, z, ds)
}

func reverseZonePlace(ctx context.Context, servers *dnsServerNames, z reversedns.Zone, ds *powerdns.Service) (dnsnames.Place, error) {
	p := dnsnames.Place{Name: powerdns.NormalizeZone(z.Zone), Row: z.ID}
	if z.CreatedAt != nil {
		p.Row += "/" + z.CreatedAt.Format(time.RFC3339Nano)
	}
	address := ""
	if ds != nil {
		address = ds.Server()
		p.Backend = dnsnames.PowerDNS{Service: ds, ProjectID: dnsnames.Site, Zone: p.Name}
	}
	server, err := servers.of(ctx, z.DNSServiceID, address)
	p.Key = "powerdns/" + server + "/" + p.Name
	return p, err
}

// dnsPlaces are the zones of a project that the portal can write. Two providers of one server show the same zone: it is one
// place (dnsServerNames).
func (h *Handler) dnsPlaces(ctx context.Context, projectID string) ([]dnsnames.Place, error) {
	places, _, err := h.dnsPlacesByRow(ctx, projectID)
	return places, err
}

// dnsPlacesByRow also answers the place of each zone row, by the row's id.
func (h *Handler) dnsPlacesByRow(ctx context.Context, projectID string) ([]dnsnames.Place, map[string]dnsnames.Place, error) {
	if projectID == dnsnames.Site {
		places, _, err := h.siteZones(ctx)
		if err != nil || h.reverseDNS == nil {
			return places, nil, err
		}
		var rows []reversedns.Zone
		if err := h.reverseDNS.Zones.Find(ctx, pgdoc.M{}, &rows); err != nil || len(rows) == 0 {
			return places, nil, err
		}
		zones, ok := h.reverseDNS.Writer.(*reversedns.Zones)
		if !ok {
			return places, nil, nil
		}
		servers, err := h.dnsServerNames(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, row := range rows {
			ds, _, unavailable := zones.Server(ctx, row.DNSServiceID)
			place, err := reverseZonePlace(ctx, servers, row, ds)
			if err != nil {
				return nil, nil, err
			}
			place.Err = unavailable
			places = append(places, place)
		}
		return places, nil, nil
	}
	p, err := h.svc.GetProjectByID(ctx, projectID)
	var he *httpx.HTTPError
	if errors.As(err, &he) && he.Status == http.StatusNotFound || err == nil && p.Status == StatusDeleted {
		return nil, nil, dnsnames.ErrNoProject
	}
	if err != nil {
		return nil, nil, err
	}
	rows, err := h.cloud.FindByProjectAndType(ctx, projectID, cloud.TypeDNSZone)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) == 0 {
		return nil, nil, nil
	}
	_, reserved, err := h.siteZones(ctx)
	if err != nil {
		return nil, nil, err
	}
	hosted := slices.Clone(rows)
	rows = slices.DeleteFunc(rows, func(r cloud.CloudResource) bool { return isHostedZone(&r) })
	hosted = slices.DeleteFunc(hosted, func(r cloud.CloudResource) bool { return !isHostedZone(&r) })
	bound := p.ServiceIDs()
	servers, err := h.dnsServerNames(ctx)
	if err != nil {
		return nil, nil, err
	}
	rank := func(serviceID string) int {
		// Who has a name gives it to the address: else one that is new here would name a server whose address was changed.
		if servers.names["provider/"+serviceID] != "" {
			return -1
		}
		if i := slices.Index(bound, serviceID); i >= 0 {
			return i
		}
		return len(bound)
	}
	slices.SortFunc(rows, func(a, b cloud.CloudResource) int {
		if d := rank(a.ServiceID) - rank(b.ServiceID); d != 0 {
			return d
		}
		if a.ServiceID+"/"+a.ExternalID < b.ServiceID+"/"+b.ExternalID {
			return -1
		}
		return 1
	})
	services := map[string]*externalservice.ExternalService{}
	byKey, keyOf := map[string]dnsnames.Place{}, map[string]string{} // keyOf: by zone row
	var order []string
	for i := range rows {
		id := rows[i].ServiceID
		es, asked := services[id]
		if !asked {
			if es, err = h.esSvc.Get(ctx, id); errors.Is(err, externalservice.ErrNotFound) {
				es = nil
			} else if err != nil {
				return nil, nil, err
			}
			services[id] = es
		}
		if es == nil || !es.IsPowerDNS() {
			continue
		}
		place := dnsnames.Place{Name: powerdns.NormalizeZone(rows[i].ExternalID)}
		address := ""
		if ds, err := es.PowerDNSService(); err != nil {
			place.Err = err
		} else {
			address = ds.Server()
			for _, ns := range ds.Nameservers {
				place.Servers = append(place.Servers, strings.TrimSuffix(strings.ToLower(ns), "."))
			}
			place.Backend = dnsnames.PowerDNS{Service: ds, ProjectID: projectID, Zone: place.Name}
		}
		server, err := servers.of(ctx, id, address)
		if err != nil {
			return nil, nil, err
		}
		place.Key = "powerdns/" + server + "/" + place.Name
		first, ok := byKey[place.Key]
		if !ok {
			order = append(order, place.Key)
		}
		if !ok || first.Err != nil && place.Err == nil { // one provider of the server that works is enough
			byKey[place.Key] = place
		}
		keyOf[rows[i].ID] = place.Key
	}
	// Behind those on PowerDNS: of two zones with one name the first holds the project's records, and connecting one moves none.
	for i := range hosted {
		place, err := h.hostedPlace(ctx, &hosted[i])
		if err != nil {
			return nil, nil, err
		}
		first, ok := byKey[place.Key]
		if !ok {
			order = append(order, place.Key)
		}
		if !ok || first.Err != nil && place.Err == nil {
			byKey[place.Key] = place
		}
		keyOf[hosted[i].ID] = place.Key
	}
	var out []dnsnames.Place
	for _, k := range order {
		place := byKey[k]
		place.Reserved = reserved
		byKey[k] = place
		out = append(out, place)
	}
	byRow := map[string]dnsnames.Place{}
	for row, k := range keyOf {
		byRow[row] = byKey[k]
	}
	return out, byRow, nil
}

// zonePlace is the place of one zone row.
func (h *Handler) zonePlace(ctx context.Context, proj *Project, cr *cloud.CloudResource) (dnsnames.Place, error) {
	_, byRow, err := h.dnsPlacesByRow(ctx, proj.ID)
	if err != nil {
		return dnsnames.Place{}, err
	}
	p, ok := byRow[cr.ID]
	if !ok { // removed since it was read
		return dnsnames.Place{}, httpx.NotFound("DNS zone not found")
	}
	return p, nil
}

// dnsResolvers are those of the project's DNS provider, else the public ones: the operator's choice, never a customer's.
func (h *Handler) dnsResolvers(ctx context.Context, projectID string) ([]string, error) {
	if projectID == dnsnames.Site {
		return powerdns.OwnershipResolvers(nil)
	}
	p, err := h.svc.GetProjectByID(ctx, projectID)
	if err != nil {
		return nil, err
	}
	list, err := h.powerDNSServices(ctx, p)
	if err != nil {
		return nil, err
	}
	for _, es := range list {
		if r, err := powerdns.OwnershipResolvers(es.Config["ownershipResolvers"]); err == nil {
			return r, nil
		}
	}
	return powerdns.OwnershipResolvers(nil)
}

// dnsNamesList is GET /project/{id}/dns-names: the records the portal looks after, and what is left to do for them.
func (h *Handler) dnsNamesList(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	list, err := h.dnsNames.List(r.Context(), p.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, list)
}

// dnsNamePutBack is POST /project/{id}/dns-names/{nameId}/put-back: what stood there before the portal's record.
func (h *Handler) dnsNamePutBack(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	if err := refuseNewUsage(p); err != nil {
		h.fail(w, err)
		return
	}
	views, err := h.dnsNames.PutBack(r.Context(), p.ID, chi.URLParam(r, "nameId"))
	if err != nil {
		h.fail(w, zoneErr(err))
		return
	}
	for _, v := range views { // each record that was taken out
		ev := projectEvent(u)
		ev.EventContext, ev.Action, ev.ResourceType = audit.ContextProject, "PUT_BACK", "DNS_NAME"
		ev.OrganizationID, ev.ProjectID, ev.ResourceID, ev.ResourceDisplayName = p.OrganizationID, p.ID, v.ID, v.Name
		ev.ResourceMetadata = map[string]any{"name": v.Name, "type": v.Type, "owner": v.Owner, "removed": v.Wanted}
		ev.Outcome = audit.OutcomeSuccess
		h.audit.LogAsync(ev)
	}
	httpx.OK(w, views[0])
}

// dnsLookup is POST /project/{id}/dns-lookup {name}: who serves a domain in public.
func (h *Handler) dnsLookup(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		h.fail(w, httpx.BadRequest("Send the name of a domain"))
		return
	}
	if err := h.allowDNSLookup(r.Context(), p.ID, ""); err != nil {
		h.fail(w, err)
		return
	}
	// The public ones, also where the project's DNS provider names others: a resolver of the operator's own network would tell every reader of
	// a project the names and addresses in it.
	resolvers, err := h.dnsNames.Resolvers(r.Context(), dnsnames.Site)
	if err != nil {
		h.fail(w, err)
		return
	}
	places, err := h.dnsPlaces(r.Context(), p.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	out, err := dnsnames.Lookup(r.Context(), resolvers, req.Name)
	if err != nil {
		var he *httpx.HTTPError
		if !errors.As(err, &he) {
			err = httpx.NewError(http.StatusBadGateway, http.StatusBadGateway, "No DNS resolver answers for this name now. Try again in a minute").WithCause(err)
		}
		h.fail(w, err)
		return
	}
	out.Here = dnsnames.ZoneOf(places, out.Name)
	httpx.OK(w, out)
}
