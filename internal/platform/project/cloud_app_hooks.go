package project

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// appHook is what the platform itself does for an app with a capability. A manifest can ask for a capability, never name
// a hook. A nil method does nothing. The renewal of a certificate calls none of them.
type appHook struct {
	// Check adds to the advisory check, and to a create what it refuses and the node it needs. It writes nothing.
	Check func(context.Context, appHookCheck) (appHookChecked, error)
	// Rules are the firewall rules of one role beside those of the manifest, in the phases rules and open.
	Rules func(ctx context.Context, a *appRow, in *appInstance, role string) ([]pve.FirewallRule, error)
	// BeforeNames runs before showing DNS tasks and again before publishing records.
	BeforeNames func(context.Context, *cloud.CloudResource, *appRow, *appInstance) error
	// BeforeApply gives the prepared values of the guest's environment (apps.Facts.Prepared), right before they are sent.
	BeforeApply func(context.Context, *cloud.CloudResource, *appRow, *appInstance) (map[string]string, error)
	// AfterRun ends the phase dns. What it changes in the app and its instance is stored with the run's last checkpoint,
	// and dropped when it returns an error.
	AfterRun func(context.Context, *cloud.CloudResource, *appRow, *appInstance) error
	// View adds to the detail of one app for somebody who may read it.
	View func(context.Context, *cloud.CloudResource, *appRow, *appInstance) (appHookView, error)
	// Forget drops what the hook keeps of an app, or of all apps of a project when appID is "". It may run again.
	Forget func(ctx context.Context, projectID, appID string) error
}

type appHookCheck struct {
	Project           *Project
	Service           *externalservice.ExternalService
	Manifest          *apps.Manifest
	NetworkID, Bridge string // the NETWORK row of the app's servers and its VNet
	Values            map[string]any
}

type appHookChecked struct {
	Problems []apps.Problem
	Items    []dnsnames.Item
	VPN      *vpnCheckData
	Node     string // "": the placement decides
	vpnScope *vpnScope
}

type appHookView struct {
	Todo      []dnsnames.Item
	VPN       *vpnViewData
	HideLinks bool
}

// vpnCheckData is "vpn" in the answer of a check.
type vpnCheckData struct {
	Networks         []vpnNetwork `json:"networks"`
	StrandedNodes    []string     `json:"strandedNodes"`
	AutoApproverRule string       `json:"autoApproverRule,omitempty"`
	RedirectURI      string       `json:"redirectUri,omitempty"`
}

type vpnNetwork struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	CIDRs []string `json:"cidrs"`
}

// vpnViewData is "vpn" in the detail of an app.
type vpnViewData struct {
	Mode            string           `json:"mode"` // "tailscale" or "headscale"
	AppliedCIDRs    []string         `json:"appliedCidrs"`
	AppliedVersion  string           `json:"appliedVersion"`
	FirewallWarning string           `json:"firewallWarning,omitempty"`
	ExternalCleanup string           `json:"externalCleanup"` // what the customer removes elsewhere after a delete
	CanSignIn       bool             `json:"canSignIn"`
	Policy          []vpnRoutePolicy `json:"policy,omitempty"`
}

type vpnRoutePolicy struct {
	CIDR  string `json:"cidr"`
	State string `json:"state"` // "ready", "no_rule" or "unknown"
}

// vpnRow is data.app.vpn: what the last good run left in effect. What is wanted stands in Values.
type vpnRow struct {
	AppliedNetworkIDs []string `json:"appliedNetworkIds"`
	AppliedCIDRs      []string `json:"appliedCidrs"`
	AppliedVersion    string   `json:"appliedVersion"`
	PreparedOverride  *bool    `json:"preparedOverride,omitempty"`
}

// vpnRun is what one run works with, whatever changes in the networks meanwhile.
type vpnRun struct {
	NetworkIDs []string `json:"networkIds"`
	CIDRs      []string `json:"cidrs"`
	Node       string   `json:"node,omitempty"`
}

// vpnRuntime is the platform's memory of a VPN between two requests. No link, credential or guest output goes in here.
type vpnRuntime struct {
	Status   *pve.VPNStatus `json:"status,omitempty"`
	StatusAt time.Time      `json:"statusAt,omitzero"`
	Device   string         `json:"device,omitempty"` // the last one seen joined, and its account
	Account  string         `json:"account,omitempty"`
	SignIn   *vpnSignIn     `json:"signIn,omitempty"`
}

type vpnSignIn struct {
	OperationID string `json:"operationId"`
	Mode        string `json:"mode"`
	Result      string `json:"result,omitempty"`
}

// appHookOf finds the hook by the capability that the manifest was granted. The VPN apps share one capability and differ
// in what they do, so their hooks have the app's name as well.
func (h *Handler) appHookOf(m *apps.Manifest) appHook { return h.appHookFor(m.Name, m.Needs) }

