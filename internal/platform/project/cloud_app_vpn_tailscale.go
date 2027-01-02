package project

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	tailscaleApp      = "vpn-tailscale"
	vpnStatusTTL      = 5 * time.Second
	tailscaleMachines = "https://login.tailscale.com/admin/machines"
)

var (
	errVPNSignInState  = appConflict("The router is not ready for this sign-in operation. Refresh its status and try again.")
	errVPNSignInAway   = httpx.NewError(503, 503, "The router did not answer. Check that its server is running and try again. If retrying, use the same operation ID.")
	errVPNSignInNoLink = httpx.NewError(503, 503, "No sign-in link arrived from Tailscale. Check that the router can reach login.tailscale.com and controlplane.tailscale.com over HTTPS, then try again.")
)

type tailscaleSignInRequest struct {
	Mode           string `json:"mode"`
	OperationID    string `json:"operationId"`
	ExpectedNodeID string `json:"expectedNodeId,omitempty"`
}

type tailscaleStatus struct {
	State       string           `json:"state"`
	Routes      []vpnRoutePolicy `json:"routes"`
	Expiry      pve.VPNExpiry    `json:"expiry"`
	Account     string           `json:"account,omitempty"`
	Machine     string           `json:"machine,omitempty"`
	NodeID      string           `json:"nodeId,omitempty"`
	MachinesURL string           `json:"machinesUrl"`
	CanSignIn   bool             `json:"canSignIn"`
}

func (h *Handler) appTailscale(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	signIn := r.Method == http.MethodPost
	perm := rbac.ProjectCloudResourceRead
	if signIn {
		perm = rbac.ProjectCloudResourceManage
	}
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	p, ok := h.project(w, r, u, perm)
	if !ok {
		return
	}
	// Only the trusted Tailscale runtime hook activates these routes. Offers gate new installs only.
	if !h.appRuns || h.appShipped(tailscaleApp) == nil {
		h.fail(w, errNoApp)
		return
	}
	rid := chi.URLParam(r, "rid")
	row, a, _, err := h.tailscaleAppRead(r.Context(), p, rid)
	if httpx.WriteError(w, err) {
		return
	}
	var req tailscaleSignInRequest
	if signIn {
		if !vpnRequestHTTPS(r) {
			h.fail(w, httpx.BadRequest("Tailscale sign-in requires HTTPS."))
			return
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		dec.DisallowUnknownFields()
		if dec.Decode(&req) != nil || dec.Decode(&struct{}{}) != io.EOF || !pve.ValidVPNSignIn(req.OperationID, req.Mode, req.ExpectedNodeID) {
			h.fail(w, httpx.BadRequest("Supply a sign-in mode, a canonical operation UUID, and the expected node ID only for other-account."))
			return
		}
	}
	// Allow either request to wait out a live status read on another replica.
	ctx, release, held, err := h.appLock(r.Context(), a.ID, appLockWait)
	if httpx.WriteError(w, err) {
		return
	}
	if !held {
		h.fail(w, appConflict("This app is busy. Try again in a moment."))
		return
	}
	defer release()

	id, service := a.ID, row.ServiceID
	p, err = h.svc.getProject(ctx, u.Sub, p.ID, perm)
	if httpx.WriteError(w, err) || httpx.WriteError(w, h.policy.RequireProjectPermission(ctx, u.Sub, p, perm)) {
		return
	}
	row, a, in, err := h.tailscaleAppRead(ctx, p, rid)
	if httpx.WriteError(w, err) {
		return
	}
	if a.ID != id || row.ServiceID != service {
		h.fail(w, errNoApp)
		return
	}
	if !signIn {
		manage := h.policy.RequireProjectPermission(ctx, u.Sub, p, rbac.ProjectCloudResourceManage) == nil
		out, err := h.tailscaleStatus(ctx, u, p, row, a, in, manage)
		if !httpx.WriteError(w, err) {
			httpx.OK(w, out)
		}
		return
	}
	link, err := h.tailscaleSignIn(ctx, u, p, row, a, in, req)
	if !httpx.WriteError(w, err) {
		httpx.OK(w, struct {
			URL string `json:"url"`
		}{link})
	}
}

func vpnRequestHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	// The ingress overwrites this header. Never accept it from a public peer of the API listener.
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	ip := peer.Addr().Unmap()
	return err == nil && (ip.IsPrivate() || ip.IsLoopback()) && slices.Equal(r.Header.Values("X-Forwarded-Proto"), []string{"https"})
}

