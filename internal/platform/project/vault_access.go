package project

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// These contracts are intentionally mandatory. A deployment with only a
// private backend cannot issue application credentials, even to an owner.
type vaultNativeGate interface {
	VaultNativeReady(context.Context, *platformlife.Installation) error
}
type vaultGrantJournal interface {
	WithVaultGrantChange(context.Context, string, string, string, string, platformlife.VaultFenceEntry, func(context.Context, *platformlife.Installation, bool) error, func(context.Context, *platformlife.Installation, bool) error) error
}

const (
	vaultLoginTable   = "vault_logins"
	vaultSessionTable = "vault_sessions"
	loginPending      = "pending"
	loginAuthorized   = "authorized"
	loginActive       = "active"
	loginBlocked      = "blocked"
	loginRevoked      = "revoked"

	loginKubernetes = "kubernetes" // the kind; an AppRole login has none
)

// No SecretID or session token is persisted. Item is the opaque inventory
// identity, so a later incarnation of the same path needs a new grant. A
// Kubernetes login names one account of one cluster instead of a SecretID.
type vaultLogin struct {
	ID           string             `json:"id"`
	Scope        vaultBindingRecord `json:"scope"`
	Epoch        string             `json:"epoch"`
	Name         string             `json:"name"`
	Path         string             `json:"path"`
	Item         string             `json:"item"`
	Creator      string             `json:"creator"`
	Credential   string             `json:"credential"`
	Days         int                `json:"days"`
	State        string             `json:"state"`
	Role         string             `json:"role"`
	Accessor     string             `json:"accessor"`
	Expires      time.Time          `json:"expires"`
	RoleDeleting bool               `json:"roleDeleting,omitempty"`
	Kind         string             `json:"kind,omitempty"`
	Workload     vaultWorkload      `json:"workload,omitzero"`
	Audience     string             `json:"audience,omitempty"`
}

// One audience per login: a token made for one cannot be used for another.
func loginAudience(id string) string { return "proxcloud-vault-" + id }

// BillingStoppedAt is preserved across re-enable. The transfer stamp also
// changes on a move back, so neither operation revives a workload login.
func appEpoch(p *Project) string {
	stamp := "initial"
	if p.BillingStoppedAt != nil {
		stamp = p.BillingStoppedAt.UTC().Format(time.RFC3339Nano)
	}
	return p.VaultTransferID + ":" + stamp
}

func (l vaultLogin) grant() vault.AppGrant {
	return vault.AppGrant{ID: l.ID, CredentialID: l.Credential, Path: l.Path, Days: l.Days, NoSecret: l.Kind == loginKubernetes}
}
func (l vaultLogin) validKind() bool {
	if l.Kind == loginKubernetes {
		return l.Workload.AccountUID != "" && l.Audience == loginAudience(l.ID)
	}
	return l.Kind == "" && l.Workload == vaultWorkload{} && l.Audience == ""
}
func (l vaultLogin) matches(row vaultBindingRecord, quota *vaultQuota) bool {
	slot, ok := quota.Secrets[l.Path]
	return l.validKind() && l.Scope == row && row.Phase == vaultReady && quota.Binding == row.Namespace && ok && !slot.Pending && slot.ID == l.Item &&
		vaultObjectID.MatchString(l.Item) && vaultObjectID.MatchString(l.ID) && vaultObjectID.MatchString(l.Credential) && l.Credential != l.ID &&
		l.Epoch != "" && vault.ValidKey(l.Name) && vault.ValidPath(l.Path) && l.Days >= 1 && l.Days <= 365
}
func (l vaultLogin) active(now time.Time) bool {
	handles := appUUID.MatchString(l.Role) && (l.Kind == loginKubernetes && l.Accessor == "" ||
		l.Kind == "" && appUUID.MatchString(l.Accessor) && l.Role != l.Accessor)
	return l.State == loginActive && !l.RoleDeleting && handles && l.Expires.After(now)
}

