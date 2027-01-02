package project

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

const (
	vpnGone           = "Delete this VPN and install it again"
	vpnNetworksAction = "VPN_NETWORKS"
)

// A stale server row or an unreadable pool is not evidence of a lost VM.
func (w *appWork) vpnGone(ctx context.Context) bool {
	if !w.app.Installed || !apps.VPN(w.app.App) || len(w.app.Roles) != 1 || w.ps == nil && w.provider(ctx) != nil {
		return false
	}
	r := w.app.Roles[0]
	there, err := w.ps.AppVMThere(ctx, pve.AppGuest{ProjectID: w.in.ProjectID, ServerID: r.ServerID, UUID: r.UUID})
	return err == nil && !there
}

// The runner holds appLock. Only the first rules pass takes SDN; writeRules
// checkpoints the snapshot before the first change to the VM.
func (h *Handler) vpnSnapshot(ctx context.Context, a *appRow, in *appInstance) (*vpnRun, error) {
	ctx, unlock, err := h.lockSDN(ctx, ctx, 0)
	if err != nil {
		return nil, err
	}
	defer unlock()
	p, err := h.svc.repo.FindByID(ctx, in.ProjectID)
	if err != nil || p == nil || !p.IsEnabled() || !p.HasService(in.ServiceID) || a.NetworkID == "" {
		return nil, errVPNInventory
	}
	es, err := h.esSvc.Get(ctx, in.ServiceID)
	if err != nil {
		return nil, errVPNInventory
	}
	ids, ok := vpnNetworkIDs(a.Values["networks"])
	if !ok {
		return nil, errVPNInventory
	}
	for {
		scope, err := h.vpnCheckMode(ctx, p, es, a.NetworkID, ids, a.App == headscaleApp)
		if err == nil {
			return &vpnRun{NetworkIDs: scope.NetworkIDs, CIDRs: scope.CIDRs, Node: scope.Node}, nil
		}
		// A down-level writer could remove several targets. Only a scoped
		// archive proves removal, never a missing VNet or a recycled range.
		var missing *vpnNetworkError
		if !errors.As(err, &missing) || missing.removedID == "" {
			return nil, err
		}
		i := slices.Index(ids, missing.removedID)
		ids = slices.Delete(ids, i, i+1)
	}
}

func (h *Handler) vpnAppRules(ctx context.Context, a *appRow, in *appInstance, role string) ([]pve.FirewallRule, error) {
	if !apps.VPN(a.App) || len(a.Roles) != 1 || a.Roles[0].Name != role {
		return nil, pve.ErrOtherVM
	}
	if in.Run.VPN == nil {
		if in.Run.Phase != "rules" {
			return nil, errVPNInventory
		}
		snapshot, err := h.vpnSnapshot(ctx, a, in)
		if err != nil {
			return nil, err
		}
		in.Run.VPN = snapshot
	}
	r := a.Roles[0]
	g := pve.AppGuest{ProjectID: in.ProjectID, ServerID: r.ServerID, UUID: r.UUID}
	v := in.Run.VPN
	return h.vpnRules(ctx, g, vpnScope{NetworkIDs: v.NetworkIDs, CIDRs: v.CIDRs, Node: v.Node})
}

func (h *Handler) vpnRules(ctx context.Context, g pve.AppGuest, scope vpnScope) ([]pve.FirewallRule, error) {
	if g.ProjectID == "" || g.ServerID == "" || g.UUID == "" {
		return nil, pve.ErrOtherVM
	}
	if len(scope.CIDRs) > vpnMaxRanges || (len(scope.CIDRs) == 0) != (len(scope.NetworkIDs) == 0) {
		return nil, errVPNInventory
	}
	var rules []pve.FirewallRule
	for _, cidr := range scope.CIDRs {
		if p, ok := vpnIPv4Prefix(cidr); !ok || p.String() != cidr {
			return nil, errVPNInventory
		}
		rules = append(rules, pve.AppVPNRule(cidr))
	}
	return rules, ctx.Err()
}

func (w *appWork) vpnFirewall(ctx context.Context) (pve.AppVPNFirewall, error) {
	r := w.app.Roles[0]
	f := pve.AppVPNFirewall{Bridge: w.app.NetworkID, PublicIP: r.PublicIP, CIDRs: w.in.Run.VPN.CIDRs}
	if len(r.Addresses) != 0 { // never pin a DHCP address learned from the guest
		f.PrivateIP = r.PrivateIP
	}
	// An interrupted attach may have plugged net1 without finishing the seed
	// or address rows. Only the address phase can record it on the role.
	if w.in.Run.Phase == "rules" && r.PublicIP == "" && w.app.PublicNetworkID != "" {
		allocs, err := w.publicIPs.ForRow(ctx, w.in.ProjectID, r.ServerRowID)
		if err != nil {
			return f, err
		}
		for _, a := range allocs {
			if a.NIC == privateNIC && f.PrivateIP != "" && a.IP == f.PrivateIP && a.ServiceID == w.in.ServiceID && a.ServerID == r.ServerID &&
				a.NetworkID == w.app.NetworkID && a.in(r.Addresses) {
				f.Repin = true
			}
			if !a.IsPublic() || a.ServiceID != w.in.ServiceID || a.ServerID != r.ServerID || a.NetworkID != w.app.PublicNetworkID {
				continue
			}
			if f.Attaching || a.CreatedAt == nil {
				return f, pve.ErrOtherVM
			}
			f.PublicIP, f.Attaching = a.IP, true
		}
	}
	return f, nil
}

