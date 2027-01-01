package project

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

func (w *appWork) server(ctx context.Context) error {
	i := w.in.Run.Role
	r := &w.app.Roles[i]
	row, archived, err := w.appServerRow(ctx, w.proj, w.es.ID, r.ServerRowID)
	if err != nil {
		return err
	}
	if r.UUID != "" {
		if archived || !r.matchesServer(row, w.proj.ID, w.es.ID) {
			return pve.ErrOtherVM
		}
		return w.nextRole(ctx, "rules")
	}
	if row == nil {
		return pve.ErrOtherVM
	}
	if serverCreateFailedRow(row) {
		// A retry of the first install still tells the scripts "install". Only
		// a new request may replace a server whose create failed in a prior run.
		if strAny(row.Data["createFailure"]) != "project_refused" && (w.in.Run.Action == "" || w.in.Run.Reordered == row.ID) {
			return w.end(ctx, appServerFailure)
		}
		return w.replaceServer(ctx, row, archived)
	}
	if archived {
		return pve.ErrOtherVM
	}
	if row.PendingCreate() {
		return w.pause(ctx, 10*time.Second, "app_server_pending")
	}
	uuid := strAny(row.Data["pveUUID"])
	if uuid == "" {
		return pve.ErrOtherVM
	}
	// Only this create's own allocation is evidence, not the VM number alone.
	allocs, err := w.publicIPs.ForRow(ctx, w.proj.ID, row.ID)
	if err != nil {
		return err
	}
	for _, a := range allocs {
		if a.ServiceID != w.es.ID || a.NIC != privateNIC || a.NetworkID != w.app.NetworkID || a.ServerID != row.ExternalID || a.CreatedAt == nil {
			continue
		}
		if r.PrivateIP != "" {
			return pve.ErrOtherVM
		}
		_, gw, _, _, _, err := w.ps.VnetStaticPoolFor(ctx, w.app.NetworkID, a.IP)
		if err != nil {
			return err
		}
		r.PrivateIP, r.PrivateGateway = a.IP, gw
		r.Addresses = append(r.Addresses, appAddress{a.ID, *a.CreatedAt})
	}
	if r.PrivateIP == "" && (w.b.Manifest.Roles[i].Public || len(w.app.Roles) > 1) {
		return pve.ErrOtherVM
	}
	r.ServerID, r.UUID = row.ExternalID, uuid
	return w.nextRole(ctx, "rules")
}

func (w *appWork) replaceServer(ctx context.Context, old *cloud.CloudResource, archived bool) error {
	gone, err := w.appSettleBuild(ctx, w.ps, w.proj, old)
	if errors.Is(err, pve.ErrBuildBusy) {
		return w.pause(ctx, 10*time.Second, "app_server_busy")
	}
	if err != nil {
		return err
	}
	if !gone {
		return pve.ErrOtherVM
	}
	a := *w.app
	a.Roles = []appRole{w.app.Roles[w.in.Run.Role]}
	plans, release, err := w.appPlanServers(ctx, w.in.actor(), w.proj, w.es, &a, &w.b.Manifest, "")
	if err != nil {
		return err
	}
	plan := plans[0]
	plan.Req.SSHKeys = w.in.SSHKey
	if plan.Seed != nil {
		plan.Seed.SSHKeys = w.in.SSHKey
	}
	err = w.jobs.Checkpoint(ctx, w.job, func(tc context.Context) error {
		return w.save(tc, func(tc context.Context) error {
			live, err := w.svc.repo.findForUpdate(tc, w.proj.ID)
			if err != nil {
				return err
			}
			if live == nil || !live.HasService(w.es.ID) || refuseNewUsage(live) != nil {
				return cloud.ErrRowGone
			}
			if !archived {
				if _, err := w.cloud.DeleteAndArchiveIfUnchanged(tc, old, time.Now().UTC()); err != nil {
					return err
				}
				// A sync may have archived it while the replacement was planned.
				if still, err := w.cloud.FindByID(tc, old.ID); err != nil || still != nil {
					return errors.Join(err, cloud.ErrRowGone)
				}
			}
			row, err := w.pveEnqueueServer(tc, live, w.es, plan)
			if err != nil {
				return err
			}
			w.app.Roles[w.in.Run.Role].ServerRowID, w.in.Run.Reordered = row.ID, row.ID
			return nil
		})
	})
	if err != nil {
		release()
		return err
	}
	return w.pause(ctx, 10*time.Second, "app_server_pending")
}

