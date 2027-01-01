package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/peering"
	"github.com/mutex-solutions/proxcloud/internal/cloud/peertunnel"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type peeringCheck struct {
	OK     bool   `json:"ok"`
	Reason string `json:"reason"`
}

type peeringView struct {
	Enabled             bool                               `json:"enabled"`
	ProviderDisabled    bool                               `json:"providerDisabled"`
	Gateway             *externalservice.PVEPeeringGateway `json:"gateway"`
	SameLocation        peeringCheck                       `json:"sameLocation"`
	Enforced            peeringCheck                       `json:"enforced"`
	LivePeerings        int                                `json:"livePeerings"`
	RemovalErrors       []string                           `json:"removalErrors,omitempty"`
	Drained             bool                               `json:"drained"`
	TunnelRefreshFailed bool                               `json:"tunnelRefreshFailed,omitempty"`
	*peertunnel.View
}

// SetPeerTunnels wires the tunnels to other locations. Without them a peering stays within one location.
func (h *Handler) SetPeerTunnels(t *peertunnel.Tunnels) { h.peerTunnels = t }

func (h *Handler) tunnelConflicts(ctx context.Context) (peertunnel.Conflicts, error) {
	c, err := h.peeringConflicts(ctx)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// Probe outside the providers' lock. A failed read is not a reason to prevent a drain.
func (h *Handler) peeringChecks(ctx context.Context, es *externalservice.ExternalService, v *peeringView) {
	ctx, cancel := context.WithTimeout(ctx, membersTimeout)
	defer cancel()
	var c *pve.Client
	if h.pveFor != nil {
		if s, err := h.pveFor(es); err == nil {
			c = s.C
		}
	}
	n := es.PVENetworkConfig()
	switch {
	case n.Isolation != pve.IsolationShared:
		v.SameLocation.Reason = "Network peering needs shared isolation, not a zone per project."
	case n.CIDRPool == "":
		v.SameLocation.Reason = "Set the tenant address pool (cidrPool) first."
	case n.DefaultZone == "":
		v.SameLocation.Reason = "Set the default network zone first."
	default:
		v.SameLocation.Reason = "Could not read the default zone from Proxmox. Check the provider connection and permissions."
		if c != nil {
			if site, err := c.PeeringSite(ctx, n.DefaultZone); err == nil {
				v.SameLocation.Reason = site.OneLocation
			}
		}
	}
	v.SameLocation.OK = v.SameLocation.Reason == ""
	v.Enforced.Reason = "Could not check the Proxmox firewall. Check the provider connection and permissions."
	if c == nil {
		return
	}
	var problem *pve.NotEnforced
	if err := c.PeeringEnforced(ctx); err == nil {
		v.Enforced = peeringCheck{OK: true}
	} else if errors.As(err, &problem) {
		// The full diagnostic can name customers' machines and firewall groups.
		switch {
		case strings.Contains(problem.Reason, "a VM there names a security group"):
			v.Enforced.Reason = "A missing security group prevents firewall updates. Repair the VM firewall rules first."
		case strings.Contains(problem.Reason, "uses firewall group"):
			v.Enforced.Reason = "A node firewall group permits forwarding before the cluster rules."
		default:
			v.Enforced.Reason = problem.Reason
		}
	}
}

// peeringProvider is the Proxmox provider of a peering route, for an operator with perm.
func (h *Handler) peeringProvider(w http.ResponseWriter, r *http.Request, perm string) (*externalservice.ExternalService, bool) {
	if rc := httpx.FromRequest(r); rc == nil || rc.ProjectToken != nil {
		httpx.WriteError(w, httpx.Forbidden("An operator account is required"))
		return nil, false
	}
	if !h.require(w, r, perm) {
		return nil, false
	}
	id := chi.URLParam(r, "id")
	es, ok := h.loadServiceOr(w, r, id)
	if ok && !es.IsProxmox() {
		httpx.WriteError(w, serviceNotFoundErr(id))
		ok = false
	}
	return es, ok
}

// peeringChange is what a PUT or a drain asks for. Nil = as it is.
type peeringChange struct {
	enabled    *bool
	gateway    *externalservice.PVEPeeringGateway // with setGateway; nil = none
	setGateway bool
	drain      string // the scope
}

// decodePeering reads the body of a PUT or a drain. It has answered when ok is false.
func decodePeering(w http.ResponseWriter, r *http.Request, drain bool) (c peeringChange, ok bool) {
	var body pgdoc.M
	if !decodeStrictBody(w, r, &body) {
		return c, false
	}
	if drain {
		c.drain, _ = body["scope"].(string)
		if len(body) != 1 || c.drain != "all" && c.drain != "locations" {
			httpx.WriteError(w, httpx.BadRequest(`Send {"scope":"all"} to end all peerings here, or {"scope":"locations"} for those with other locations.`))
			return c, false
		}
		return c, true
	}
	known := 0
	if on, isBool := body["enabled"].(bool); isBool {
		c.enabled = &on
		known++
	}
	if raw, sent := body["gateway"]; sent {
		c.setGateway = true
		known++
		if raw != nil {
			c.gateway = &externalservice.PVEPeeringGateway{}
			g := struct {
				Node    string `json:"node"`
				Address string `json:"address"`
				Port    int    `json:"port"`
			}{}
			d := json.NewDecoder(strings.NewReader(asJSON(raw)))
			d.DisallowUnknownFields()
			if d.Decode(&g) != nil {
				httpx.WriteError(w, httpx.BadRequest("A gateway has an address, a port and, if you like, the node."))
				return c, false
			}
			c.gateway.Node, c.gateway.Address, c.gateway.Port = g.Node, g.Address, g.Port
		}
	}
	if known == 0 || known != len(body) {
		httpx.WriteError(w, httpx.BadRequest("Send enabled: true or false, or gateway: null or its address and port."))
		return c, false
	}
	return c, true
}

func (h *Handler) providerPeering(w http.ResponseWriter, r *http.Request) {
	write, drain := r.Method != http.MethodGet, r.Method == http.MethodPost
	perm := "admin:service:read"
	if write {
		perm = externalServiceManagePerm
	}
	es, ok := h.peeringProvider(w, r, perm)
	if !ok {
		return
	}
	var change peeringChange
	if write {
		if change, ok = decodePeering(w, r, drain); !ok {
			return
		}
	}
	enable := change.enabled != nil && *change.enabled
	ctx, id := r.Context(), es.ID
	var v peeringView
	if enable {
		if es.IsDisabled() {
			httpx.WriteError(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "This provider is disabled. Enable it before switching on peering."))
			return
		}
		h.peeringChecks(ctx, es, &v)
		for _, check := range []peeringCheck{v.SameLocation, v.Enforced} {
			if !check.OK {
				httpx.WriteError(w, httpx.NewError(http.StatusConflict, http.StatusConflict, check.Reason))
				return
			}
		}
	}
	var err error
	save := func(ctx context.Context, unchanged func(context.Context) error) error {
		return h.compared(ctx, func(ctx context.Context) error {
			if unchanged != nil {
				if err := unchanged(ctx); err != nil {
					return err
				}
			}
			var row externalservice.ExternalService
			if found, err := h.repo.c(externalServiceCollection).GetForUpdate(ctx, id, &row); err != nil {
				return err
			} else if !found || row.ID != id || !row.IsProxmox() {
				return serviceNotFoundErr(id)
			}
			if enable && (externalservice.RawPVEObservationGeneration(&row) != es.ObservationGeneration || !samePeeringNetwork(es, &row)) {
				return httpx.NewError(http.StatusConflict, http.StatusConflict, "The location changed during the check. Try again.")
			}
			if !enable {
				es = h.esSvc.Decrypt(&row)
			}
			return h.savePeering(ctx, &row, &v, change)
		})
	}
	switch {
	case change.setGateway && h.peerTunnels == nil:
		err = httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Tunnels between locations are not configured in this portal")
	case change.setGateway:
		err = h.peerTunnels.SetGateway(ctx, id, change.gateway, h.tunnelConflicts, func(ctx context.Context, g *externalservice.PVEPeeringGateway, unchanged func(context.Context) error) error {
			change.gateway = g
			return save(ctx, unchanged)
		})
	case write:
		err = save(ctx, nil)
	default:
		// The switch and the count from one snapshot: "drained" must have been true at some moment.
		err = h.repo.db.WithTx(ctx, func(ctx context.Context) error {
			tx, err := h.repo.db.Tx(ctx)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ"); err != nil {
				return err
			}
			if es, err = h.esSvc.Get(ctx, id); err != nil {
				return err
			}
			now := es.PVENetworkConfig().Peering
			v.Enabled, v.Gateway = now.Enabled, now.Gateway
			return v.readLive(ctx, h.repo.db, id)
		})
		if errors.Is(err, externalservice.ErrNotFound) {
			err = serviceNotFoundErr(id)
		}
	}
	if httpx.WriteError(w, err) {
		return
	}
	v.ProviderDisabled = es.IsDisabled()
	var wg sync.WaitGroup
	if !enable {
		wg.Go(func() { h.peeringChecks(ctx, es, &v) })
	}
	if h.peerTunnels != nil {
		var tunnels peertunnel.View
		tunnels, err = h.peerTunnels.View(ctx, id, h.tunnelConflicts)
		if err == nil {
			v.View = &tunnels
		}
	}
	wg.Wait()
	if err != nil {
		if !write {
			httpx.WriteError(w, err)
			return
		}
		// The write has committed. A failed refresh does not undo it or establish a tunnel count.
		v.TunnelRefreshFailed = true
	}
	v.Drained = !v.Enabled && v.LivePeerings == 0
	if drain {
		httpx.Raw(w, http.StatusAccepted, httpx.Response[peeringView]{Data: &v})
	} else {
		httpx.OK(w, v)
	}
}

