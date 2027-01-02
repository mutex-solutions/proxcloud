package admin

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/reversedns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) routeReverseNetworks(r chi.Router) {
	r.Get("/reverse-dns/networks", h.reverseNetworks)
	r.Put("/reverse-dns/networks/{serviceId}/{networkId}", h.reverseNetworkPut)
	r.Get("/reverse-dns/requests", h.reverseRequests)
	r.Post("/reverse-dns/requests/asked", h.reverseAsked)
}

func (h *Handler) requireReverse(w http.ResponseWriter, r *http.Request, permission string) bool {
	if !h.require(w, r, permission) {
		return false
	}
	if h.reverseDNS == nil {
		httpx.WriteError(w, httpx.NewError(503, 503, "Reverse names are unavailable"))
		return false
	}
	return true
}

type reverseNetwork struct {
	ServiceID    string `json:"serviceId"`
	ServiceName  string `json:"serviceName"`
	NetworkID    string `json:"networkId"`
	Name         string `json:"name"`
	CIDR         string `json:"cidr"`
	On           bool   `json:"on"`
	DNSServiceID string `json:"dnsServiceId"`
	Names        int    `json:"names"`
	Eligible     bool   `json:"eligible"`
	problem      string
}

// Compare what the pools actually hand out, not just their CIDRs.
func reverseNetworkProblem(selected externalservice.PVEPublicNetwork, networks []externalservice.PVEPublicNetwork, switches map[string]reversedns.Network, zones []reversedns.Zone, serviceID string) string {
	pool := selected.InternetPool()
	if len(pool) == 0 {
		return "Addresses of this network are private, so public DNS servers know no names for them. Choose a public address range."
	}
	for _, peer := range networks {
		if peer.ID == selected.ID || !switches[serviceID+"/"+peer.ID].On {
			continue
		}
		if peer.OverlapsPool(pool) {
			return "This address pool overlaps " + peer.Name + ". Switch reverse names off there first or choose non-overlapping ranges."
		}
	}
	if z := reversedns.ZoneOver(zones, serviceID, selected, externalservice.PVEPublicNetwork{}); z != nil {
		return reverseZoneOverText(z, networks)
	}
	return ""
}

func reverseZoneOverText(z *reversedns.Zone, networks []externalservice.PVEPublicNetwork) string {
	owner := z.NetworkID
	if i := slices.IndexFunc(networks, func(n externalservice.PVEPublicNetwork) bool { return n.ID == owner }); i >= 0 {
		owner = cmp.Or(networks[i].Name, owner)
	}
	return "The reverse zone " + strings.TrimSuffix(z.Zone, ".") + " of the public network " + owner + " covers addresses of this network, and a reverse zone serves one network. Move the addresses to " + owner + " or delete the zone first."
}

// reverseRangesFree refuses a save that gives a switched-on public network more addresses in the reverse zone of another one. Those that it
// had there before the save stay. The caller has reversedns.ZonesLock.
func (h *Handler) reverseRangesFree(ctx context.Context, serviceID string, cfg, stored map[string]any) error {
	var zones []reversedns.Zone
	if err := h.reverseDNS.Zones.Find(ctx, pgdoc.M{"serviceId": serviceID}, &zones); err != nil || len(zones) == 0 {
		return err
	}
	var on []reversedns.Network
	if err := h.reverseDNS.Networks.Find(ctx, pgdoc.M{"serviceId": serviceID, "on": true}, &on); err != nil {
		return err
	}
	before := (&externalservice.ExternalService{Config: stored}).PVENetworkConfig().PublicNetworks
	networks := (&externalservice.ExternalService{Config: cfg}).PVENetworkConfig().PublicNetworks
	for _, pn := range networks {
		if !slices.ContainsFunc(on, func(n reversedns.Network) bool { return n.NetworkID == pn.ID }) {
			continue
		}
		var was externalservice.PVEPublicNetwork
		if i := slices.IndexFunc(before, func(n externalservice.PVEPublicNetwork) bool { return n.ID == pn.ID }); i >= 0 {
			was = before[i]
		}
		z := reversedns.ZoneOver(zones, serviceID, pn, was)
		if z == nil {
			continue
		}
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "Public network "+cmp.Or(pn.Name, pn.ID)+": "+reverseZoneOverText(z, networks))
	}
	return nil
}

