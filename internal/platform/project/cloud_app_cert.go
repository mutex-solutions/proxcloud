package project

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// A site record belongs to the app row, not to a server that a retry may replace.
func (h *Handler) appCloudNameOn(ctx context.Context, row *cloud.CloudResource, ip string) (bool, error) {
	a, err := appOfRow(row)
	if err != nil {
		return false, err
	}
	owner := "app/" + row.ID
	wants := []dnsnames.Want{{FQDN: a.CloudName, Type: "A", Values: []string{ip}}}
	if a.Installed {
		// Ensure takes a complete list. Keep the old site name until the
		// replacement has both a certificate and a healthy server.
		held, err := h.DNSNames().Held(ctx, dnsnames.Site, owner)
		if err != nil {
			return false, err
		}
		for _, n := range held {
			if n.Name != a.CloudName && n.Type == "A" && len(n.Values) != 0 {
				wants = append(wants, dnsnames.Want{FQDN: n.Name, Type: n.Type, Values: n.Values})
			}
		}
	}
	items, err := h.DNSNames().Ensure(ctx, dnsnames.Site, owner, wants)
	return len(items) > 0 && items[0].State == dnsnames.Ready, err
}

func (h *Handler) appCloudNameOff(ctx context.Context, row *cloud.CloudResource) error {
	return h.DNSNames().Release(ctx, dnsnames.Site, "app/"+row.ID)
}

// appDeliverCertificate runs under the certificate place lock. Do not wait for
// the app lock: deletion holds it while releasing the place.
func (h *Handler) appDeliverCertificate(ctx context.Context, p CertificatePlace, want CertificateVersion) (CertificateVersion, string, error) {
	var none CertificateVersion
	ref, ok := strings.CutPrefix(p.Owner, "app/")
	id, name, _ := strings.Cut(ref, "/")
	if !ok || id == "" || name == "" || want.File == "" || want.CertificateID != p.CertificateID {
		return none, "", errNoApp
	}
	ctx, release, held, err := h.appLock(ctx, id, 0)
	if err != nil {
		return none, "", err
	}
	if !held {
		return none, "The app is busy. The portal will try again.", nil
	}
	defer release()
	proj, err := h.lbEnabledProject(ctx, &Project{ID: p.ProjectID})
	if err != nil || proj == nil {
		return none, "The project is not active.", err
	}
	var in appInstance
	found, err := h.appInstances.Get(ctx, id, &in)
	if err != nil {
		return none, "", err
	}
	if !found || in.ProjectID != proj.ID {
		return none, "", errNoApp
	}
	row, err := h.cloud.FindByID(ctx, in.RowID)
	if err != nil {
		return none, "", err
	}
	a, err := appOfRow(row)
	if err != nil || a.ID != id || row.ProjectID != proj.ID || row.ServiceID != in.ServiceID {
		return none, "", errNoApp
	}
	if !a.Installed {
		return none, "The app has not finished installing.", nil
	}
	if in.Run.JobID != "" || a.Status == "DELETING" || a.Status == "UPDATING" || a.Status == "WAITING" {
		return none, "The app is being changed. The portal will try again.", nil
	}
	i := slices.IndexFunc(a.Roles, func(r appRole) bool { return r.Name == name })
	if i < 0 {
		return none, "", errNoApp
	}
	// An order can change the place's hosts before its apply succeeds. A
	// certificate reload must not put that change into service. Use only the
	// last working inputs here; the requested inputs stay in storage for retry.
	const retry = "The last app change failed. Retry it or restore the previous settings before applying this certificate."
	if a.Status == "FAILED" {
		last := in.Applied
		if last == nil || last.Bundle == "" {
			return none, retry, nil
		}
		in.Bundle, a.Values = last.Bundle, last.Values
		in.KeyID, in.Form, in.Generated = last.KeyID, last.Form, last.Generated
	}
	b, err := h.appBundle(ctx, &in)
	if err != nil {
		return none, "", err
	}
	if a.Status == "FAILED" {
		names, _, err := acme.CleanNames(b.Manifest.CertificateNames(name, a.Values))
		if err != nil || !slices.Equal(names, p.Hosts) {
			return none, retry, nil
		}
	}
	role := a.Roles[i]
	server, err := h.cloud.FindByID(ctx, role.ServerRowID)
	if err != nil {
		return none, "", err
	}
	if !role.matchesServer(server, proj.ID, in.ServiceID) {
		return none, "The app's server has changed. Contact the operator.", nil
	}
	es, err := h.esSvc.Get(ctx, in.ServiceID)
	if err != nil {
		return none, "", err
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return none, "", err
	}
	guest := pve.AppGuest{ProjectID: proj.ID, ServerID: role.ServerID, UUID: role.UUID}
	why, err := h.appRenewTLS(ctx, ps, guest, a, &in, b, name, p.Owner, want)
	switch {
	case errors.Is(err, pve.ErrAppGuestAway), errors.Is(err, pve.ErrAppGuestLocked):
		return none, "The app's server is off, busy or not answering. The portal will try again.", nil
	case errors.Is(err, pve.ErrOtherVM):
		return none, "The app's server has changed. Contact the operator.", nil
	case err != nil || why != "":
		return none, why, err
	}
	return want, "", nil
}