func (h *Handler) tailscaleAppRead(ctx context.Context, p *Project, rid string) (*cloud.CloudResource, *appRow, *appInstance, error) {
	row, a, in, err := h.appRead(ctx, p.ID, rid)
	if err != nil {
		return nil, nil, nil, err
	}
	if a.App != tailscaleApp || in.ID != a.ID || !p.HasService(row.ServiceID) {
		return nil, nil, nil, errNoApp
	}
	return row, a, in, nil
}

func tailscaleIdle(a *appRow, in *appInstance) bool {
	return a.Installed && (a.Status == "RUNNING" || a.Status == "FAILED") && in.Run.JobID == ""
}

func (h *Handler) tailscaleGuest(ctx context.Context, row *cloud.CloudResource, a *appRow) (pve.AppGuest, error) {
	if len(a.Roles) != 1 || a.Roles[0].Name != "router" {
		return pve.AppGuest{}, errVPNSignInState
	}
	role := a.Roles[0]
	server, err := h.cloud.FindByID(ctx, role.ServerRowID)
	if err != nil {
		return pve.AppGuest{}, errVPNSignInAway
	}
	if !role.matchesServer(server, row.ProjectID, row.ServiceID) {
		return pve.AppGuest{}, errVPNSignInState
	}
	return pve.AppGuest{ProjectID: row.ProjectID, ServerID: role.ServerID, UUID: role.UUID}, nil
}

func (h *Handler) tailscaleProvider(ctx context.Context, service string) (*pve.Service, error) {
	es, err := h.esSvc.Get(ctx, service)
	if err != nil || es == nil || !es.IsProxmox() || h.pveFor == nil {
		return nil, errVPNSignInAway
	}
	ps, err := h.pveFor(es)
	if err != nil || ps == nil {
		return nil, errVPNSignInAway
	}
	return ps, nil
}

func (h *Handler) tailscaleStatus(ctx context.Context, u *user.User, p *Project, row *cloud.CloudResource, a *appRow, in *appInstance, manage bool) (tailscaleStatus, error) {
	status := pve.VPNStatus{State: pve.VPNUnknown, Expiry: pve.VPNExpiry{State: "unknown"}}
	if !p.IsEnabled() || a.Status == "DELETING" {
		status.State = pve.VPNStopped
	}
	if status.State == pve.VPNStopped || !tailscaleIdle(a, in) {
		return projectTailscaleStatus(a, status, false), nil
	}
	g, err := h.tailscaleGuest(ctx, row, a)
	if err != nil {
		return projectTailscaleStatus(a, status, false), nil
	}
	v := vpnInstance(in)
	if age := time.Since(v.StatusAt); v.Status != nil && age >= 0 && age < vpnStatusTTL && !v.StatusAt.Before(a.UpdatedAt) {
		return projectTailscaleStatus(a, *v.Status, manage), nil
	}
	ps, err := h.tailscaleProvider(ctx, row.ServiceID)
	if err != nil {
		status.State = pve.VPNUnreachable
	} else if live, err := ps.AppVPNStatus(ctx, g); err == nil {
		status = live
	} else if !errors.Is(err, pve.ErrVPNIneligible) {
		status.State = pve.VPNUnreachable
	}
	v.Status, v.StatusAt = &status, time.Now().UTC()
	var event string
	if status.State == pve.VPNJoined && status.NodeID != "" &&
		(status.NodeID != v.Device || status.Account != "" && status.Account != v.Account) {
		v.Device, v.Account = status.NodeID, status.Account
		event = "APP_VPN_JOINED"
	}
	if err := h.saveTailscaleRuntime(ctx, u, p, row, in, event, ""); err != nil {
		return tailscaleStatus{}, err
	}
	return projectTailscaleStatus(a, status, manage), nil
}

func projectTailscaleStatus(a *appRow, v pve.VPNStatus, manage bool) tailscaleStatus {
	out := tailscaleStatus{State: v.State, Expiry: v.Expiry, Routes: []vpnRoutePolicy{}, Account: v.Account, Machine: v.Machine,
		MachinesURL: tailscaleMachines, CanSignIn: manage && (v.State == pve.VPNNeedsLogin || v.State == pve.VPNJoined && v.NodeID != "")}
	if manage {
		out.NodeID = v.NodeID
	}
	if v.Address != "" {
		out.MachinesURL += "/" + v.Address // PVE projection already checked this is an overlay IPv4 address.
	}
	if a.VPN != nil {
		for _, cidr := range a.VPN.AppliedCIDRs {
			prefix, err := netip.ParsePrefix(cidr)
			if err != nil || !prefix.Addr().Is4() || prefix != prefix.Masked() {
				continue
			}
			state := "unknown"
			if v.State == pve.VPNJoined && v.AllowedIPs != nil {
				state = "pending"
				if slices.Contains(v.AllowedIPs, prefix) {
					state = "approved"
				}
			}
			out.Routes = append(out.Routes, vpnRoutePolicy{CIDR: cidr, State: state})
		}
	}
	return out
}

