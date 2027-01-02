package project

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/reversedns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// cloud_reverse_dns.go: the public addresses of a project and the reverse names it wants for them (internal/cloud/reversedns).

// SetReverseDNS wires the reverse names; without it their routes answer 503.
func (h *Handler) SetReverseDNS(s *reversedns.Service) { h.reverseDNS = s }

var errNoReverseDNS = httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Reverse names are not available")

// reverseAddress is an allocation as the reverse names know it.
func (p PublicIP) reverseAddress() reversedns.Address {
	a := reversedns.Address{ServiceID: p.ServiceID, NetworkID: p.NetworkID, IP: p.IP, ProjectID: p.ProjectID}
	if p.CreatedAt != nil {
		a.AllocatedAt = *p.CreatedAt
	}
	return a
}

// HeldAddresses are the public addresses that projects hold, on every provider.
func (r *PublicIPRepo) HeldAddresses(ctx context.Context) ([]reversedns.Address, error) {
	rows, err := r.find(ctx, pgdoc.M{"nic": publicNIC})
	if err != nil {
		return nil, err
	}
	out := make([]reversedns.Address, 0, len(rows))
	for _, p := range rows {
		if p.ProjectID != "" {
			out = append(out, p.reverseAddress())
		}
	}
	return out, nil
}

// HoldsAddress says whether exactly this allocation is there. In a transaction its row stays locked, so a release waits for the end of that.
func (r *PublicIPRepo) HoldsAddress(ctx context.Context, a reversedns.Address) (bool, error) {
	var p PublicIP
	found, err := r.col.GetForUpdate(ctx, a.ServiceID+"/"+a.NetworkID+"/"+a.IP, &p)
	return err == nil && found && p.IsPublic() && p.ProjectID == a.ProjectID && p.reverseAddress().AllocatedAt.Equal(a.AllocatedAt), err
}

// holdAddress is PublicIPRepo.hold over the reverse names and the mail of apps. Both are asked: a name ends with the release
// whatever else holds the address. Of an address that both hold, the row is the name's until Lift.
func (h *Handler) holdAddress(ctx context.Context, a PublicIP) (bool, error) {
	named := false
	if h.reverseDNS != nil {
		var err error
		if named, err = h.reverseDNS.Release(ctx, a.reverseAddress()); err != nil {
			return false, err
		}
	}
	mail, err := h.holdMailAddress(ctx, a, named)
	return named || mail, err
}

// Hold makes the row of a released address a hold (HoldNIC). With Holding and Lift it is reversedns.Service.Holds.
func (r *PublicIPRepo) Hold(ctx context.Context, a reversedns.Address) error {
	_, err := r.col.SetByID(ctx, a.ServiceID+"/"+a.NetworkID+"/"+a.IP, pgdoc.M{"projectId": "", "serverId": holdOwner, "nic": HoldNIC}, nil)
	return err
}

// Holding says whether the address is held.
func (r *PublicIPRepo) Holding(ctx context.Context, a reversedns.Address) (bool, error) {
	n, err := r.col.Count(ctx, pgdoc.M{"serviceId": a.ServiceID, "ip": a.IP, "nic": HoldNIC})
	return n > 0, err
}

// Lift gives a held address back to the pool, or leaves it to the mail that still holds it. An allocation is never touched.
func (r *PublicIPRepo) Lift(ctx context.Context, a reversedns.Address) error {
	held := pgdoc.M{"serviceId": a.ServiceID, "ip": a.IP, "nic": HoldNIC}
	if r.mailHolds != nil {
		var rows []PublicIP
		if err := r.col.Find(ctx, held, &rows, pgdoc.Sort(pgdoc.Asc("_id")), pgdoc.ForUpdate()); err != nil {
			return err
		}
		for _, row := range rows {
			appID, err := r.mailHolds(ctx, row)
			if err == nil && appID != "" {
				_, err = r.col.SetByID(ctx, row.ID, mailHold(appID), nil)
			}
			if err != nil {
				return err
			}
		}
	}
	_, err := r.col.DeleteMany(ctx, held)
	return err
}

// PublicAddress is a public address of a project.
type PublicAddress struct {
	ServiceID string                `json:"serviceId"`
	NetworkID string                `json:"networkId"`
	IP        string                `json:"ip"`
	Resource  PublicAddressResource `json:"resource"`
	Reverse   ReverseName           `json:"reverse"`
}

// PublicAddressResource is what holds the address, as in the addresses of the quota (quotaAddress).
type PublicAddressResource struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
}

// ReverseName is the reverse name of an address as its holder sees it. Of a holder before him it has only what the public DNS shows.
type ReverseName struct {
	Offered   bool            `json:"offered"`
	Name      string          `json:"name"`
	State     string          `json:"state"`
	Message   string          `json:"message,omitempty"`
	Kept      bool            `json:"kept"`
	ForwardOK *bool           `json:"forwardOk,omitempty"`
	Current   string          `json:"current,omitempty"` // another name that the public DNS shows
	Warning   string          `json:"warning,omitempty"`
	Todo      []dnsnames.Item `json:"todo"`
	CheckedAt *time.Time      `json:"checkedAt,omitempty"`
}

