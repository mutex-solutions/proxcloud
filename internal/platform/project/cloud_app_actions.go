package project

import (
	"context"
	"reflect"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type appChange struct {
	Values     map[string]any      `json:"values"`
	Regenerate []string            `json:"regenerate"`
	Replace    map[string][]string `json:"replace"`
	CloudName  *bool               `json:"cloudName"`
	Version    string              `json:"version"`
}

// The row resolved by cloudAction is only the address of the lock. A run or
// delete on another replica may have changed everything else in the meantime.
func (h *Handler) pveAppAction(ctx context.Context, u *user.User, p *Project, cr *cloud.CloudResource, action string, data map[string]any) (*cloud.CloudResource, error) {
	if !h.appRuns {
		return nil, errNoApp
	}
	id := strings.TrimPrefix(cr.ExternalID, "app-")
	// The app's page reads a VPN's state under this lock every few seconds. A run is refused by its job below.
	ctx, release, held, err := h.appLock(ctx, id, appLockWait)
	if err != nil {
		return nil, err
	}
	if !held {
		return nil, appConflict("This app is being changed. Try again in a moment.")
	}
	defer release()
	row, a, in, err := h.appRead(ctx, p.ID, cr.ID)
	if err != nil {
		return nil, err
	}
	if a.ID != id || row.ServiceID != cr.ServiceID {
		return nil, errNoApp
	}
	if a.Status == "DELETING" {
		return nil, appConflict("This app is being deleted.")
	}
	current, err := h.appBundle(ctx, in)
	if err != nil {
		return nil, err
	}
	if err := h.appCertificateAccess(ctx, u, p, current); err != nil {
		return nil, err
	}
	if in.Run.JobID != "" && !(a.Status == "WAITING" && in.Run.Phase == "certificate") {
		return nil, appConflict("This app already has a run in progress.")
	}
	var input appChange
	for key, value := range data {
		if value == nil || !(key == "values" || action == "UPDATE" && key == "version" ||
			action == "SET_VALUES" && (key == "regenerate" || key == "replace" || key == "cloudName")) {
			return nil, httpx.BadRequest("Unexpected app action field.")
		}
	}
	if decodeInto(data, &input) != nil || action == "SET_VALUES" && input.Values == nil {
		return nil, httpx.BadRequest("Check the format of the app settings.")
	}
	o := &appOrder{app: *a, bundle: current}
	reason := "settings"
	switch action {
	case "RETRY":
		reason = "repair"
		once := current.Manifest.OnceKeys("")
		for key := range input.Values {
			if !slices.Contains(once, key) {
				return nil, httpx.BadRequest("Only one-time secrets can be supplied on retry.")
			}
		}
	case "SET_VALUES":
		if input.CloudName != nil {
			if *input.CloudName {
				if err := h.appChooseName(ctx, o, input.Values); err != nil {
					return nil, err
				}
			} else {
				o.app.CloudName = ""
			}
		}
	case "UPDATE":
		reason = "update"
		o.bundle = h.appShipped(a.App)
		if o.bundle == nil || input.Version != o.bundle.Manifest.Version || !apps.Newer(input.Version, a.Version) {
			return nil, appConflict("Choose the newer app version in this release.")
		}
		if err := h.appCertificateAccess(ctx, u, p, o.bundle); err != nil {
			return nil, err
		}
		if err := o.updateRoles(); err != nil {
			return nil, err
		}
	default:
		return nil, httpx.BadRequest("Unknown app action.")
	}
	if !a.Installed {
		reason = "install" // also with other settings or a newer version: no run has finished the install yet
	}
	in.captureApplied(a, current)
	fields, err := h.appChangeValues(ctx, a, in, o, &current.Manifest, action, input)
	if err != nil {
		return nil, err
	}
	if apps.VPN(a.App) {
		w := appWork{Handler: h, app: a, in: *in}
		if in.Run.JobID == "" && w.vpnGone(ctx) {
			a.Status, a.Message = "FAILED", vpnGone
			if err := h.appSave(ctx, row, a); err != nil {
				return nil, err
			}
			return nil, appConflict(vpnGone)
		}
		var unlock func()
		ctx, unlock, err = h.lockSDN(ctx, ctx, SDNRequestWait)
		if err != nil {
			return nil, err
		}
		defer unlock()
		es, err := h.esSvc.Get(ctx, row.ServiceID)
		if err != nil {
			return nil, errVPNInventory
		}
		checked, err := h.appRunCheck(ctx, appHookCheck{Project: p, Service: es, Manifest: &o.bundle.Manifest, Bridge: a.NetworkID, Values: o.app.Values})
		if err != nil {
			return nil, err
		}
		if len(checked.Problems) != 0 {
			return nil, httpx.NewError(409, 409, "Check the VPN networks.").WithDetails(map[string]any{"problems": checked.Problems})
		}
	}
	// Keep live DNS checks outside the database transaction. Recheck the
	// project under its write lock before committing the entire new order.
	err = h.appInstances.DB().WithTx(ctx, func(tc context.Context) error {
		live, err := h.svc.repo.findForUpdate(tc, p.ID)
		if err != nil {
			return err
		}
		if live == nil || !live.HasService(row.ServiceID) {
			return errNoApp
		}
		if err := refuseNewUsage(live); err != nil {
			return err
		}
		if err := h.policy.RequireProjectPermission(tc, u.Sub, live, rbac.ProjectCloudResourceManage); err != nil {
			return err
		}
		if err := h.appCertificateAccess(tc, u, live, current, o.bundle); err != nil {
			return err
		}
		for _, role := range a.Roles {
			server, archived, err := h.appServerRow(tc, live, row.ServiceID, role.ServerRowID)
			if err != nil {
				return err
			}
			if server == nil || role.UUID != "" && (archived || !role.matchesServer(server, live.ID, row.ServiceID)) {
				return appConflict(appOperatorSays)
			}
		}
		if action == "UPDATE" {
			if err := h.appSaveBundle(tc, o.bundle); err != nil {
				return err
			}
			in.Bundle = o.bundle.Digest
		}
		// A replaced job completes without calling end. Record its own actor and
		// changed fields before assigning this request's actor and job.
		if in.Run.JobID != "" && h.audit != nil {
			ev := in.runEvent(live, row)
			ev.ResourceMetadata["replaced"] = true
			if err := h.audit.Log(tc, ev); err != nil {
				return err
			}
		}
		in.By, in.ByName, in.ByServiceAccount, in.Credential = u.Sub, u.FullName(), u.ServiceAccount, u.Credential
		o.app.Todo = nil
		if err := h.appQueueRun(tc, row, &o.app, in, reason); err != nil {
			return err
		}
		in.Run.Action, in.Run.Fields = action, fields
		ok, err := h.appInstances.Replace(tc, id, in)
		if err != nil {
			return err
		}
		if !ok {
			return errNoApp
		}
		return h.appSave(tc, row, &o.app)
	})
	return row, err
}

// Capture the working inputs before a change can replace the sealed blobs.
// A retry or a correction to a pending change must not replace them again.
func (in *appInstance) captureApplied(a *appRow, current *apps.Bundle) {
	if a.Status != "RUNNING" {
		return
	}
	last := &appApplied{}
	last.Links, _, _ = current.Manifest.Finish(a.facts(nil))
	if appUsesCertificates(current) {
		last.Bundle, last.Values = in.Bundle, a.Values
		last.KeyID, last.Form, last.Generated = in.KeyID, in.Form, in.Generated
	}
	in.Applied = last
}

// Scripts run in manifest order. Keep each server with its role even if the
// new bundle changes that order. An update cannot add or remove servers.
func (o *appOrder) updateRoles() error {
	m := &o.bundle.Manifest
	roles := make([]appRole, 0, len(m.Roles))
	for _, r := range m.Roles {
		i := slices.IndexFunc(o.app.Roles, func(old appRole) bool { return old.Name == r.Name })
		if i < 0 || len(m.Roles) != len(o.app.Roles) {
			return appConflict("This version changes the app's roles. To use it, install it anew.")
		}
		roles = append(roles, o.app.Roles[i])
	}
	o.app.Roles, o.app.Version, o.app.Title = roles, m.Version, m.Title
	return nil
}

func (h *Handler) appChangeValues(ctx context.Context, old *appRow, in *appInstance, o *appOrder, current *apps.Manifest, action string, input appChange) ([]string, error) {
	form, generated, err := h.appOpen(in)
	if err != nil {
		return nil, errLBCertNoKey
	}
	if action == "RETRY" && len(input.Values) == 0 && (old.Installed || len(in.OnceGone) == 0) {
		// Replay the exact inputs, including any deliberately cleared defaults.
		return nil, nil
	}
	m := o.bundle.Manifest
	m.Form = slices.Clone(m.Form)
	values := input.Values
	if values == nil {
		values = map[string]any{}
	}
	for i, f := range m.Form {
		// A field introduced by an update can be set for the first time,
		// including a new required secret or a field fixed from then on.
		if action == "UPDATE" && !slices.ContainsFunc(current.Form, func(prev apps.Field) bool { return prev.Key == f.Key }) {
			m.Form[i].Fixed = false
		} else if old.Installed && f.Once || action == "RETRY" && vpnOnceOptional(old, in, f) {
			m.Form[i].Required = false
		}
		// CheckForm protects a fixed secret with a saved value. An optional
		// one left blank at install must stay blank too.
		if m.Form[i].Fixed && f.Type == "secret" && !f.Once && form[f.Key] == "" && values[f.Key] != nil {
			o.problem(f.Key, "This field cannot be changed")
		}
		// Carry only fields still declared public by the new manifest.
		if _, sent := values[f.Key]; !sent && f.Type != "note" && f.Type != "secret" {
			if v, ok := old.Values[f.Key]; ok {
				values[f.Key] = v
			}
		}
	}
	a := &o.app
	var problems []apps.Problem
	a.Values, o.form, problems = m.CheckForm(values, form)
	o.Problems = append(o.Problems, problems...)
	o.Problems = append(o.Problems, m.CheckChange(old.Values, a.Values)...)
	if len(o.Problems) == 0 && slices.Contains(m.Needs, "mail") {
		o.Problems = append(o.Problems, mailFormProblems(a.Values)...)
	}
	// Only a new issuer: a provider that moved must not keep anybody from taking a person off the list.
	if strAny(a.Values["issuer"]) != strAny(old.Values["issuer"]) && h.vpnIssuerUnreachable(ctx, in.ProjectID, m.Name, a.Values) {
		o.problem("issuer", vpnIssuerAway)
	}
	host := strAny(a.Values[m.CloudNameField()])
	if a.CloudName != "" && host != a.CloudName || old.CloudName != "" && a.CloudName == "" && (host == "" || host == old.CloudName) {
		o.problem("cloudName", "Turn off the cloud name and enter a host name of your own.")
	}
	if len(o.Problems) == 0 {
		o.generated, err = m.Generate(generated, input.Regenerate)
		if err != nil {
			return nil, httpx.BadRequest("Choose a generated value that this app can regenerate. A password that only the first install uses is changed in the app itself.")
		}
		if action != "RETRY" {
			h.appPreview(ctx, in.ProjectID, o, input.Replace)
			in.Replace = o.replace
		}
	}
	if len(o.Problems) > 0 {
		status := 400
		if action == "UPDATE" {
			status = 409
		}
		return nil, httpx.NewError(status, status, "Check the app settings.").WithDetails(map[string]any{"problems": o.Problems})
	}
	if err := h.appSeal(in, o.form, o.generated); err != nil {
		return nil, errLBCertNoKey
	}
	in.OnceGone = slices.DeleteFunc(in.OnceGone, func(key string) bool { return o.form[key] != "" })
	var fields []string
	for _, f := range m.Form {
		if !reflect.DeepEqual(a.Values[f.Key], old.Values[f.Key]) || o.form[f.Key] != form[f.Key] {
			fields = append(fields, f.Key)
		}
	}
	for _, g := range m.Generated {
		if o.generated[g.Key] != generated[g.Key] {
			fields = append(fields, g.Key)
		}
	}
	return fields, nil
}
