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

type appSessionRow struct {
	ID         string             `json:"id"` // SHA-256 digest, not the bearer
	Scope      vaultBindingRecord `json:"scope"`
	LoginID    string             `json:"loginId"`
	Credential string             `json:"credential"`
	Item       string             `json:"item"`
	Accessor   string             `json:"accessor"`
	Expires    time.Time          `json:"expires"`
}

func appDigest(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}
func (s appSessionRow) allows(l vaultLogin, path string, now time.Time) bool {
	return s.Scope == l.Scope && s.LoginID == l.ID && s.Credential == l.Credential && s.Item == l.Item &&
		s.Accessor != "" && path == l.Path && s.Expires.After(now) && !s.Expires.After(l.Expires) && l.active(now)
}

func (v *vaultProvider) cleanupApp(ctx context.Context, n vault.Namespace, parent string, l vaultLogin) error {
	if l.State != loginBlocked {
		return vault.ErrIdentity
	}
	// One blocked credential invalidates every one of its sessions immediately
	// through allows(), even if the downstream cleanup is interrupted.
	table := v.db.C(vaultSessionTable)
	var sessions []appSessionRow
	if err := table.Find(ctx, pgdoc.M{"loginId": l.ID, "expires": pgdoc.M{"$gt": time.Now().UTC()}}, &sessions, pgdoc.Limit(101)); err != nil || len(sessions) > 100 {
		return vault.ErrUnavailable
	}
	for _, s := range sessions {
		if s.Scope != l.Scope || s.Credential != l.Credential || s.Item != l.Item || s.LoginID != l.ID {
			return vault.ErrIdentity
		}
		if err := n.RevokeAppAccessor(ctx, parent, s.Accessor); err != nil && err != vault.ErrNotFound {
			return vault.ErrUnavailable
		}
		if _, err := table.DeleteByID(ctx, s.ID); err != nil {
			return vault.ErrUnavailable
		}
	}
	if l.Role == "" && l.Accessor == "" {
		return nil
	} // no credential was activated
	return n.RemoveApp(ctx, parent, l.grant(), l.Role, l.Accessor)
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
// the separately authenticated installation router. A session never carries
// a person's claims, a project token or a provisioner credential.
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
			if a.appSession == nil || time.Until(a.appSession.Expires) < time.Second {
				return vault.ErrUnavailable
			}
			return v.db.WithTx(locked, func(tx context.Context) error {
				if _, err := v.db.C(vaultSessionTable).InsertOne(tx, *a.appSession); err != nil {
					return vault.ErrUnavailable
				}
				return a.record(tx, audit.OutcomeSuccess)
			})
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
		if !l.matches(row, quota) || !l.active(now) || l.Role != roleID || l.Epoch != epoch {
			return vault.ErrDenied
		}
		a.event.Actor = &audit.AuditActor{Type: "VAULT_APP", ID: l.ID}
		a.item = l.Item
		table := v.db.C(vaultSessionTable)
		if _, err := table.DeleteMany(c, pgdoc.M{"scope.id": row.ID, "expires": pgdoc.M{"$lte": now}}); err != nil {
			return vault.ErrUnavailable
		}
		count, err := table.Count(c, pgdoc.M{"scope.id": row.ID})
		if err != nil {
			return vault.ErrUnavailable
		}
		if count >= 100 {
			return vault.ErrRateLimited
		}
		ns = n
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
		a.appSession = &appSessionRow{appDigest(session.Token()), row, l.ID, l.Credential, l.Item, session.Accessor(), expires}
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
	err := h.withVaultApp(ctx, installation, namespace, "VAULT_APP_READ", func(c context.Context, v *vaultProvider, row vaultBindingRecord, quota *vaultQuota, n vault.Namespace, parent string, a *vaultAudit, epoch string) error {
		var s appSessionRow
		if found, err := v.db.C(vaultSessionTable).Get(c, appDigest(token), &s); err != nil || !found || s.Scope != row || token == parent {
			return vault.ErrDenied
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
		result, err = n.Read(c, token, path, version) // always the app's own token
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