func (h *Handler) vpnBeforeApply(_ context.Context, _ *cloud.CloudResource, a *appRow, in *appInstance) (map[string]string, error) {
	if in.Run.VPN == nil {
		return nil, errVPNInventory
	}
	env := map[string]string{"FORM_NETWORKS": strings.Join(in.Run.VPN.CIDRs, " ")}
	if prepared, ok := a.Values["prepared"].(bool); ok {
		if a.VPN != nil && a.VPN.PreparedOverride != nil {
			prepared = *a.VPN.PreparedOverride
		}
		env["FORM_PREPARED"] = strconv.FormatBool(prepared)
	}
	return env, nil
}

// appAfterRun supplies copies and publishes them only at the last checkpoint.
func (h *Handler) vpnAfterRun(ctx context.Context, row *cloud.CloudResource, a *appRow, in *appInstance) error {
	v := in.Run.VPN
	ids, ok := vpnNetworkIDs(a.Values["networks"])
	if !ok || v == nil || len(a.Roles) != 1 || !in.Opened || in.Run.Phase != "dns" {
		return errVPNInventory
	}
	w := appWork{Handler: h, proj: &Project{ID: row.ProjectID}, app: a, in: *in}
	if err := w.provider(ctx); err != nil {
		return err
	}
	deny, err := w.appDeny(ctx)
	if err != nil {
		return err
	}
	r := a.Roles[0]
	if err := w.roleVM(ctx, r, func(ctx context.Context, guest pve.AppGuest) error {
		f, err := w.vpnFirewall(ctx)
		if err != nil {
			return err
		}
		return w.ps.VerifyAppVPN(ctx, guest, deny, f, r.Name)
	}); err != nil {
		return err
	}
	if a.VPN == nil {
		a.VPN = &vpnRow{}
	}
	a.VPN.AppliedNetworkIDs, a.VPN.AppliedCIDRs, a.VPN.AppliedVersion = v.NetworkIDs, v.CIDRs, a.Version
	if len(ids) != len(v.NetworkIDs) {
		a.Todo = append(a.Todo, dnsnames.Item{ID: "vpn-networks", Kind: "app", Title: "Removed VPN networks", State: dnsnames.Waiting,
			Values: []dnsnames.LabelValue{}, Message: "A selected network was removed. Only surviving networks are forwarded. Choose the networks again in settings."})
	}
	if in.VPN != nil {
		in.VPN.Status, in.VPN.StatusAt = nil, time.Time{}
	}
	return nil
}

// Use the sync's last firewall result, never a guest or provider call. The
// project and permission masks are applied by appRunView.
func (h *Handler) vpnView(ctx context.Context, row *cloud.CloudResource, a *appRow, in *appInstance) (vpnViewData, error) {
	v := vpnViewData{AppliedCIDRs: []string{}}
	switch a.App {
	case tailscaleApp:
		v.Mode = "tailscale"
		v.ExternalCleanup = "Remove the device from Tailscale and revoke any unused OAuth credentials."
		v.CanSignIn = tailscaleIdle(a, in)
	case headscaleApp:
		v.Mode = "headscale"
		v.ExternalCleanup = "Remove any external identity provider registration and DNS records you manage."
	default:
		return v, errNoApp
	}
	if a.VPN != nil {
		v.AppliedCIDRs = append(v.AppliedCIDRs, a.VPN.AppliedCIDRs...)
		v.AppliedVersion = a.VPN.AppliedVersion
	}
	es, err := h.esSvc.Get(ctx, row.ServiceID)
	if err != nil {
		return v, err
	}
	if egressRefused(es) {
		v.FirewallWarning = "Firewall enforcement is degraded. Stop the VPN and ask your operator to restore enforcement."
	}
	return v, nil
}