// File is the digest of the entire chain. It names both the applied files and
// the unit, so that a result for another chain can never acknowledge this one.
func (h *Handler) appRenewTLS(ctx context.Context, ps *pve.Service, guest pve.AppGuest, a *appRow, in *appInstance, b *apps.Bundle, name, owner string, want CertificateVersion) (string, error) {
	has, err := ps.AppTLSVersion(ctx, guest)
	if err != nil {
		return "", err
	}
	renew, pending := in.Renew[name]
	previous := pve.AppStep{Run: renew.Version.File, Role: name, Attempt: renew.Attempt}
	if has == want.File {
		if pending && renew.Version == want {
			// A previous delivery stopped after marking. Finish only its cleanup.
			return "", h.appEndRenewal(ctx, ps, guest, in, previous)
		}
		return "", nil
	}
	const waiting = "The app is still applying its certificate. The portal will check again."
	step := pve.AppStep{Run: want.File, Role: name, Attempt: 1}
	var result pve.AppResult
	if pending {
		result, err = ps.PollApp(ctx, guest, previous)
		if err != nil {
			return "", err
		}
		if renew.Version == want {
			step = previous
		} else {
			if result.Running {
				return waiting, nil
			}
			if result.Known {
				if err := ps.EndApp(ctx, guest, previous); err != nil {
					return "", err
				}
			}
			step.Attempt = renew.Attempt + 1
			result = pve.AppResult{}
		}
	}
	save := func(attempt int) error {
		if in.Renew == nil {
			in.Renew = make(map[string]appRenew)
		}
		in.Renew[name] = appRenew{Version: want, Attempt: attempt}
		ok, err := h.appInstances.SetByID(ctx, in.ID, pgdoc.M{"renew": in.Renew}, nil)
		if err == nil && !ok {
			return errNoApp
		}
		return err
	}
	if !result.Known {
		// Unknown also covers a reboot or a cut between the push and start.
		// Restore the whole input and start the same unit in both cases.
		if err := save(step.Attempt); err != nil {
			return "", err
		}
		if err := h.appPushRenewal(ctx, ps, guest, a, in, b, &step, owner, want); err != nil {
			return "", err
		}
		if err := ps.StartApp(ctx, guest, step); err != nil {
			return "", err
		}
	}
	poll, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for !result.Known || result.Running {
		result, err = ps.PollApp(poll, guest, step)
		if poll.Err() != nil {
			return waiting, nil
		}
		if err != nil {
			return "", err
		}
		if !result.Known {
			return waiting, nil
		}
		if result.Running {
			select {
			case <-poll.Done():
				return waiting, nil
			case <-time.After(2 * time.Second):
			}
		}
	}
	if result.Exit != 0 {
		// Remember the next attempt before removing the failed unit.
		if err := save(step.Attempt + 1); err != nil {
			return "", err
		}
		return "The app could not apply its certificate. The portal will try again.", ps.EndApp(ctx, guest, step)
	}
	if err := ps.MarkAppTLS(ctx, guest, want.File); err != nil {
		return "", err
	}
	return "", h.appEndRenewal(ctx, ps, guest, in, step)
}

func (h *Handler) appEndRenewal(ctx context.Context, ps *pve.Service, guest pve.AppGuest, in *appInstance, step pve.AppStep) error {
	if err := ps.EndApp(ctx, guest, step); err != nil {
		return err
	}
	delete(in.Renew, step.Role)
	_, err := h.appInstances.SetByID(ctx, in.ID, pgdoc.M{"renew": in.Renew}, nil)
	return err
}

func (h *Handler) appPushRenewal(ctx context.Context, ps *pve.Service, guest pve.AppGuest, a *appRow, in *appInstance, b *apps.Bundle, step *pve.AppStep, owner string, want CertificateVersion) error {
	i := slices.IndexFunc(b.Manifest.Roles, func(r apps.Role) bool { return r.Name == step.Role && r.Certificate })
	if i < 0 {
		return errNoApp
	}
	step.Timeout = time.Duration(b.Manifest.Roles[i].TimeoutMinutes) * time.Minute
	form, generated, err := h.appOpen(in)
	if err != nil {
		return err
	}
	facts := a.facts(generated)
	facts.Reason = "certificate"
	env, err := b.Manifest.Env(step.Role, facts)
	if err != nil {
		return err
	}
	material, err := h.CertificateMaterial(ctx, in.ProjectID, owner)
	if err != nil {
		return err
	}
	if material.CertificateVersion != want {
		return ErrCertificateWaits
	}
	files, _ := b.Manifest.SecretFiles(step.Role, form, generated) // never replay a one-time secret on renewal
	return ps.PushApp(ctx, guest, pve.AppPush{Digest: b.Digest, Archive: b.Archive, Env: env, Secrets: files, Chain: material.Chain, Key: material.Key})
}