// reverseNameOf is the row n for the holder of a.
func reverseNameOf(n *reversedns.Name, a reversedns.Address) ReverseName {
	v, old := ReverseName{Todo: []dnsnames.Item{}}, n.Remove
	if n.HeldBy(a) {
		v.Name, v.State, v.Message, v.Kept, v.ForwardOK, v.CheckedAt = n.Name, n.State, n.Message, n.Kept, n.ForwardOK, n.CheckedAt
		if n.State == reversedns.WaitingForward {
			v.Todo = append(v.Todo, dnsnames.Item{ID: "forward", Kind: "dns", Required: true, State: dnsnames.Waiting, Title: "Point " + n.Name + " at " + n.IP, CheckedAt: n.CheckedAt,
				Values: []dnsnames.LabelValue{{Label: "Name", Value: n.Name}, {Label: "Type", Value: "A"}, {Label: "Value", Value: n.IP}}})
		}
		if n.Name == "" { // he took it out himself
			old = nil
		}
	} else { // no pass has seen yet that the address was released
		old = slices.Concat(n.Remove, n.Observed, []string{n.Published})
	}
	for _, name := range n.Listed {
		if name == v.Name {
			continue
		}
		if v.Current == "" {
			v.Current = name
		}
		if slices.Contains(old, name) {
			v.Warning = "This address still answers with " + name + " from before, until that name is taken out of the DNS."
			break
		}
	}
	return v
}

// publicAddressViews are the public addresses of the project. Nothing is asked but the database.
func (h *Handler) publicAddressViews(ctx context.Context, p *Project) ([]PublicAddress, error) {
	out := []PublicAddress{}
	if h.publicIPs == nil {
		return out, nil
	}
	rows, err := h.cloud.FindAllByProjectID(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	for _, id := range p.ServiceIDs() {
		held, err := h.publicIPs.PublicForProject(ctx, id, p.ID)
		if err != nil {
			return nil, err
		}
		if len(held) == 0 {
			continue
		}
		offered, err := h.reverseOffered(ctx, id, held)
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(held))
		for _, a := range held {
			ids = append(ids, reversedns.NameID(a.ServiceID, a.IP))
		}
		var stored []reversedns.Name
		if err := h.reverseDNS.Names.Find(ctx, pgdoc.M{"_id": pgdoc.M{"$in": ids}}, &stored); err != nil {
			return nil, err
		}
		names := make(map[string]*reversedns.Name, len(stored))
		for i := range stored {
			names[stored[i].ID] = &stored[i]
		}
		for _, q := range quotaAddresses(rows, id, held) {
			a := held[slices.IndexFunc(held, func(a PublicIP) bool { return a.IP == q.IP && a.NetworkID == q.NetworkID })].reverseAddress()
			n := cmp.Or(names[reversedns.NameID(a.ServiceID, a.IP)], &reversedns.Name{})
			v := PublicAddress{ServiceID: id, NetworkID: a.NetworkID, IP: a.IP, Reverse: reverseNameOf(n, a)}
			v.Resource = PublicAddressResource{ID: q.ResourceID, Kind: q.Kind, Name: q.Name}
			v.Reverse.Offered = offered[a.NetworkID+"/"+a.IP]
			out = append(out, v)
		}
	}
	return out, nil
}

// reverseOffered says which of a provider's addresses, as <networkId>/<ip>, take a reverse name: those of the internet on a network that
// is switched on, that no other such network hands out as well, and that are not in two reverse zones.
func (h *Handler) reverseOffered(ctx context.Context, serviceID string, held []PublicIP) (map[string]bool, error) {
	var on []reversedns.Network
	if err := h.reverseDNS.Networks.Find(ctx, pgdoc.M{"serviceId": serviceID, "on": true}, &on); err != nil || len(on) == 0 {
		return nil, err
	}
	es, err := h.esSvc.Get(ctx, serviceID)
	if errors.Is(err, externalservice.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Switches outlive network edits so existing PTRs can still be removed.
	networks := es.PVENetworkConfig().PublicNetworks
	eligible := map[string]bool{}
	for _, pn := range networks {
		if slices.ContainsFunc(on, func(n reversedns.Network) bool { return n.NetworkID == pn.ID }) {
			eligible[pn.ID] = len(pn.InternetPool()) > 0
		}
	}
	out := map[string]bool{}
	ctx = reversedns.ReadZonesOnce(ctx)
	for _, a := range held {
		ip, err := netip.ParseAddr(a.IP)
		if err != nil || !reversedns.EligibleIP(ip) || !eligible[a.NetworkID] {
			continue
		}
		if slices.ContainsFunc(networks, func(pn externalservice.PVEPublicNetwork) bool {
			_, enabled := eligible[pn.ID]
			return pn.ID != a.NetworkID && enabled && pn.Offers(a.IP)
		}) {
			continue
		}
		if _, err := h.reverseDNS.AddressZone(ctx, serviceID, ip); errors.Is(err, reversedns.ErrAmbiguous) {
			continue
		} else if err != nil {
			return nil, err
		}
		out[a.NetworkID+"/"+a.IP] = true
	}
	return out, nil
}

// publicAddresses is GET /project/{id}/public-addresses.
func (h *Handler) publicAddresses(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	if h.reverseDNS == nil {
		h.fail(w, errNoReverseDNS)
		return
	}
	list, err := h.publicAddressViews(r.Context(), p)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, list)
}