func (h *Handler) tailscaleSignIn(ctx context.Context, u *user.User, p *Project, row *cloud.CloudResource, a *appRow, in *appInstance, req tailscaleSignInRequest) (string, error) {
	if err := refuseNewUsage(p); err != nil {
		return "", err
	}
	if !p.IsEnabled() || !tailscaleIdle(a, in) {
		return "", errVPNSignInState
	}
	g, err := h.tailscaleGuest(ctx, row, a)
	if err != nil {
		return "", err
	}
	ps, err := h.tailscaleProvider(ctx, row.ServiceID)
	if err != nil {
		return "", err
	}
	v := vpnInstance(in)
	repeat := v.SignIn != nil && v.SignIn.OperationID == req.OperationID
	if repeat && v.SignIn.Mode != req.Mode {
		return "", errVPNSignInState
	}
	// Do not use the five-second cache for a mutation. The guest checks again under flock.
	live, err := ps.AppVPNStatus(ctx, g)
	if err != nil {
		return "", vpnSignInError(err)
	}
	if req.Mode == "other-account" && !repeat {
		if live.State != pve.VPNJoined || live.NodeID != req.ExpectedNodeID {
			return "", errVPNSignInState
		}
	} else if live.State != pve.VPNNeedsLogin {
		// In particular, a repeat cannot log out a still-running or newly joined router.
		return "", errVPNSignInState
	}
	v.Status, v.StatusAt = nil, time.Time{}
	event := ""
	if !repeat {
		v.SignIn = &vpnSignIn{OperationID: req.OperationID, Mode: req.Mode}
		event = "APP_VPN_SIGN_IN"
	}
	// Commit the intent ahead of exec: a different replica can get the retry after the agent's response is lost.
	if err := h.saveTailscaleRuntime(ctx, u, p, row, in, event, req.Mode); err != nil {
		return "", err
	}
	link, err := ps.AppVPNSignIn(ctx, g, req.OperationID, req.Mode, req.ExpectedNodeID)
	if err != nil && !errors.Is(err, pve.ErrVPNNoLink) {
		return "", vpnSignInError(err)
	}
	v.SignIn.Result = "link_ready"
	if err != nil {
		v.SignIn.Result = "no_link"
	}
	// Exit 4 confirms without-rule has been applied even when Tailscale does not answer.
	saveErr := h.appInstances.DB().WithTx(ctx, func(tc context.Context) error {
		if req.Mode == "without-rule" {
			if a.VPN == nil {
				a.VPN = &vpnRow{}
			}
			off := false
			a.VPN.PreparedOverride = &off
			if err := h.appSave(tc, row, a); err != nil {
				return err
			}
		}
		return h.saveTailscaleRuntime(tc, u, p, row, in, "", "")
	})
	if saveErr != nil {
		return "", errVPNSignInAway
	}
	if err != nil {
		return "", vpnSignInError(err)
	}
	return link, nil
}

func vpnSignInError(err error) error {
	switch {
	case errors.Is(err, pve.ErrVPNIneligible):
		return errVPNSignInState
	case errors.Is(err, pve.ErrVPNNoLink):
		return errVPNSignInNoLink
	default:
		return errVPNSignInAway
	}
}

func vpnInstance(in *appInstance) *vpnRuntime {
	if in.VPN == nil {
		in.VPN = &vpnRuntime{}
	}
	return in.VPN
}

func (h *Handler) saveTailscaleRuntime(ctx context.Context, u *user.User, p *Project, row *cloud.CloudResource, in *appInstance, event, verb string) error {
	if err := h.appInstances.DB().WithTx(ctx, func(tc context.Context) error {
		if ok, err := h.appInstances.Replace(tc, in.ID, in); err != nil || !ok {
			return errVPNSignInAway
		}
		if event != "" {
			ev := newCloudResourceEvent(u, p, event, verb, row)
			if event == "APP_VPN_JOINED" { // u only read the status first, which may be anybody with read access
				system := audit.SystemEvent()
				ev.Actor, ev.RequestInterface = system.Actor, system.RequestInterface
			}
			return h.audit.Log(tc, ev)
		}
		return nil
	}); err != nil {
		return errVPNSignInAway
	}
	return nil
}