type vaultLoginView struct {
	ID                string               `json:"id"`
	Name              string               `json:"name"`
	Path              string               `json:"path"`
	State             string               `json:"state"`
	Expires           time.Time            `json:"expiresAt,omitzero"`
	ExpiryWarningDays int                  `json:"expiryWarningDays,omitempty"`
	Kubernetes        *vaultKubernetesView `json:"kubernetes,omitempty"`
}

// None of it is a credential, so the list repeats what the creation answered.
type vaultKubernetesView struct {
	ClusterID      string `json:"clusterId"`
	Namespace      string `json:"namespace"`
	ServiceAccount string `json:"serviceAccount"`
	Role           string `json:"role"`
	Audience       string `json:"audience"`
	VaultNamespace string `json:"vaultNamespace"`
}

type vaultAppListView struct {
	Logins       []vaultLoginView `json:"logins"`
	CanCreateApp bool             `json:"canCreateApp"`
}

// This projection can only narrow the result of verified site admission.
// Listing and revocation stay available without the optional native ingress.
func (view vaultAppListView) current(f rbac.Facts) vaultAppListView {
	view.CanCreateApp = view.CanCreateApp && f.OrgMember && f.MembershipID != "" && vaultRights(f, vaultAppCreate) == nil
	return view
}

func appCreationEligible(f rbac.Facts, scope vaultBindingRecord, quota *vaultQuota, count int, growth bool, prove func() bool) bool {
	if !growth || count < 0 || count >= 20 || f.Project == nil || f.Project.ID != scope.Namespace.ProjectID || !f.OrgMember || f.MembershipID == "" ||
		vaultRights(f, vaultAppCreate) != nil || scope.Phase != vaultReady || !scope.Namespace.Valid() || quota == nil || !quota.valid(scope.Namespace) {
		return false
	}
	for _, slot := range quota.Secrets {
		if !slot.Pending {
			return prove != nil && prove()
		}
	}
	return false
}

func (l vaultLogin) view(now time.Time) vaultLoginView {
	state := l.State
	if state == loginAuthorized {
		state = loginPending
	}
	if state == loginActive && !l.active(now) {
		state = "expired"
	}
	view := vaultLoginView{ID: l.ID, Name: l.Name, Path: l.Path, State: state, Expires: l.Expires}
	if l.Kind == loginKubernetes {
		view.Kubernetes = &vaultKubernetesView{ClusterID: l.Workload.ClusterID, Namespace: l.Workload.Namespace, ServiceAccount: l.Workload.ServiceAccount,
			Role: l.ID, Audience: l.Audience, VaultNamespace: l.Scope.Namespace.Path}
	}
	return view
}

// The list is a snapshot, not a notification queue. A refresh replaces the
// earlier warning rather than emitting another event. Only a currently usable
// grant on this inventory item and project epoch can carry a warning.
func (l vaultLogin) listView(scope vaultBindingRecord, quota *vaultQuota, epoch string, now time.Time) vaultLoginView {
	if l.Epoch != epoch {
		l.State = loginBlocked
	}
	view := l.view(now)
	if now.IsZero() || !l.active(now) || !l.matches(scope, quota) {
		return view
	}
	switch left := l.Expires.Sub(now); {
	case left <= 24*time.Hour:
		view.ExpiryWarningDays = 1
	case left <= 14*24*time.Hour:
		view.ExpiryWarningDays = 14
	}
	return view
}

func vaultRandomID() string { var b [12]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }

// Issuance saves the verified revocation handles while the login is blocked.
// Only the creating request can activate it, atomically with the success audit
// on the project lock session after all final rechecks.
type stagedVaultApp struct {
	row      vaultLogin
	provider *vaultProvider
}

