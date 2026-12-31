package project

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/mailoutbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/mail"
)

const vaultReminderTemplate = "vault_login_expiry"

type vaultMail struct {
	outbox    *mailoutbox.Store
	templates *mail.Service
	gateway   mail.DurableConfigResolver
	transport mailoutbox.Transport
}

// SetVaultReminders wires the mails about application logins that expire soon.
func (h *Handler) SetVaultReminders(outbox *mailoutbox.Store, templates *mail.Service, gateway mail.DurableConfigResolver) {
	h.vaultMail = &vaultMail{outbox, templates, gateway, mail.NewReminderSMTP(gateway)}
}

// vaultReminderDue adds to a notice what its mail says. It has no path.
type vaultReminderDue struct {
	mailoutbox.VaultReminder
	project, projectName, login string
}

// RemindVaultLogins mails the administrators of a project 14 days and 1 day before one of its application logins expires.
func (h *Handler) RemindVaultLogins(ctx context.Context) { h.remindVaultLogins(ctx, time.Now) }

func (h *Handler) remindVaultLogins(ctx context.Context, now func() time.Time) {
	m := h.vaultMail
	if m == nil || h.vaultProvider == nil || h.cloud == nil {
		return
	}
	cfg, err := m.gateway(ctx)
	if err != nil {
		return // nothing is queued without a mail server, so that the notice still goes out once there is one
	}
	h.forReadyVaultBindings(ctx, func(row vaultBindingRecord) {
		due, err := h.vaultRemindersDue(ctx, row, now())
		errs := []error{err}
		for _, d := range due {
			errs = append(errs, m.outbox.EnqueueVaultReminder(ctx, d.VaultReminder, func() (mailoutbox.VaultReminderMail, bool, error) {
				link := ""
				if h.consoleURL != "" {
					link = h.consoleURL + "/p/" + d.project + "/vault"
				}
				msg, ok, err := m.templates.PrepareTemplate(ctx, vaultReminderTemplate, map[string]any{
					"loginName": d.login, "projectName": d.projectName, "vaultUrl": link, "expiresAt": d.Expires.Format("2 January 2006, 15:04") + " UTC"})
				return mailoutbox.VaultReminderMail{From: cfg.From, Subject: msg.Subject, HTMLBody: msg.HTMLBody}, ok, err
			}))
		}
		if err := errors.Join(errs...); err != nil {
			slog.Warn("vault: login reminders not queued", "project", row.Namespace.ProjectID, "service", row.Namespace.ServiceID, "err", err)
		}
	})
	if err := m.outbox.DeliverVaultReminders(ctx, m.transport, func(ctx context.Context, n mailoutbox.VaultReminder) (bool, error) {
		return h.vaultReminderStands(ctx, n, now())
	}); err != nil {
		slog.Warn("vault: login reminders remain queued", "err", err)
	}
}

// vaultRemindersDue are the notices a namespace needs now: for each login with a warning in the list, one to every member who
// administers Vault in the project. It reads the portal's database alone, so an unreachable site delays no notice.
func (h *Handler) vaultRemindersDue(ctx context.Context, row vaultBindingRecord, now time.Time) ([]vaultReminderDue, error) {
	v, o := h.vaultProvider, row.Owner
	logins, _, err := v.apps(ctx, row)
	if err != nil {
		return nil, err
	}
	logins = slices.DeleteFunc(logins, func(l vaultLogin) bool { return !l.active(now) || l.Expires.Sub(now) > 14*24*time.Hour })
	if len(logins) == 0 {
		return nil, nil
	}
	t := vaultTarget{row.Namespace.ProjectID, row.Namespace.ServiceID, o.Location, o.Region, o.Installation}
	epoch, err := h.checkAppProject(ctx, t, row)
	if err == vault.ErrDenied {
		return nil, nil // suspended, moved away, being deleted, or without this Vault
	} else if err != nil {
		return nil, err
	}
	quota, err := v.quota(ctx, row.ID, vaultSite{binding: row.Namespace, secretLimit: vaultSecretLimit, keyLimit: vaultKeyLimit})
	if err != nil {
		return nil, err
	}
	p, err := h.svc.GetProjectByID(ctx, t.project)
	if err != nil {
		return nil, err
	}
	members, err := h.svc.Members(ctx, p)
	if err != nil {
		return nil, err
	}
	var due []vaultReminderDue
	for _, m := range members {
		f, err := h.policy.facts(ctx, m.Sub, p)
		if err != nil {
			return nil, err
		}
		if m.Email == "" || !f.OrgMember || vaultRights(f, vaultAppList) != nil {
			continue
		}
		for _, l := range logins {
			if days := l.listView(row, quota, epoch, now, false).ExpiryWarningDays; days != 0 {
				due = append(due, vaultReminderDue{mailoutbox.VaultReminder{LoginID: l.ID, CredentialID: l.Credential, Days: days,
					Expires: l.Expires.UTC(), UserID: m.Sub, Address: m.Email}, p.ID, p.Name, l.Name})
			}
		}
	}
	return due, nil
}

// vaultReminderStands says whether a queued notice is still due word for word: not after a revoke, a replacement, a transfer, the
// next threshold, or when its recipient no longer administers the project.
func (h *Handler) vaultReminderStands(ctx context.Context, n mailoutbox.VaultReminder, now time.Time) (bool, error) {
	var l vaultLogin
	if ok, err := h.vaultProvider.db.C(vaultLoginTable).Get(ctx, n.LoginID, &l); err != nil || !ok {
		return false, err
	}
	row, ok, err := h.vaultProvider.bindings.load(ctx, l.Scope.ID)
	if err != nil || !ok || row.Phase != vaultReady {
		return false, err
	}
	due, err := h.vaultRemindersDue(ctx, row, now)
	return slices.ContainsFunc(due, func(d vaultReminderDue) bool { return d.VaultReminder == n }), err
}