// peeringTunnel answers the gateway command, after its firewall rules were written and read back, or applies what the
// command saved. The audit log has who did it and at which location, and nothing of the script.
func (h *Handler) peeringTunnel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	es, ok := h.peeringProvider(w, r, externalServiceManagePerm)
	if !ok {
		return
	}
	if h.peerTunnels == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Tunnels between locations are not configured in this portal")
		return
	}
	audit.RecordAction(r.Context(), audit.ActionRun)
	if strings.HasSuffix(r.URL.Path, "/apply") {
		if !httpx.WriteError(w, h.peerTunnels.Apply(r.Context(), es.ID)) {
			httpx.OK(w, map[string]bool{"applied": true})
		}
		return
	}
	command, err := h.peerTunnels.Command(r.Context(), es.ID, h.tunnelConflicts, h.compared)
	if !httpx.WriteError(w, err) {
		httpx.OK(w, command)
	}
}

func (v *peeringView) readLive(ctx context.Context, db *pgdoc.DB, id string) error {
	live, err := peering.NewRepo(db).Live(ctx, id, "")
	if err != nil {
		return err
	}
	v.LivePeerings = len(live)
	v.RemovalErrors = nil
	for _, p := range live {
		if p.State == peering.Removing && p.LastError != "" {
			v.RemovalErrors = append(v.RemovalErrors, p.LastError)
		}
	}
	slices.Sort(v.RemovalErrors)
	v.RemovalErrors = slices.Compact(v.RemovalErrors)
	return nil
}

