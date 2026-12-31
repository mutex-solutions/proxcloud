package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

var appNamespace = regexp.MustCompile(`^p-[a-f0-9]{24}-[a-f0-9]{24}$`)
var appInstallation = regexp.MustCompile(`^pi-[a-f0-9]{8}$`)
var appUUID = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

func appDigest(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}
func (s vaultSessionRow) allows(l vaultLogin, path string, now time.Time) bool {
	return !s.Blocked && s.Human == nil && (s.Kind == vaultAppSession || s.Kind == "" && s.PublicID == "") &&
		s.Scope == l.Scope && s.LoginID == l.ID && s.Credential == l.Credential && s.Item == l.Item &&
		s.Accessor != "" && path == l.Path && s.Expires.After(now) && !s.Expires.After(l.Expires) && l.active(now)
}

func (v *vaultProvider) cleanupApp(ctx context.Context, n vault.Namespace, parent string, l vaultLogin) error {
	if l.State != loginBlocked {
		return vault.ErrIdentity
	}
	// One blocked credential invalidates every one of its sessions immediately
	// through allows(), even if the downstream cleanup is interrupted.
	table := v.db.C(vaultSessionTable)
	var sessions []vaultSessionRow
	if err := table.Find(ctx, unexpiredSessions("loginId", l.ID), &sessions, pgdoc.Limit(vaultSessionLimit+1)); err != nil || len(sessions) > vaultSessionLimit {
		return vault.ErrUnavailable
	}
	for _, s := range sessions {
		if s.Human != nil || s.Kind != "" && s.Kind != vaultAppSession || s.Scope != l.Scope || s.Credential != l.Credential || s.Item != l.Item || s.LoginID != l.ID {
			return vault.ErrIdentity
		}
		if err := v.cleanupSession(ctx, n, parent, s); err != nil {
			return err
		}
	}
	logins := v.db.C(vaultLoginTable)
	save := func() error {
		if ok, err := logins.Replace(ctx, l.ID, l); err != nil || !ok {
			return vault.ErrUnavailable
		}
		return nil
	}
	// Without saved handles an interrupted issuance may still have left a role
	// or ACL. Never report it revoked before Vault confirms that both are gone.
	if err := n.RemoveApp(ctx, parent, l.grant(), l.Role, l.Accessor, l.RoleDeleting, func() error {
		l.RoleDeleting = true
		return save()
	}); err != nil {
		return err
	}
	l.State = loginRevoked
	return save()
}

// Resolve a single exact recorded generation. The edge's authenticated
// installation identity is mandatory and never derived from customer Host.
func (v *vaultProvider) appTarget(ctx context.Context, installation, namespace string) (vaultBindingRecord, vaultTarget, error) {
	var rows []vaultBindingRecord
	if !appNamespace.MatchString(namespace) || !appInstallation.MatchString(installation) {
		return vaultBindingRecord{}, vaultTarget{}, vault.ErrDenied
	}
	if err := v.db.C("vault_bindings").Find(ctx, pgdoc.M{"owner.installationId": installation, "namespace.path": namespace}, &rows, pgdoc.Limit(2)); err != nil {
		return vaultBindingRecord{}, vaultTarget{}, vault.ErrUnavailable
	}
	if len(rows) != 1 {
		return vaultBindingRecord{}, vaultTarget{}, vault.ErrDenied
	}
	row := rows[0]
	owner := row.Owner
	target := vaultTarget{row.Namespace.ProjectID, row.Namespace.ServiceID, owner.Location, owner.Region, installation}
	if !row.owned(target, owner) || row.Namespace.Path != namespace || owner.Organization == "" || row.Phase != vaultReady {
		return vaultBindingRecord{}, vaultTarget{}, vault.ErrDenied
	}
	return row, target, nil
}
func (h *Handler) checkAppProject(ctx context.Context, t vaultTarget, row vaultBindingRecord) (string, error) {
	p, err := h.svc.GetProjectByID(ctx, t.project)
	if err != nil || p == nil || !p.IsEnabled() || p.Deleting() || p.DisabledByOperator || p.OrganizationID != row.Owner.Organization {
		return "", vault.ErrDenied
	}
	providers, err := h.projectProvidersContext(ctx, p)
	if err != nil {
		return "", vault.ErrUnavailable
	}
	match, on, err := vaultAttachment(p, providers, vaultRequest{project: t.project, service: t.service, location: t.location})
	if err != nil || !on || match != t {
		return "", vault.ErrDenied
	}
	return appEpoch(p), nil
}