func (s *stagedVaultApp) commit(ctx context.Context, a *vaultAudit) error {
	if s.row.State != loginBlocked || s.row.ID != a.item {
		return vault.ErrUnavailable
	}
	db := s.provider.db
	err := db.WithTx(ctx, func(tx context.Context) error {
		var row vaultLogin
		table := db.C(vaultLoginTable)
		if ok, err := table.GetForUpdate(tx, s.row.ID, &row); err != nil || !ok || row != s.row {
			return vault.ErrIdentity
		}
		row.State = loginActive
		if !row.active(time.Now()) {
			return vault.ErrUnavailable
		}
		if ok, err := table.Replace(tx, row.ID, row); err != nil || !ok {
			return vault.ErrUnavailable
		}
		return a.record(tx, audit.OutcomeSuccess)
	})
	a.committed = err == nil
	return err
}
func (s *stagedVaultApp) discard(ctx context.Context) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	_ = s.provider.cleanupBlockedLogin(cleanup, s.row)
}

func (v *vaultProvider) appScope(ctx context.Context, t vaultTarget, org string, in *platformlife.Installation) (vaultBindingRecord, *vaultQuota, error) {
	if in == nil || in.ID != t.installation || in.ServiceID != t.location || in.Status.Providers == nil || in.Status.Providers.Vault != t.service || in.Status.Vault == nil || org == "" {
		return vaultBindingRecord{}, nil, vault.ErrIdentity
	}
	owner := vaultOwner{org, t.installation, t.location, t.region, in.Status.Vault.Workload.ClusterID, in.Status.Vault.SealID}
	id := t.project + ":" + t.service
	row, ok, err := v.bindings.load(ctx, id)
	if err != nil || !ok || !row.owned(t, owner) || row.Phase != vaultReady {
		return vaultBindingRecord{}, nil, vault.ErrIdentity
	}
	quota, err := v.quota(ctx, id, vaultSite{binding: row.Namespace, secretLimit: 100, keyLimit: 10})
	if err != nil || quota == nil || !quota.valid(row.Namespace) {
		return vaultBindingRecord{}, nil, vault.ErrUnavailable
	}
	return row, quota, nil
}
func (v *vaultProvider) withAppNamespace(ctx context.Context, in *platformlife.Installation, row vaultBindingRecord, use func(vault.Namespace, string) error) error {
	return v.login.WithVaultProvisioner(ctx, in, func(c *vault.Client, parent string) error {
		if c == nil || parent == "" {
			return vault.ErrUnavailable
		}
		n, err := c.VerifyNamespace(ctx, parent, row.Namespace)
		if err != nil || n.VerifyEngines(ctx, parent) != nil {
			return vault.ErrIdentity
		}
		return use(n, parent)
	})
}
func (v *vaultProvider) nativeReady(ctx context.Context, in *platformlife.Installation) bool {
	gate, ok := v.login.(vaultNativeGate)
	return ok && gate.VaultNativeReady(ctx, in) == nil
}
func (v *vaultProvider) apps(ctx context.Context, row vaultBindingRecord) ([]vaultLogin, error) {
	var rows []vaultLogin
	err := v.db.C(vaultLoginTable).Find(ctx, pgdoc.M{"scope.id": row.ID, "state": pgdoc.M{"$ne": loginRevoked}}, &rows, pgdoc.Limit(21))
	if err != nil || len(rows) > 20 {
		return nil, vault.ErrUnavailable
	}
	for _, l := range rows {
		if l.Scope != row {
			return nil, vault.ErrIdentity
		}
	}
	return rows, nil
}