// Each guest command and VM write uses the identity captured from the create,
// never one learned later from the pool. This also fences other portal actions.
func (w *appWork) vm(ctx context.Context, fn func(context.Context, pve.AppGuest) error) error {
	r := w.app.Roles[w.in.Run.Role]
	row, err := w.cloud.FindByID(ctx, r.ServerRowID)
	if err != nil {
		return err
	}
	if !r.matchesServer(row, w.proj.ID, w.es.ID) {
		return pve.ErrOtherVM
	}
	ctx, release, err := w.admitRebuildWait(ctx, 0, w.proj.ID, w.es.ID, r.ServerID)
	if err != nil {
		return err
	}
	defer release()
	ctx = pve.WithServerIdentity(w.bindServer(ctx, w.proj, r.ServerID), r.UUID)
	return fn(ctx, pve.AppGuest{ProjectID: w.proj.ID, ServerID: r.ServerID, UUID: r.UUID})
}

func (w *appWork) firewall(ctx context.Context) error {
	if reason, _, err := w.ps.C.FirewallNotEnforcing(ctx); err != nil || reason != "" {
		return errAppFirewall
	}
	return nil
}

func (w *appWork) rules(ctx context.Context) error {
	if err := w.firewall(ctx); err != nil {
		return err
	}
	network := w.es.PVENetworkConfig()
	deny, err := w.ps.AppDeny(ctx, network.BlockedCIDRs, network.CIDRPool)
	if err != nil {
		return err
	}
	run, manifest := &w.in.Run, &w.b.Manifest
	role := manifest.Roles[run.Role]
	open := run.Phase == "open"
	peers := w.app.facts(nil).Roles
	var want []pve.FirewallRule
	for _, allow := range role.Allow {
		var source string
		switch allow.From {
		case "any":
			if !open {
				continue
			}
		case "project":
			if !open || network.CIDRPool == "" {
				continue
			}
			source = network.CIDRPool
		default:
			source = peers[allow.From].PrivateIP
			if source == "" {
				return pve.ErrOtherVM
			}
		}
		want = append(want, pve.AppRule("in", allow.Protocol, strconv.Itoa(allow.Port), source))
	}
	for _, to := range manifest.Roles {
		for _, allow := range to.Allow {
			if allow.From == role.Name {
				dest := peers[to.Name].PrivateIP
				if dest == "" {
					return pve.ErrOtherVM
				}
				want = append(want, pve.AppRule("out", allow.Protocol, strconv.Itoa(allow.Port), dest))
			}
		}
	}
	if err := w.vm(ctx, func(ctx context.Context, guest pve.AppGuest) error {
		if !open && w.app.Installed {
			return w.ps.RefreshAppRules(ctx, guest, deny, want)
		}
		return w.ps.SetAppRules(ctx, guest, deny, want)
	}); err != nil {
		return err
	}
	if open {
		return w.nextRole(ctx, "dns")
	}
	return w.nextRole(ctx, "boot")
}

func (w *appWork) boot(ctx context.Context) error {
	var addresses []string
	if err := w.vm(ctx, func(ctx context.Context, guest pve.AppGuest) error {
		vm, err := w.ps.ResolveVM(ctx, guest.ProjectID, guest.ServerID)
		if err != nil {
			return err
		}
		if vm == nil {
			return pve.ErrOtherVM
		}
		if vm.NodeDown || vm.StatusErr != nil || vm.Lock != "" {
			return pve.ErrAppGuestAway
		}
		if vm.Status == "stopped" || vm.Status == "paused" {
			_, err := w.ps.PowerAction(ctx, guest.ProjectID, guest.ServerID, "START")
			if err != nil {
				return err
			}
			return pve.ErrAppGuestAway
		}
		_, addresses, err = w.ps.AppGuestBooted(ctx, guest)
		return err
	}); errors.Is(err, pve.ErrAppGuestAway) {
		return w.pause(ctx, 10*time.Second, "app_boot_pending")
	} else if err != nil {
		return err
	}
	r := &w.app.Roles[w.in.Run.Role]
	if len(r.Addresses) == 0 { // DHCP; never replace an address noted from the allocation
		if len(addresses) != 0 && !slices.ContainsFunc(addresses, func(a string) bool { return a != addresses[0] }) {
			r.PrivateIP = addresses[0]
		} else {
			r.PrivateIP = ""
		}
	}
	return w.nextRole(ctx, "address")
}