// No public route is registered here. These callbacks belong exclusively to
// the separately authenticated installation router. Never accept a portal
// identity from the edge; human claims come only from the stored session.
func (h *Handler) withVaultApp(ctx context.Context, installation, namespace, action string, use func(context.Context, *vaultProvider, vaultBindingRecord, *vaultQuota, vault.Namespace, string, *vaultAudit, string) error) error {
	v := h.vaultProvider
	if v == nil || v.db == nil || h.audit == nil || httpx.RC(ctx) != nil || auth.IsMCPDispatch(ctx) {
		return vault.ErrDenied
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	row, t, err := v.appTarget(ctx, installation, namespace)
	if err != nil {
		return err
	}
	called := false
	a := vaultAudit{attempt: pgdoc.NewID(), service: t.service, log: h.audit.Log, event: audit.AuditEvent{EventContext: audit.ContextProject, Action: action, RequestInterface: "VAULT_APP", ResourceType: "VAULT", ProjectID: t.project, OrganizationID: row.Owner.Organization}}
	err = v.db.WithAdvisoryLockWait(ctx, "vault:"+row.ID, false, vaultProjectWait, func(locked context.Context) error {
		called = true
		epoch, err := h.checkAppProject(locked, t, row)
		if err != nil {
			return err
		}
		if !h.vaultRates.allow(row.ID, time.Now()) {
			return vault.ErrRateLimited
		}
		if action == "VAULT_NATIVE_READ" {
			a.event.RequestInterface = "VAULT_NATIVE"
		}
		if err := a.record(locked, "INTENT"); err != nil {
			return err
		}
		err = v.access.WithVaultAccess(locked, t.installation, t.service, t.location, t.region, func(c context.Context, in *platformlife.Installation, _ bool) error {
			current, quota, err := v.appScope(c, t, row.Owner.Organization, in)
			if err != nil || current != row || !v.nativeReady(c, in) {
				return vault.ErrUnavailable
			}
			return v.withAppNamespace(c, in, row, func(n vault.Namespace, parent string) error { return use(c, v, row, quota, n, parent, &a, epoch) })
		})
		if err != nil {
			return err
		}
		if after, err := h.checkAppProject(locked, t, row); err != nil || after != epoch {
			return vault.ErrDenied
		}
		if action == "VAULT_APP_LOGIN" {
			// A short-lived token still must not work on the edge before a
			// durable audit, even if a later cleanup call fails.
			if a.appSession == nil {
				return vault.ErrUnavailable
			}
			return v.commitSession(locked, *a.appSession, &a)
		}
		return a.record(locked, audit.OutcomeSuccess)
	})
	if err != nil || !called {
		if a.record(ctx, audit.OutcomeFailure) != nil {
			return vault.ErrUnavailable
		}
		if err == vault.ErrDenied || err == vault.ErrRateLimited || err == vault.ErrNotFound {
			return err
		}
		if !called && errors.Is(err, context.DeadlineExceeded) {
			return vault.ErrRateLimited
		}
		return vault.ErrUnavailable
	}
	return nil
}

func (h *Handler) VaultAppNativeLogin(ctx context.Context, installation, namespace, roleID, secretID string) (string, int, error) {
	if !appUUID.MatchString(roleID) || !appUUID.MatchString(secretID) || roleID == secretID {
		return "", 0, vault.ErrDenied
	}
	var session vault.AppSession
	var ns vault.Namespace
	var expires time.Time
	err := h.withVaultApp(ctx, installation, namespace, "VAULT_APP_LOGIN", func(c context.Context, v *vaultProvider, row vaultBindingRecord, quota *vaultQuota, n vault.Namespace, parent string, a *vaultAudit, epoch string) error {
		var roles []vaultLogin
		if err := v.db.C(vaultLoginTable).Find(c, pgdoc.M{"scope.id": row.ID, "role": roleID}, &roles, pgdoc.Limit(2)); err != nil {
			return vault.ErrUnavailable
		}
		if len(roles) != 1 {
			return vault.ErrDenied
		}
		l := roles[0]
		now := time.Now().UTC()
		if l.Kind != "" || !l.matches(row, quota) || !l.active(now) || l.Role != roleID || l.Epoch != epoch {
			return vault.ErrDenied
		}
		a.event.Actor = &audit.AuditActor{Type: "VAULT_APP", ID: l.ID}
		a.item = l.Item
		if err := v.sessionRoom(c, row.ID, ""); err != nil {
			return err
		}
		ns = n
		var err error
		session, err = n.LoginApp(c, parent, l.grant(), roleID, secretID)
		if err != nil {
			return vault.ErrDenied
		}
		expires = now.Add(time.Duration(session.TTL()) * time.Second)
		if l.Expires.Before(expires) {
			expires = l.Expires
		}
		if !expires.After(time.Now()) {
			return vault.ErrDenied
		}
		a.appSession = &vaultSessionRow{ID: appDigest(session.Token()), PublicID: vaultRandomID(), Kind: vaultAppSession, Scope: row,
			LoginID: l.ID, Credential: l.Credential, Item: l.Item, Accessor: session.Accessor(), Expires: expires}
		return nil
	})
	ttl := int(time.Until(expires) / time.Second)
	if err != nil || ttl < 1 || session.Token() == "" {
		if session.Token() != "" {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = ns.RevokeAppToken(cleanup, session.Token())
		}
		if err == nil {
			err = vault.ErrUnavailable
		}
		return "", 0, err
	}
	return session.Token(), ttl, nil
}

func (h *Handler) VaultAppRead(ctx context.Context, installation, namespace, token, path string, version uint64) (vault.Secret, error) {
	if token == "" || len(token) > 8192 || !vault.ValidPath(path) {
		return vault.Secret{}, vault.ErrDenied
	}
	var result vault.Secret
	var expiry time.Time
	err := h.withVaultApp(ctx, installation, namespace, "VAULT_NATIVE_READ", func(c context.Context, v *vaultProvider, row vaultBindingRecord, quota *vaultQuota, n vault.Namespace, parent string, a *vaultAudit, epoch string) error {
		var s vaultSessionRow
		if found, err := v.db.C(vaultSessionTable).Get(c, appDigest(token), &s); err != nil || !found || s.Scope != row || token == parent {
			return vault.ErrDenied
		}
		if s.Kind == vaultHumanSession {
			if err := h.checkHumanSession(c, s, row, epoch, vaultReveal); err != nil {
				return err
			}
			slot, ok := quota.Secrets[path]
			if !ok || slot.Pending {
				return vault.ErrNotFound
			}
			a.event.Actor = &audit.AuditActor{Type: audit.ActorUser, ID: s.Human.Subject}
			a.item, a.version, expiry = slot.ID, version, s.Expires
			var err error
			result, err = a.readSecret(c, n, token, path, version)
			if err != nil {
				return err
			}
			return h.checkHumanSession(c, s, row, epoch, vaultReveal)
		}
		var l vaultLogin
		if found, err := v.db.C(vaultLoginTable).Get(c, s.LoginID, &l); err != nil || !found || !l.matches(row, quota) || l.Epoch != epoch || !s.allows(l, path, time.Now()) {
			return vault.ErrDenied
		}
		a.event.Actor = &audit.AuditActor{Type: "VAULT_APP", ID: l.ID}
		a.item = l.Item
		a.version = version
		expiry = s.Expires
		var err error
		result, err = a.readSecret(c, n, token, path, version) // always the app's own token
		return err
	})
	if err != nil {
		return vault.Secret{}, err
	}
	if !expiry.After(time.Now()) {
		return vault.Secret{}, vault.ErrDenied
	}
	return result, nil
}