// Only configured networks are listed. Switches for removed networks still
// supply resolvers for existing names, but cannot turn up as new offers here.
func (h *Handler) reverseNetworkList(ctx context.Context, serviceID string) ([]reverseNetwork, []pgdoc.M, error) {
	services := pgdoc.M{"config.provider": pgdoc.M{"$in": []string{"proxmox", "powerdns"}}}
	filter := pgdoc.M{}
	if serviceID != "" {
		services["_id"], filter["serviceId"] = serviceID, serviceID
	}
	var providers []externalservice.ExternalService
	if err := h.repo.c(externalServiceCollection).Find(ctx, services, &providers, pgdoc.Sort(pgdoc.Asc("name"), pgdoc.Asc("_id"))); err != nil {
		return nil, nil, err
	}
	var rows []reversedns.Network
	if err := h.reverseDNS.Networks.Find(ctx, filter, &rows); err != nil {
		return nil, nil, err
	}
	switches := map[string]reversedns.Network{}
	for _, row := range rows {
		switches[row.ID] = row
	}
	var zones []reversedns.Zone
	if err := h.reverseDNS.Zones.Find(ctx, filter, &zones); err != nil {
		return nil, nil, err
	}
	filter["name"] = pgdoc.M{"$ne": ""}
	var names []struct{ ServiceID, NetworkID string }
	if err := h.reverseDNS.Names.Find(ctx, filter, &names); err != nil {
		return nil, nil, err
	}
	counts := map[string]int{}
	for _, n := range names {
		counts[n.ServiceID+"/"+n.NetworkID]++
	}
	out, dns := []reverseNetwork{}, []pgdoc.M{}
	for _, es := range providers {
		if es.IsPowerDNS() {
			dns = append(dns, pgdoc.M{"id": es.ID, "name": es.Name})
			continue
		}
		networks := es.PVENetworkConfig().PublicNetworks
		for _, pn := range networks {
			id := es.ID + "/" + pn.ID
			problem := reverseNetworkProblem(pn, networks, switches, zones, es.ID)
			out = append(out, reverseNetwork{ServiceID: es.ID, ServiceName: es.Name, NetworkID: pn.ID, Name: pn.Name, CIDR: pn.CIDR,
				On: switches[id].On, DNSServiceID: switches[id].DNSServiceID, Names: counts[id], Eligible: problem == "", problem: problem})
		}
	}
	return out, dns, nil
}

func (h *Handler) reverseNetworks(w http.ResponseWriter, r *http.Request) {
	if !h.requireReverse(w, r, "admin:service:read") {
		return
	}
	networks, servers, err := h.reverseNetworkList(r.Context(), "")
	if !zoneError(w, err) {
		httpx.OK(w, pgdoc.M{"networks": networks, "dnsServers": servers})
	}
}