// Both locks are held. EndAll changes ACTIVE to REMOVING, which still counts
// until the rules have been read back as gone.
func (h *Handler) savePeering(ctx context.Context, row *externalservice.ExternalService, v *peeringView, c peeringChange) error {
	if err := v.readLive(ctx, h.repo.db, row.ID); err != nil {
		return err
	}
	was := row.PVENetworkConfig().Peering
	now := was
	if c.enabled != nil {
		now.Enabled = *c.enabled
		if !now.Enabled && v.LivePeerings > 0 {
			return livePeeringConflict(v.LivePeerings)
		}
	}
	if c.setGateway {
		now.Gateway = c.gateway
	}
	switch c.drain {
	case "all":
		now.Enabled = false
	case "locations":
		if was.Gateway == nil {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "This location has no gateway, so it has no connections with other locations.")
		}
		g := *was.Gateway
		g.Draining = true
		now.Gateway = &g
	}
	v.Enabled, v.Gateway = now.Enabled, now.Gateway
	const field = "config.network.peering."
	before, after := pgdoc.M{}, pgdoc.M{}
	if c.drain == "all" || c.enabled != nil {
		before[field+"enabled"], after[field+"enabled"] = was.Enabled, now.Enabled
	}
	var unset []string
	if c.drain == "locations" || c.setGateway {
		before[field+"gateway"], after[field+"gateway"] = was.Gateway, now.Gateway
		if now.Gateway == nil {
			unset = []string{field + "gateway"}
		}
	}
	// jsonb_set needs every parent. Create only the missing ones on the locked row.
	network, _ := row.Config["network"].(map[string]any)
	set := pgdoc.M{}
	if network["peering"] == nil {
		block := pgdoc.M{"enabled": now.Enabled}
		if now.Gateway != nil {
			block["gateway"] = now.Gateway
		}
		unset = nil
		if set["config.network.peering"] = block; row.Config["network"] == nil {
			set = pgdoc.M{"config.network": pgdoc.M{"peering": block}}
		}
	} else {
		maps.Copy(set, after)
		if len(unset) > 0 {
			delete(set, unset[0])
		}
	}
	if _, err := h.repo.c(externalServiceCollection).SetByID(ctx, row.ID, set, unset); err != nil {
		return err
	}
	if c.drain != "" {
		ended, err := peering.NewRepo(h.repo.db).EndAll(ctx, row.ID, c.drain == "locations")
		if err != nil {
			return err
		}
		after["peeringsEnded"] = ended
		audit.RecordAction(ctx, audit.ActionUpdate)
	}
	audit.RecordSnapshots(ctx, before, after)
	return nil
}

func samePeeringNetwork(a, b *externalservice.ExternalService) bool {
	old, next := a.PVENetworkConfig(), b.PVENetworkConfig()
	zone := func(es *externalservice.ExternalService) any {
		n, _ := es.Config["network"].(map[string]any)
		zones, _ := n["zones"].(map[string]any)
		return zones[old.DefaultZone]
	}
	return old.CIDRPool == next.CIDRPool && old.Isolation == next.Isolation && old.DefaultZone == next.DefaultZone && reflect.DeepEqual(zone(a), zone(b))
}

func livePeeringConflict(n int) error {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf("Live peerings: %d. Use drain to end them and wait until the location is drained.", n))
}

// Under PVEProvidersLock, shared with Activate. A nil after means deletion.
func (h *Handler) checkPeeringProvider(ctx context.Context, id string, before, after *externalservice.ExternalService) error {
	if !before.IsProxmox() || after != nil && samePeeringNetwork(before, after) {
		return nil
	}
	n, _ := before.Config["network"].(map[string]any)
	settings, _ := n["peering"].(map[string]any)
	if settings["gateway"] != nil {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "Drain the location and remove its peering gateway first.")
	}
	live, err := peering.NewRepo(h.repo.db).Live(ctx, id, "")
	if err == nil && len(live) > 0 {
		return livePeeringConflict(len(live))
	}
	return err
}