func (h *Handler) appHookFor(name string, capabilities []string) appHook {
	for _, key := range capabilities {
		if key == apps.VPNNetworks {
			key += "/" + name
		}
		if hook, ok := h.appHooks[key]; ok {
			return hook
		}
	}
	return appHook{}
}

// appShipped is the app of this release under name, nil when there is none. A VPN counts only with its whole hook: one
// without rules or routes would be installed and never work, or reach too much.
func (h *Handler) appShipped(name string) *apps.Bundle {
	b := h.appCatalog[name]
	if b == nil || !apps.VPN(name) {
		return b
	}
	if k := h.appHookOf(&b.Manifest); k.Check == nil || k.Rules == nil || k.BeforeApply == nil || k.AfterRun == nil || k.View == nil {
		return nil
	}
	return b
}

// appRunCheck calls Check with the network's row filled in. Its errors reach the customer and the audit log, so what is
// behind one stays out.
func (h *Handler) appRunCheck(ctx context.Context, c appHookCheck) (out appHookChecked, err error) {
	check := h.appHookOf(c.Manifest).Check
	if check == nil {
		return out, nil
	}
	unavailable := httpx.NewError(503, 503, "The app settings could not be checked right now. Try again.")
	if c.Bridge != "" {
		row, err := h.cloud.FindByServiceIDAndExternalID(ctx, c.Service.ID, c.Bridge)
		if err != nil {
			return out, unavailable
		}
		if !resourceOwnedBy(row, c.Project.ID) || row.Type != cloud.TypeNetwork || c.NetworkID != "" && row.ID != c.NetworkID {
			if apps.VPN(c.Manifest.Name) {
				return out, appConflict("The VPN's attached network changed. Choose one of this project's networks.")
			}
			return out, unavailable
		}
		c.NetworkID = row.ID
	}
	if out, err = check(ctx, c); err != nil {
		var he *httpx.HTTPError
		if errors.As(err, &he) {
			return out, he.WithCause(nil)
		}
		return out, unavailable
	}
	return out, nil
}

// appRunView calls View. An app that cannot be read still shows its row, but no links: they may lead elsewhere by now.
func (h *Handler) appRunView(ctx context.Context, u *user.User, p *Project, m *apps.Manifest, row *cloud.CloudResource, a *appRow, in *appInstance) appHookView {
	view := h.appHookOf(m).View
	if view == nil {
		return appHookView{}
	}
	v, err := view(ctx, row, a, in)
	if err != nil {
		slog.Warn("app: its state cannot be read", "app", a.ID)
		return appHookView{HideLinks: true, Todo: []dnsnames.Item{{ID: "app-state", Kind: "app", Title: "State of the app", Values: []dnsnames.LabelValue{},
			State: dnsnames.Failed, Message: "The state of this app cannot be read right now. Try again in a moment."}}}
	}
	if v.VPN != nil && v.VPN.CanSignIn {
		v.VPN.CanSignIn = v.VPN.Mode == "tailscale" && a.Installed && a.Status != "DELETING" && in.Run.JobID == "" &&
			refuseNewUsage(p) == nil && h.policy.RequireProjectPermission(ctx, u.Sub, p, rbac.ProjectCloudResourceManage) == nil
	}
	return v
}

// appForget has the hook of the app drop what it keeps of it, or every hook what it keeps of the project when a is nil.
// It needs no bundle, which a delete must not depend on. The instance stays until it succeeds: nothing else says that
// there is something left.
func (h *Handler) appForget(ctx context.Context, projectID string, a *appRow) error {
	appID, hooks := "", slices.Collect(maps.Values(h.appHooks))
	if a != nil {
		appID, hooks = a.ID, []appHook{h.appHookFor(a.App, apps.Granted(a.App))}
	}
	failed := false
	for _, hook := range hooks {
		if hook.Forget == nil {
			continue
		}
		if err := hook.Forget(ctx, projectID, appID); err != nil {
			slog.Error("app: its records could not be removed", "project", projectID, "app", appID)
			failed = true
		}
	}
	if failed {
		return httpx.NewError(503, 503, "The records of this app could not be removed yet. Delete it again in a few minutes")
	}
	return nil
}

// appAfterRun calls AfterRun on copies, which the run takes over only when it succeeds: a failed run is stored as well.
func (w *appWork) appAfterRun(ctx context.Context) error {
	after := w.appHookOf(&w.b.Manifest).AfterRun
	if after == nil {
		return nil
	}
	type pending struct {
		App *appRow
		In  appInstance
	}
	raw, err := json.Marshal(pending{w.app, w.in})
	if err != nil {
		return err
	}
	var next pending
	if err := json.Unmarshal(raw, &next); err != nil {
		return err
	}
	if err := after(ctx, w.row, next.App, &next.In); err != nil {
		return err
	}
	w.app, w.in = next.App, next.In
	return nil
}