func (h *Handler) reverseNetworkPut(w http.ResponseWriter, r *http.Request) {
	if !h.requireReverse(w, r, externalServiceManagePerm) {
		return
	}
	var in struct {
		On           *bool   `json:"on"`
		DNSServiceID *string `json:"dnsServiceId"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if !httpx.Decode(w, r, &in) {
		return
	}
	if in.On == nil {
		httpx.WriteError(w, httpx.BadRequest("Set on to true or false"))
		return
	}
	serviceID, networkID := chi.URLParam(r, "serviceId"), chi.URLParam(r, "networkId")
	var out reverseNetwork
	err := h.repo.db.WithAdvisoryLockWait(r.Context(), reversedns.ZonesLock, false, 5*time.Second, func(ctx context.Context) error {
		networks, _, err := h.reverseNetworkList(ctx, serviceID)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(networks, func(n reverseNetwork) bool { return n.NetworkID == networkID })
		if i >= 0 {
			out = networks[i]
		} else {
			// A removed network can still reference a resolver for existing names.
			found, err := h.reverseDNS.Networks.Get(ctx, serviceID+"/"+networkID, &out)
			if err != nil {
				return err
			}
			if *in.On || !found {
				return httpx.NotFound("Public network not found")
			}
			count, err := h.reverseDNS.Names.Count(ctx, pgdoc.M{"serviceId": serviceID, "networkId": networkID, "name": pgdoc.M{"$ne": ""}})
			if err != nil {
				return err
			}
			out.Names = int(count)
		}
		if *in.On && !out.Eligible {
			return httpx.BadRequest(out.problem)
		}
		dnsID := out.DNSServiceID
		if in.DNSServiceID != nil {
			dnsID = *in.DNSServiceID
		}
		if dnsID != "" && (*in.On || dnsID != out.DNSServiceID) {
			es, err := h.esSvc.Get(ctx, dnsID)
			if err != nil || !es.IsPowerDNS() {
				return httpx.BadRequest("Choose a PowerDNS provider or leave dnsServiceId empty")
			}
			if _, err := powerdns.OwnershipResolvers(es.Config["ownershipResolvers"]); err != nil {
				return httpx.BadRequest("Check ownershipResolvers on this PowerDNS provider")
			}
		}
		if out.On == *in.On && out.DNSServiceID == dnsID {
			audit.NoEvent(ctx)
			return nil
		}
		if out.DNSServiceID != "" && out.DNSServiceID != dnsID {
			var zone reversedns.Zone
			if found, err := h.reverseDNS.Zones.FindOne(ctx, pgdoc.M{"dnsServiceId": out.DNSServiceID}, &zone); err != nil {
				return err
			} else if found {
				return httpx.NewError(409, 409, "This DNS provider is in use by the reverse zone "+zone.Zone)
			}
		}
		now := time.Now().UTC()
		n := reversedns.Network{ID: serviceID + "/" + networkID, ServiceID: serviceID, NetworkID: networkID, On: *in.On, DNSServiceID: dnsID, ChangedAt: &now}
		if err := h.reverseDNS.Networks.Upsert(ctx, n.ID, n); err != nil {
			return err
		}
		audit.RecordResource(ctx, "REVERSE_NETWORK", n.ID)
		audit.RecordSnapshots(ctx, pgdoc.M{"on": out.On, "dnsServiceId": out.DNSServiceID}, pgdoc.M{"on": n.On, "dnsServiceId": dnsID})
		out.On, out.DNSServiceID = n.On, dnsID
		return nil
	})
	if !zoneError(w, err) {
		httpx.OK(w, out)
	}
}

type reverseRequest struct {
	ID          string     `json:"id"`
	Revision    int64      `json:"revision"`
	IP          string     `json:"ip"`
	Action      string     `json:"action"`
	Name        string     `json:"name"`
	Current     []string   `json:"current"`
	ReverseName string     `json:"reverseName"`
	ProjectID   string     `json:"projectId,omitempty"`
	ProjectName string     `json:"projectName,omitempty"`
	Since       time.Time  `json:"since"`
	AskedAt     *time.Time `json:"askedAt,omitempty"`
}

type reverseGroup struct {
	Zone        string           `json:"zone"`
	Contact     string           `json:"contact"`
	NameServers []string         `json:"nameServers"`
	Text        string           `json:"text"`
	Requests    []reverseRequest `json:"requests"`
}

func (h *Handler) reverseRequests(w http.ResponseWriter, r *http.Request) {
	if !h.requireReverse(w, r, "admin:service:read") {
		return
	}
	rows, err := h.reverseDNS.ProviderRequests(r.Context())
	if zoneError(w, err) {
		return
	}
	var ids []string
	for _, n := range rows {
		if n.ProjectID != "" {
			ids = append(ids, n.ProjectID)
		}
	}
	projects := map[string]string{}
	if len(ids) > 0 {
		docs, err := h.repo.findByIDs(r.Context(), "project", ids)
		if zoneError(w, err) {
			return
		}
		for _, d := range docs {
			projects[idToString(d["_id"])] = str(d["name"])
		}
	}
	slices.SortFunc(rows, func(a, b reversedns.Name) int {
		return cmp.Or(strings.Compare(a.Zone, b.Zone), netip.MustParseAddr(a.IP).Compare(netip.MustParseAddr(b.IP)), strings.Compare(a.ID, b.ID))
	})
	groups := []reverseGroup{}
	for _, n := range rows {
		if len(groups) == 0 || groups[len(groups)-1].Zone != n.Zone {
			groups = append(groups, reverseGroup{Zone: n.Zone, Contact: n.Contact, NameServers: n.NameServers})
		}
		g := &groups[len(groups)-1]
		line := reverseRequest{ID: n.ID, Revision: n.Revision, IP: n.IP, Current: n.Listed, ReverseName: n.At,
			ProjectID: n.ProjectID, ProjectName: projects[n.ProjectID], Since: n.CreatedAt, AskedAt: n.AskedAt}
		for _, name := range n.Remove {
			line.Action, line.Name = "REMOVE", name
			g.Requests = append(g.Requests, line)
		}
		if n.Name != "" {
			line.Action, line.Name = "SET", n.Name
			g.Requests = append(g.Requests, line)
		}
	}
	for i, g := range groups {
		var text strings.Builder
		text.WriteString("Hello,\n\nplease change the reverse DNS (PTR) of these addresses:\n\n")
		for _, line := range g.Requests {
			action := "remove"
			if line.Action == "SET" {
				action = "set to"
			}
			fmt.Fprintf(&text, "%s    %s    %s\n", line.IP, action, line.Name)
		}
		if g.Zone != "" {
			fmt.Fprintf(&text, "\nZone: %s\n", g.Zone)
		} else {
			text.WriteString("\nThis block is not delegated yet. Ask the holder of the block at the address registry to delegate it.\n")
		}
		groups[i].Text = text.String()
	}
	httpx.OK(w, groups)
}

func (h *Handler) reverseAsked(w http.ResponseWriter, r *http.Request) {
	if !h.requireReverse(w, r, externalServiceManagePerm) {
		return
	}
	type requestID struct {
		ID       string `json:"id"`
		Revision int64  `json:"revision"`
	}
	var in struct {
		IDs []requestID `json:"ids"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	if !httpx.Decode(w, r, &in) {
		return
	}
	if len(in.IDs) < 1 || len(in.IDs) > 500 || slices.ContainsFunc(in.IDs, func(i requestID) bool { return i.ID == "" || i.Revision < 1 }) {
		httpx.WriteError(w, httpx.BadRequest("Send 1 to 500 requests with id and revision"))
		return
	}
	ctx, now := r.Context(), time.Now().UTC()
	out := []pgdoc.M{}
	slices.SortFunc(in.IDs, func(a, b requestID) int {
		return cmp.Or(strings.Compare(a.ID, b.ID), cmp.Compare(a.Revision, b.Revision))
	})
	err := h.repo.db.WithTx(ctx, func(ctx context.Context) error {
		for _, i := range slices.Compact(in.IDs) {
			updated, err := h.reverseDNS.MarkAsked(ctx, i.ID, i.Revision, now)
			if err != nil {
				return err
			}
			if updated {
				out = append(out, pgdoc.M{"id": i.ID, "revision": i.Revision, "askedAt": now})
			}
		}
		return nil
	})
	if zoneError(w, err) {
		return
	}
	if len(out) == 0 {
		audit.NoEvent(ctx)
	} else {
		audit.RecordResource(ctx, "REVERSE_REQUEST", "")
		audit.RecordAction(ctx, audit.ActionUpdate)
		audit.RecordSnapshots(ctx, nil, pgdoc.M{"requests": len(out), "askedAt": now})
	}
	httpx.OK(w, out)
}