func (w *appWork) address(ctx context.Context) error {
	run := &w.in.Run
	r := &w.app.Roles[run.Role]
	if w.b.Manifest.Roles[run.Role].Public {
		if r.PublicIP == "" {
			if err := w.firewall(ctx); err != nil {
				return err
			}
			row, err := w.cloud.FindByID(ctx, r.ServerRowID)
			if err != nil {
				return err
			}
			a, err := w.appAttachPublic(ctx, w.ps, w.es, w.proj, row, *r, w.app.PublicNetworkID)
			if err != nil {
				return err
			}
			if a.RowID != r.ServerRowID || a.CreatedAt == nil {
				return pve.ErrOtherVM
			}
			r.PublicIP = a.IP
			r.Addresses = append(r.Addresses, appAddress{a.ID, *a.CreatedAt})
			return w.saved(ctx, 0)
		}
		ready := false
		err := w.vm(ctx, func(ctx context.Context, guest pve.AppGuest) error {
			id, ips, err := w.ps.AppGuestBooted(ctx, guest)
			if err != nil {
				return err
			}
			switch {
			case run.BootID == "":
				if slices.Contains(ips, r.PublicIP) && w.app.Installed {
					ready = true // a later run never reboots a working app for the same address
					return nil
				}
				run.BootID = id
				return w.checkpoint(ctx)
			case run.BootID != id:
				ready = slices.Contains(ips, r.PublicIP)
				return nil
			}
			vm, err := w.ps.ResolveVM(ctx, guest.ProjectID, guest.ServerID)
			if err != nil {
				return err
			}
			if vm == nil {
				return pve.ErrOtherVM
			}
			if running, err := w.ps.C.TaskRunning(ctx, vm.Node, vm.VMID, "qmreboot"); err != nil || running {
				return err
			}
			_, err = w.ps.PowerAction(ctx, guest.ProjectID, guest.ServerID, "REBOOT")
			return err
		})
		if err != nil && !errors.Is(err, pve.ErrAppGuestAway) {
			return err
		}
		if !ready {
			return w.pause(ctx, 10*time.Second, "app_address_pending")
		}
	}
	if run.Role == len(w.app.Roles)-1 && w.app.CloudName == "" && len(w.b.Manifest.Records) != 0 {
		wants, err := w.wants()
		if err != nil {
			return err
		}
		items, err := w.DNSNames().Check(ctx, w.proj.ID, w.owner(), wants)
		if err != nil {
			return err
		}
		w.app.Todo = items
	}
	return w.nextRole(ctx, "name")
}

func (w *appWork) owner() string { return "app/" + w.app.ID }

func (w *appWork) name(ctx context.Context) error {
	if w.app.CloudName != "" {
		wants, err := w.wants()
		if err != nil {
			return err
		}
		if len(wants) != 1 || wants[0].Type != "A" || len(wants[0].Values) != 1 {
			return errors.New("invalid cloud name for app")
		}
		ready, err := w.appCloudNameOn(ctx, w.row, wants[0].Values[0])
		if err != nil {
			return err
		}
		if !ready {
			return w.pause(ctx, 30*time.Second, "app_cloud_name_pending")
		}
	}
	w.phase("certificate", 0)
	return w.saved(ctx, 0)
}

func (w *appWork) certificate(ctx context.Context) error {
	role := w.b.Manifest.Roles[w.in.Run.Role]
	if role.Certificate {
		owner := w.owner() + "/" + role.Name
		_, items, err := w.CertificateEnsure(ctx, w.proj.ID, owner, CertificateAsk{Names: w.b.Manifest.CertificateNames(role.Name, w.app.Values)})
		if err != nil {
			return err
		}
		if _, err := w.CertificateMaterial(ctx, w.proj.ID, owner); errors.Is(err, ErrCertificateWaits) {
			w.app.Status, w.app.Message, w.app.Todo = "WAITING", "Waiting for the certificate. Check the DNS tasks below.", items
			delay := 30 * time.Second
			if time.Since(w.in.Run.Since) >= time.Hour {
				delay = 5 * time.Minute
			}
			return w.saved(ctx, delay)
		} else if err != nil {
			return err
		}
		if w.app.Status == "WAITING" {
			w.app.Todo = items
		}
	}
	return w.nextRole(ctx, "apply")
}