func (v *vaultProvider) manageApps(ctx context.Context, t vaultTarget, q vaultRequest, f rbac.Facts, a *vaultAudit) (vaultAnswer, error) {
	if v.db == nil || a.event.Actor == nil || a.event.Actor.ID == "" || vaultRights(f, q.action) != nil {
		return nil, vault.ErrDenied
	}
	org := a.event.OrganizationID
	var answer vaultAnswer
	if q.action == vaultAppList {
		err := v.access.WithVaultAccess(ctx, t.installation, t.service, t.location, t.region, func(ctx context.Context, in *platformlife.Installation, growth bool) error {
			scope, quota, err := v.appScope(ctx, t, org, in)
			if err != nil {
				return err
			}
			rows, err := v.apps(ctx, scope)
			if err != nil {
				return err
			}
			eligible := appCreationEligible(f, scope, quota, len(rows), growth, func() bool {
				_, journal := v.access.(vaultGrantJournal)
				return journal && v.nativeReady(ctx, in) && v.withAppNamespace(ctx, in, scope, func(vault.Namespace, string) error { return nil }) == nil
			})
			now := time.Now().UTC()
			views := make([]vaultLoginView, 0, len(rows))
			for _, l := range rows {
				views = append(views, l.listView(scope, quota, q.appEpoch, now))
			}
			answer = func() any { return vaultAppListView{Logins: views, CanCreateApp: eligible} }
			return nil
		})
		if err != nil {
			return nil, err
		}
		return answer, nil
	}
	journal, ok := v.access.(vaultGrantJournal)
	if !ok {
		return nil, vault.ErrUnavailable
	}
	change := platformlife.VaultFenceEntry{ProjectID: t.project, SubjectID: q.loginID, Action: "revoke_login"}
	creating := q.action == vaultAppCreate
	if creating {
		change.SubjectID, change.Action = vaultRandomID(), "create_login"
	} else if q.action != vaultAppRevoke || !vaultObjectID.MatchString(q.loginID) {
		return nil, vault.ErrInvalid
	}
	a.item = change.SubjectID
	table := v.db.C(vaultLoginTable)
	var selected vaultLogin
	if !creating {
		found, err := table.Get(ctx, q.loginID, &selected)
		if err != nil {
			return nil, vault.ErrUnavailable
		}
		if !found || selected.Scope.ID != t.project+":"+t.service || selected.State == loginRevoked {
			return nil, vault.ErrNotFound
		}
	}
	kind, audience, workload := "", "", vaultWorkload{}
	if creating && q.workload != (vaultWorkload{}) {
		if q.readWorkload == nil {
			return nil, vault.ErrUnavailable
		}
		// Before the regional lock: a slow cluster must not hold up a site.
		var err error
		if workload, err = q.readWorkload(ctx); err != nil {
			return nil, err
		}
		kind, audience = loginKubernetes, loginAudience(change.SubjectID)
	}
	prepare := func(ctx context.Context, in *platformlife.Installation, growth bool) error {
		scope, quota, err := v.appScope(ctx, t, org, in)
		if err != nil {
			return err
		}
		if !creating {
			if selected.ID != q.loginID || selected.Scope != scope {
				return vault.ErrNotFound
			}
			return nil
		}
		if !growth || !v.nativeReady(ctx, in) {
			return vault.ErrUnavailable
		}
		slot, ok := quota.Secrets[q.path]
		if !ok || slot.Pending {
			return vault.ErrNotFound
		}
		rows, err := v.apps(ctx, scope)
		if err != nil {
			return err
		}
		if len(rows) >= 20 {
			return vault.ErrConflict
		}
		for _, l := range rows {
			if l.Name == q.appName {
				return vault.ErrConflict
			}
		}
		selected = vaultLogin{ID: change.SubjectID, Scope: scope, Epoch: q.appEpoch, Name: q.appName, Path: q.path, Item: slot.ID, Credential: vaultRandomID(), Days: q.days, Creator: a.event.Actor.ID, State: loginPending,
			Kind: kind, Workload: workload, Audience: audience}
		if !selected.matches(scope, quota) {
			return vault.ErrIdentity
		}
		if err := v.withAppNamespace(ctx, in, scope, func(vault.Namespace, string) error { return nil }); err != nil {
			return vault.ErrUnavailable
		}
		_, err = table.InsertOne(ctx, selected)
		return err
	}
	apply := func(ctx context.Context, in *platformlife.Installation, growth bool) error {
		scope, quota, err := v.appScope(ctx, t, org, in)
		if err != nil || selected.Scope != scope || selected.ID != change.SubjectID {
			return vault.ErrIdentity
		}
		state := loginBlocked
		if creating {
			if !growth || !selected.matches(scope, quota) {
				return vault.ErrUnavailable
			}
			state = loginAuthorized
		}
		return v.db.WithTx(ctx, func(tx context.Context) error {
			var current vaultLogin
			if ok, err := table.GetForUpdate(tx, selected.ID, &current); err != nil || !ok {
				return vault.ErrIdentity
			}
			next := selected
			next.State = state
			if current == next {
				return nil
			}
			if current != selected {
				return vault.ErrIdentity
			}
			if next.State == loginBlocked {
				return v.saveBlockedLogin(tx, next)
			}
			if ok, err := table.Replace(tx, next.ID, next); err != nil || !ok {
				return vault.ErrUnavailable
			}
			return nil
		})
	}
	// A retry after the local block only needs cleanup, not a second entry.
	if selected.State != loginBlocked {
		if err := journal.WithVaultGrantChange(ctx, t.installation, t.service, t.location, t.region, change, prepare, apply); err != nil {
			return nil, err
		}
	}
	// Never issue under an incomplete fence. A failed cleanup leaves the portal
	// block intact and the same immutable login available for another revoke.
	if creating {
		selected.State = loginAuthorized
	} else {
		selected.State = loginBlocked
	}
	err := v.access.WithVaultAccess(ctx, t.installation, t.service, t.location, t.region, func(ctx context.Context, in *platformlife.Installation, growth bool) error {
		scope, quota, err := v.appScope(ctx, t, org, in)
		if err != nil || scope != selected.Scope {
			return vault.ErrIdentity
		}
		var current vaultLogin
		if ok, err := table.Get(ctx, selected.ID, &current); err != nil || !ok || current != selected {
			return vault.ErrIdentity
		}
		if creating && (!growth || !selected.matches(scope, quota) || !v.nativeReady(ctx, in)) {
			return vault.ErrUnavailable
		}
		return v.withAppNamespace(ctx, in, scope, func(n vault.Namespace, parent string) error {
			if !creating {
				if err := v.cleanupApp(ctx, n, parent, selected); err != nil {
					return err
				}
				selected.State = loginRevoked
				answer = func() any { return selected.view(time.Now()) }
				return nil
			}
			var credential vault.AppCredential
			issued := time.Now().UTC()
			if kind == loginKubernetes {
				if selected.Role, err = n.CreateApp(ctx, parent, selected.grant()); err != nil {
					return vault.ErrUnavailable
				}
				selected.Expires = issued.AddDate(0, 0, selected.Days)
			} else {
				if credential, err = n.IssueApp(ctx, parent, selected.grant()); err != nil || credential.Reveal() == "" {
					return vault.ErrUnavailable
				}
				selected.Role, selected.Accessor, selected.Expires = credential.RoleID(), credential.Accessor(), credential.Expiry().UTC()
			}
			// A cancelled request may still have issued a credential. Preserve the
			// lock session and record how to clean it up before leaving the site.
			stage, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			selected.State = loginBlocked
			if ok, err := table.Replace(stage, selected.ID, selected); err != nil || !ok {
				return vault.ErrUnavailable
			}
			a.staged = &stagedVaultApp{row: selected, provider: v}
			answer = func() any {
				if kind == loginKubernetes { // released only after the commit made it active
					made := selected
					made.State = loginActive
					return made.view(issued)
				}
				return map[string]any{"id": selected.ID, "roleId": credential.RoleID(), "secretId": credential.Reveal(), "expiresAt": credential.Expiry(), "namespace": scope.Namespace.Path}
			}
			return nil
		})
	})
	if err != nil || answer == nil {
		return nil, vault.ErrUnavailable
	}
	return answer, nil
}