// reverseAddressOf is the address of the request. One that another project has looks like one that is not there.
func (h *Handler) reverseAddressOf(r *http.Request, p *Project) (PublicIP, error) {
	if h.reverseDNS == nil {
		return PublicIP{}, errNoReverseDNS
	}
	if h.publicIPs != nil && p.HasService(chi.URLParam(r, "serviceId")) {
		held, err := h.publicIPs.PublicForProject(r.Context(), chi.URLParam(r, "serviceId"), p.ID)
		if err != nil {
			return PublicIP{}, err
		}
		if i := slices.IndexFunc(held, func(a PublicIP) bool { return a.IP == chi.URLParam(r, "ip") }); i >= 0 {
			return held[i], nil
		}
	}
	return PublicIP{}, httpx.NotFound("Address not found")
}

// answerAddress answers the address as it is now.
func (h *Handler) answerAddress(w http.ResponseWriter, r *http.Request, p *Project, a PublicIP) {
	list, err := h.publicAddressViews(r.Context(), p)
	if err != nil {
		h.fail(w, err)
		return
	}
	i := slices.IndexFunc(list, func(v PublicAddress) bool {
		return v.ServiceID == a.ServiceID && v.NetworkID == a.NetworkID && v.IP == a.IP
	})
	if i < 0 { // released meanwhile
		h.fail(w, httpx.NotFound("Address not found"))
		return
	}
	httpx.OK(w, list[i])
}

func (h *Handler) reverseNameAudit(u *user.User, p *Project, a PublicIP, action, name string) {
	ev := projectEvent(u)
	ev.EventContext, ev.Action, ev.ResourceType = audit.ContextProject, action, "REVERSE_NAME"
	ev.OrganizationID, ev.ProjectID, ev.ResourceID, ev.ResourceDisplayName = p.OrganizationID, p.ID, reversedns.NameID(a.ServiceID, a.IP), a.IP
	ev.ResourceMetadata = map[string]any{"ip": a.IP, "serviceId": a.ServiceID, "name": name}
	ev.Outcome = audit.OutcomeSuccess
	h.audit.LogAsync(ev)
}

// reverseNameSet is PUT /project/{id}/public-addresses/{serviceId}/{ip}/reverse {name}.
func (h *Handler) reverseNameSet(w http.ResponseWriter, r *http.Request) {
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
	a, err := h.reverseAddressOf(r, p)
	if err != nil {
		h.fail(w, err)
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		h.fail(w, httpx.BadRequest("Send the host name for the address"))
		return
	}
	offered, err := h.reverseOffered(r.Context(), a.ServiceID, []PublicIP{a})
	if err != nil {
		h.fail(w, err)
		return
	}
	if !offered[a.NetworkID+"/"+a.IP] {
		h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "Your operator takes no reverse names for this address"))
		return
	}
	name, err := dnsnames.CleanHost(req.Name)
	if err != nil {
		h.fail(w, err)
		return
	}
	if err := h.allowDNSLookup(r.Context(), p.ID, "reverse"); err != nil {
		h.fail(w, err)
		return
	}
	if _, err := h.reverseDNS.Set(r.Context(), a.reverseAddress(), name); errors.Is(err, reversedns.ErrNotHeld) { // released meanwhile
		h.fail(w, httpx.NotFound("Address not found"))
		return
	} else if err != nil {
		h.fail(w, err)
		return
	}
	h.reverseNameAudit(u, p, a, "SET", name)
	h.answerAddress(w, r, p, a)
}

// reverseNameRemove is DELETE of the same path. A suspended project may do it too, and with the network switched off.
func (h *Handler) reverseNameRemove(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	a, err := h.reverseAddressOf(r, p)
	if err != nil {
		h.fail(w, err)
		return
	}
	_, was, err := h.reverseDNS.ClearName(r.Context(), a.reverseAddress())
	if err != nil {
		h.fail(w, err)
		return
	}
	if was != "" {
		h.reverseNameAudit(u, p, a, "REMOVE", was)
	}
	h.answerAddress(w, r, p, a)
}