func (w *appWork) applyTimeout() time.Duration {
	return time.Duration(w.b.Manifest.Roles[w.in.Run.Role].TimeoutMinutes) * time.Minute
}

const (
	appServerFailure = "A server could not be created. Try again or contact support."
	appApplyFailure  = "The app could not be installed. Check its installation log and try again."
)

func (w *appWork) apply(ctx context.Context) error {
	run := &w.in.Run
	role := w.b.Manifest.Roles[run.Role]
	step := pve.AppStep{Run: run.ID, Role: role.Name, Attempt: max(run.Attempt, 1), Timeout: w.applyTimeout(), BootID: run.BootID}
	return w.vm(ctx, func(ctx context.Context, guest pve.AppGuest) error {
		if run.ApplyExit != nil {
			if err := w.ps.EndApp(ctx, guest, step); err != nil {
				return err
			}
			switch {
			case run.RetryTimeout && *run.ApplyExit == 124:
				// A hold may have left systemd's timer running. The old unit is gone;
				// the next push starts a new attempt with the remaining one-time inputs.
				run.ApplyExit, run.RetryTimeout, run.BootID = nil, false, ""
				run.Since = time.Now().UTC()
				return w.saved(ctx, 0)
			case *run.ApplyExit != 0:
				return w.end(ctx, appApplyFailure)
			}
			if run.TLSFile != "" {
				if err := w.ps.MarkAppTLS(ctx, guest, run.TLSFile); err != nil {
					return err
				}
			}
			w.phase("health", run.Role)
			return w.saved(ctx, 0)
		}
		if renewal, ok := w.in.Renew[role.Name]; ok {
			if err := w.ps.EndApp(ctx, guest, pve.AppStep{Run: renewal.Version.File, Role: role.Name, Attempt: renewal.Attempt}); err != nil {
				return err
			}
			delete(w.in.Renew, role.Name)
			return w.saved(ctx, 0)
		}
		if run.Attempt != 0 && run.BootID != "" {
			result, err := w.ps.PollApp(ctx, guest, step)
			if err != nil {
				return err
			}
			if result.Known && !result.Running {
				return w.recordApply(ctx, result)
			}
			if time.Since(run.Since) >= step.Timeout {
				return w.recordApply(ctx, pve.AppResult{Exit: 124})
			}
			if result.Running {
				return w.pause(ctx, 5*time.Second, "app_apply_running")
			}
		}
		if err := w.firewall(ctx); err != nil {
			return err
		}
		boot, _, err := w.ps.AppGuestBooted(ctx, guest)
		if err != nil {
			return err
		}
		if run.Attempt != 0 && boot == run.BootID {
			// A push was checkpointed on this boot. Starting the same unit after
			// an interrupted request never runs a second copy.
			if err := w.ps.StartApp(ctx, guest, step); err != nil {
				return err
			}
			return w.pause(ctx, 5*time.Second, "app_apply_running")
		}
		return w.push(ctx, guest, boot)
	})
}

func (w *appWork) push(ctx context.Context, guest pve.AppGuest, boot string) error {
	run := &w.in.Run
	role := w.b.Manifest.Roles[run.Role]
	form, generated, err := w.appOpen(&w.in)
	if err != nil {
		return err
	}
	facts := w.app.facts(generated)
	facts.Reason = run.Reason
	env, err := w.b.Manifest.Env(role.Name, facts)
	if err != nil {
		return err
	}
	files, once := w.b.Manifest.SecretFiles(role.Name, form, generated)
	push := pve.AppPush{Digest: w.b.Digest, Archive: w.b.Archive, Env: env, Secrets: files, Once: once}
	var file string
	if role.Certificate {
		m, err := w.CertificateMaterial(ctx, w.proj.ID, w.owner()+"/"+role.Name)
		if err != nil {
			return err
		}
		push.Chain, push.Key, file = m.Chain, m.Key, m.File
	}
	if err := w.ps.PushApp(ctx, guest, push); err != nil {
		return err
	}
	run.Attempt, run.BootID, run.TLSFile, run.RetryTimeout = run.Attempt+1, boot, file, false
	return w.saved(ctx, 0)
}