// No provider reads or locks on the common path. A missing target counts once:
// after reconciliation it no longer appears in the last applied IDs.
func (h *Handler) vpnDrift(ctx context.Context, projectID, serviceID string, a *appRow) bool {
	ids, ok := vpnNetworkIDs(a.Values["networks"])
	if !ok || !a.Installed || a.Status != "RUNNING" || !apps.VPN(a.App) || a.VPN == nil {
		return false
	}
	var live, cidrs []string
	for _, id := range ids {
		row, err := h.cloud.FindByID(ctx, id)
		if err != nil {
			return false
		}
		if row == nil {
			continue
		}
		if row.ProjectID != projectID || row.ServiceID != serviceID || row.Type != cloud.TypeNetwork {
			return false
		}
		ranges := networkCIDRs(row)
		if len(ranges) == 0 || len(ranges) > vpnMaxRanges {
			return false
		}
		for _, s := range ranges {
			if _, ok := vpnIPv4Prefix(s); !ok {
				return false
			}
		}
		live = append(live, id)
		cidrs = append(cidrs, ranges...)
	}
	slices.Sort(live)
	slices.Sort(cidrs)
	if slices.Equal(live, a.VPN.AppliedNetworkIDs) && slices.Equal(cidrs, a.VPN.AppliedCIDRs) {
		return false
	}
	// An installed app stays RUNNING when the customer stops its server.
	if len(a.Roles) != 1 {
		return false
	}
	r := a.Roles[0]
	row, err := h.cloud.FindByID(ctx, r.ServerRowID)
	if err != nil || !r.matchesServer(row, projectID, serviceID) {
		return false
	}
	server, _ := row.Data["server"].(map[string]any)
	return server["status"] == "ACTIVE"
}

func (h *Handler) vpnQueueDrift(ctx context.Context) {
	if !h.appRuns || h.appShipped(tailscaleApp) == nil && h.appShipped(headscaleApp) == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	type candidate struct {
		ID, RowID, ProjectID, ServiceID string
		App                             appRow
	}
	last := ""
	for ctx.Err() == nil {
		rows, err := h.appInstances.DB().Pool.Query(ctx, `SELECT i.id, r.id, p.id, r.doc->>'serviceId', r.doc#>'{data,app}'
			FROM app_instance i JOIN "cloudResource" r ON r.id=i.doc->>'rowId'
			JOIN project p ON p.id=r.doc->>'projectId'
			WHERE i.id > $1 AND i.doc#>>'{run,jobId}'='' AND p.doc->>'status'=$2
			AND r.doc->>'type'=$3 AND r.doc#>>'{data,app,app}' IN ('vpn-tailscale','vpn-headscale')
			AND r.doc#>>'{data,app,status}'='RUNNING' AND r.doc#>>'{data,app,installed}'='true'
			ORDER BY i.id LIMIT 128`, last, StatusEnabled, cloud.TypeApp)
		if err != nil {
			slog.Warn("app: VPN network changes could not be read")
			return
		}
		page, err := pgx.CollectRows(rows, pgx.RowToStructByPos[candidate])
		if err != nil {
			slog.Warn("app: VPN network changes could not be read")
			return
		}
		for _, c := range page {
			last = c.ID
			if c.ID == c.App.ID && h.appShipped(c.App.App) != nil && h.vpnDrift(ctx, c.ProjectID, c.ServiceID, &c.App) {
				if err := h.vpnQueueChanged(ctx, c.ProjectID, c.RowID, &c.App); err != nil && !errors.Is(err, errNetworkBusy) {
					slog.Warn("app: VPN network change could not be queued", "app", c.ID)
				}
			}
		}
		if len(page) < 128 {
			return
		}
	}
}

func (h *Handler) vpnQueueChanged(ctx context.Context, projectID, rowID string, seen *appRow) error {
	ctx, release, held, err := h.appLock(ctx, seen.ID, 0)
	if err != nil || !held {
		return err
	}
	defer release()
	ctx, unlock, err := h.lockSDN(ctx, ctx, 0)
	if err != nil {
		return err
	}
	defer unlock()
	return h.appInstances.DB().WithTx(ctx, func(tc context.Context) error {
		p, err := h.svc.repo.findForUpdate(tc, projectID)
		if err != nil || p == nil || !p.IsEnabled() {
			return err
		}
		row, a, in, err := h.appRead(tc, projectID, rowID)
		if err != nil || a.ID != seen.ID || !a.UpdatedAt.Equal(seen.UpdatedAt) || in.Run.JobID != "" || !p.HasService(row.ServiceID) {
			return err
		}
		before, _ := vpnNetworkIDs(seen.Values["networks"])
		now, _ := vpnNetworkIDs(a.Values["networks"])
		if !slices.Equal(before, now) || !h.vpnDrift(tc, projectID, row.ServiceID, a) {
			return nil
		}
		current, err := h.appBundle(tc, in)
		if err != nil {
			return err
		}
		in.captureApplied(a, current)
		if err := h.appQueueRun(tc, row, a, in, "repair"); err != nil {
			return err
		}
		in.Run.Action = vpnNetworksAction
		ok, err := h.appInstances.Replace(tc, a.ID, in)
		if err != nil {
			return err
		}
		if !ok {
			return cloud.ErrRowGone
		}
		return h.appSave(tc, row, a)
	})
}