func (w *appWork) recordApply(ctx context.Context, result pve.AppResult) error {
	run := &w.in.Run
	form, generated, err := w.appOpen(&w.in)
	if err != nil {
		return err
	}
	// This is the authorized reveal's sealed tail, never the operator log.
	// Do not retain values supplied to the script verbatim in the tail either.
	log := result.Log
	for _, input := range []map[string]string{form, generated} {
		for _, secret := range input {
			if secret != "" {
				log = strings.ReplaceAll(log, secret, "[redacted]")
			}
		}
	}
	if !(run.RetryTimeout && result.Known && result.Exit == 124) {
		run.RetryTimeout = false
		for _, key := range w.b.Manifest.OnceKeys(w.app.Roles[run.Role].Name) {
			if _, ok := form[key]; ok {
				delete(form, key)
				if !slices.Contains(w.in.OnceGone, key) {
					w.in.OnceGone = append(w.in.OnceGone, key)
				}
			}
		}
	}
	w.in.Log = nil // only the last step's tail is kept
	if err := w.appSeal(&w.in, form, generated); err != nil {
		return err
	}
	if log != "" {
		if _, w.in.Log, err = w.appKeys.Seal([]byte(log), w.in.aad("log")); err != nil {
			return err
		}
	}
	run.ApplyExit, run.Since = &result.Exit, time.Now().UTC()
	if err := w.checkpoint(ctx); err != nil {
		return err
	}
	slog.Info("app script ended", "app", w.app.ID, "phase", "apply", "exit", result.Exit)
	return w.pause(ctx, 0, "app_apply_cleanup")
}

func (w *appWork) health(ctx context.Context) error {
	ready := false
	if err := w.vm(ctx, func(ctx context.Context, guest pve.AppGuest) error {
		var err error
		ready, err = w.ps.AppHealth(ctx, guest, w.app.Roles[w.in.Run.Role].Name)
		return err
	}); err != nil {
		return err
	}
	if !ready {
		return w.pause(ctx, 10*time.Second, "app_health_pending")
	}
	if next := w.in.Run.Role + 1; next < len(w.app.Roles) {
		w.phase("apply", next)
	} else {
		w.phase("open", 0)
	}
	return w.saved(ctx, 0)
}

func (w *appWork) wants() ([]dnsnames.Want, error) {
	_, generated, err := w.appOpen(&w.in)
	if err != nil {
		return nil, err
	}
	return w.b.Manifest.DNS(w.app.facts(generated))
}

func (w *appWork) dns(ctx context.Context) error {
	var wants []dnsnames.Want
	if w.app.CloudName == "" {
		var err error
		wants, err = w.wants()
		if err != nil {
			return err
		}
		if len(wants) != 0 && len(w.in.Replace) != 0 {
			items, err := w.DNSNames().Check(ctx, w.proj.ID, w.owner(), wants)
			if err != nil {
				return err
			}
			for i := range wants {
				want := &wants[i]
				for _, item := range items {
					if item.Title == want.Type+" record "+want.FQDN && slices.ContainsFunc(item.Values, func(v dnsnames.LabelValue) bool {
						return v.Label == "Value" && slices.ContainsFunc(want.Values, func(value string) bool { return powerdns.Canonical(want.Type, value) == v.Value })
					}) {
						want.Replace = w.in.Replace[item.ID]
						break
					}
				}
			}
		}
	}
	items, err := w.DNSNames().Ensure(ctx, w.proj.ID, w.owner(), wants)
	if err != nil {
		return err
	}
	if w.app.CloudName == "" {
		if err := w.appCloudNameOff(ctx, w.row); err != nil {
			return err
		}
	} else if w.app.Installed {
		site, err := w.wants()
		if err != nil {
			return err
		}
		if _, err := w.DNSNames().Ensure(ctx, dnsnames.Site, "app/"+w.row.ID, site); err != nil {
			return err
		}
	}
	w.in.Replace = nil // Consent for this change must not carry over to a later repair.
	w.app.Todo = items
	w.phase("done", 0)
	return w.saved(ctx, 0)
}
