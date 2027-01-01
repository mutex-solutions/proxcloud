package project

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vaulteso"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// These contracts are intentionally mandatory. A deployment with only a
// private backend cannot issue application credentials, even to an owner.
type vaultNativeGate interface {
	VaultNativeReady(context.Context, *platformlife.Installation) error
	VaultUIReady(context.Context, *platformlife.Installation) bool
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
// identity for an exact path or key, and the directory itself for a prefix. A
// Kubernetes login names one account of one cluster instead of a SecretID.
type vaultLogin struct {
	ID           string             `json:"id"`
	Scope        vaultBindingRecord `json:"scope"`
	Epoch        string             `json:"epoch"`
	Name         string             `json:"name"`
	Path         string             `json:"path"`
	Item         string             `json:"item"`
	Grant        vault.AppPolicy    `json:"grant,omitzero"`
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
	Replaces     string             `json:"replaces,omitempty"`
	ReplacedBy   string             `json:"replacedBy,omitempty"`
	LastUsed     time.Time          `json:"lastUsedAt,omitzero"`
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
	return vault.AppGrant{ID: l.ID, CredentialID: l.Credential, Path: l.Path, Days: l.Days, Grant: l.Grant, NoSecret: l.Kind == loginKubernetes}
}
func (l vaultLogin) validKind() bool {
	if l.Kind == loginKubernetes {
		return l.Workload.AccountUID != "" && l.Audience == loginAudience(l.ID)
	}
	return l.Kind == "" && l.Workload == vaultWorkload{} && l.Audience == ""
}

// Exact grants cannot follow a deleted and recreated item. A directory grant
// follows the named directory, but individual operations still use inventory.
func appGrantItem(quota *vaultQuota, grant vault.AppPolicy, path string) string {
	if !grant.Valid(path) {
		return ""
	}
	if grant.Kind == vault.AppKVPrefix {
		return path
	}
	slot := quota.Secrets[path]
	if grant.Kind == vault.AppTransit {
		slot = quota.Keys[path]
	}
	if slot.Pending || !vaultObjectID.MatchString(slot.ID) {
		return ""
	}
	return slot.ID
}

func appGrantAllowed(f rbac.Facts, grant vault.AppPolicy) bool {
	return !grant.Update && !grant.Encrypt || rbac.Decide(f, rbac.VaultWrite).Allowed
}

func (l vaultLogin) matches(row vaultBindingRecord, quota *vaultQuota) bool {
	return l.validKind() && l.Scope == row && row.Phase == vaultReady && quota.Binding == row.Namespace &&
		l.Item != "" && appGrantItem(quota, l.Grant, l.Path) == l.Item &&
		vaultObjectID.MatchString(l.ID) && vaultObjectID.MatchString(l.Credential) && l.Credential != l.ID &&
		l.Epoch != "" && vault.ValidKey(l.Name) && l.Days >= 1 && l.Days <= 365
}
func (l vaultLogin) active(now time.Time) bool {
	handles := appUUID.MatchString(l.Role) && (l.Kind == loginKubernetes && l.Accessor == "" ||
		l.Kind == "" && appUUID.MatchString(l.Accessor) && l.Role != l.Accessor)
	return l.State == loginActive && !l.RoleDeleting && handles && l.Expires.After(now)
}

type vaultLoginView struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	Path              string    `json:"path"`
	State             string    `json:"state"`
	Expires           time.Time `json:"expiresAt,omitzero"`
	ExpiryWarningDays int       `json:"expiryWarningDays,omitempty"`
	LastUsed          time.Time `json:"lastUsedAt,omitzero"`
	ReplacedBy        string    `json:"replacedBy,omitempty"`
	CanReplace        bool      `json:"canReplace,omitempty"`
	CreatorDeparted   bool      `json:"creatorDeparted,omitempty"`
	Policy            string    `json:"policy,omitempty"`
	grant             vault.AppPolicy
	Kubernetes        *vaultKubernetesView `json:"kubernetes,omitempty"`
}

// The list repeats the public login metadata, not the requested ESO projection.
type vaultKubernetesView struct {
	ClusterID      string `json:"clusterId"`
	Namespace      string `json:"namespace"`
	ServiceAccount string `json:"serviceAccount"`
	Role           string `json:"role"`
	Audience       string `json:"audience"`
	VaultNamespace string `json:"vaultNamespace"`
	ESOYAML        string `json:"esoYaml,omitempty"`
}

type vaultAppListView struct {
	Logins       []vaultLoginView `json:"logins"`
	CanCreateApp bool             `json:"canCreateApp"`
}

// This projection can only narrow the result of verified site admission.
// Listing and revocation stay available without the optional native ingress.
func (view vaultAppListView) current(f rbac.Facts) vaultAppListView {
	eligible := f.OrgMember && f.MembershipID != "" && vaultRights(f, vaultAppCreate) == nil
	view.CanCreateApp = view.CanCreateApp && eligible
	for i := range view.Logins {
		login := &view.Logins[i]
		login.CanReplace = login.CanReplace && eligible && appGrantAllowed(f, login.grant)
	}
	return view
}

func appIssuanceEligible(f rbac.Facts, scope vaultBindingRecord, quota *vaultQuota, growth bool, prove func() bool) bool {
	if !growth || f.Project == nil || f.Project.ID != scope.Namespace.ProjectID || !f.OrgMember || f.MembershipID == "" ||
		vaultRights(f, vaultAppCreate) != nil || scope.Phase != vaultReady || !scope.Namespace.Valid() || quota == nil || !quota.valid(scope.Namespace) {
		return false
	}
	return prove != nil && prove()
}

func (l vaultLogin) view(now time.Time) vaultLoginView {
	state := l.State
	if state == loginAuthorized {
		state = loginPending
	}
	if state == loginActive && !l.active(now) {
		state = "expired"
	}
	view := vaultLoginView{ID: l.ID, Name: l.Name, Path: l.Path, State: state, Expires: l.Expires, LastUsed: l.LastUsed, ReplacedBy: l.ReplacedBy, Policy: l.Grant.ACL(l.Path), grant: l.Grant}
	if l.Kind == loginKubernetes {
		view.Kubernetes = &vaultKubernetesView{ClusterID: l.Workload.ClusterID, Namespace: l.Workload.Namespace, ServiceAccount: l.Workload.ServiceAccount,
			Role: l.ID, Audience: l.Audience, VaultNamespace: l.Scope.Namespace.Path}
	}
	return view
}

// The list is a snapshot, not a notification queue. A refresh replaces the
// earlier warning rather than emitting another event. Only a currently usable
// grant on this inventory item and project epoch can carry a warning.
func (l vaultLogin) listView(scope vaultBindingRecord, quota *vaultQuota, epoch string, now time.Time, creatorDeparted bool) vaultLoginView {
	if l.Epoch != epoch {
		l.State = loginBlocked
	}
	view := l.view(now)
	view.CreatorDeparted = creatorDeparted
	if now.IsZero() || l.ReplacedBy != "" || !l.active(now) || !l.matches(scope, quota) {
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
	row          vaultLogin
	previous     vaultLogin
	overlapHours int
	provider     *vaultProvider
}

// The old grant and all its sessions are bounded by this row on every use.
// Never extend a shorter original expiry, even during a long overlap.
func (l *vaultLogin) replace(next vaultLogin, hours int, now time.Time) error {
	if hours < 0 || hours > 24 || !l.active(now) || l.ReplacedBy != "" || next.Replaces != l.ID || next.ID == l.ID ||
		next.Scope != l.Scope || next.Epoch != l.Epoch || next.Name != l.Name || next.Path != l.Path || next.Item != l.Item || next.Grant != l.Grant || next.Days != l.Days ||
		next.Role == l.Role || next.Credential == l.Credential || next.Accessor == l.Accessor {
		return vault.ErrConflict
	}
	l.ReplacedBy = next.ID
	if end := now.Add(time.Duration(hours) * time.Hour); end.Before(l.Expires) {
		l.Expires = end
	}
	if hours == 0 {
		l.State = loginBlocked
	}
	return nil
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
		now := time.Now().UTC()
		if !row.active(now) {
			return vault.ErrUnavailable
		}
		if row.Replaces != "" {
			var old vaultLogin
			if ok, err := table.GetForUpdate(tx, row.Replaces, &old); err != nil || !ok || old != s.previous {
				return vault.ErrConflict
			}
			if err := old.replace(row, s.overlapHours, now); err != nil {
				return err
			}
			if old.State == loginBlocked {
				if err := s.provider.saveBlockedLogin(tx, old); err != nil {
					return err
				}
			} else if ok, err := table.Replace(tx, old.ID, old); err != nil || !ok {
				return vault.ErrUnavailable
			}
			s.previous = old
		}
		if ok, err := table.Replace(tx, row.ID, row); err != nil || !ok {
			return vault.ErrUnavailable
		}
		return a.record(tx, audit.OutcomeSuccess)
	})
	a.committed = err == nil
	if a.committed && s.previous.State == loginBlocked {
		// Already cut off locally. Maintenance retries a failed upstream cleanup.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_ = s.provider.cleanupBlockedLogin(cleanup, s.previous)
	}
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
	if err == nil && ok && row.owned(t, owner) && row.Phase == vaultReview {
		return vaultBindingRecord{}, nil, vault.ErrConflict
	}
	if err != nil || !ok || !row.owned(t, owner) || row.Phase != vaultReady {
		return vaultBindingRecord{}, nil, vault.ErrIdentity
	}
	quota, err := v.quota(ctx, id, vaultSite{binding: row.Namespace, secretLimit: vaultSecretLimit, keyLimit: vaultKeyLimit})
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

// At most one replacing pair per logical name, including an interrupted
// issuance awaiting cleanup. A second replacement must wait for the old row.
func (v *vaultProvider) apps(ctx context.Context, row vaultBindingRecord) ([]vaultLogin, map[string]int, error) {
	var rows []vaultLogin
	err := v.db.C(vaultLoginTable).Find(ctx, pgdoc.M{"scope.id": row.ID, "state": pgdoc.M{"$ne": loginRevoked}}, &rows, pgdoc.Limit(41))
	if err != nil || len(rows) > 40 {
		return nil, nil, vault.ErrUnavailable
	}
	names := make(map[string]int)
	for _, l := range rows {
		names[l.Name]++
		if l.Scope != row || names[l.Name] > 2 || len(names) > 20 {
			return nil, nil, vault.ErrIdentity
		}
	}
	return rows, names, nil
}

func (v *vaultProvider) manageApps(ctx context.Context, t vaultTarget, q vaultRequest, f rbac.Facts, a *vaultAudit) (vaultAnswer, error) {
	if v.db == nil || a.event.Actor == nil || a.event.Actor.ID == "" || q.rights(f) != nil {
		return nil, vault.ErrDenied
	}
	organization := a.event.OrganizationID
	var answer vaultAnswer
	if q.action == vaultAppList {
		err := v.admit(ctx, t, q.action, func(ctx context.Context, in *platformlife.Installation, growth bool) error {
			scope, quota, err := v.appScope(ctx, t, organization, in)
			if err != nil {
				return err
			}
			rows, names, err := v.apps(ctx, scope)
			if err != nil {
				return err
			}
			eligible := appIssuanceEligible(f, scope, quota, growth, func() bool {
				_, journal := v.access.(vaultGrantJournal)
				return journal && v.nativeReady(ctx, in) && v.withAppNamespace(ctx, in, scope, func(vault.Namespace, string) error { return nil }) == nil
			})
			now := time.Now().UTC()
			views := make([]vaultLoginView, 0, len(rows))
			departed := make(map[string]bool)
			members := org.NewRepo(v.db)
			for _, l := range rows {
				if _, seen := departed[l.Creator]; !seen && l.Creator != "" {
					member, err := members.FindMember(ctx, organization, l.Creator)
					if err != nil {
						return vault.ErrUnavailable
					}
					departed[l.Creator] = member == nil
				}
				view := l.listView(scope, quota, q.appEpoch, now, departed[l.Creator])
				view.CanReplace = eligible && appGrantAllowed(f, l.Grant) && l.Kind == "" && names[l.Name] == 1 && l.ReplacedBy == "" && view.State == loginActive && l.matches(scope, quota)
				views = append(views, view)
			}
			answer = func() any { return vaultAppListView{Logins: views, CanCreateApp: eligible && len(names) < 20} }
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
	replacing := q.action == vaultAppReplace
	if replacing && (!vaultObjectID.MatchString(q.loginID) || q.overlapHours < 0 || q.overlapHours > 24) {
		return nil, vault.ErrInvalid
	}
	creating := q.action == vaultAppCreate || replacing
	if creating {
		change.SubjectID, change.Action = vaultRandomID(), "create_login"
	} else if q.action != vaultAppRevoke || !vaultObjectID.MatchString(q.loginID) {
		return nil, vault.ErrInvalid
	}
	a.item = change.SubjectID
	table := v.db.C(vaultLoginTable)
	var selected, previous vaultLogin
	if !creating || replacing {
		found, err := table.Get(ctx, q.loginID, &previous)
		if err != nil {
			return nil, vault.ErrUnavailable
		}
		if !found || previous.ID != q.loginID || previous.Scope.ID != t.project+":"+t.service || previous.State == loginRevoked {
			return nil, vault.ErrNotFound
		}
		if replacing {
			q.appName, q.path, q.days, q.grant = previous.Name, previous.Path, previous.Days, previous.Grant
			if !appGrantAllowed(f, q.grant) {
				return nil, vault.ErrDenied
			}
		} else {
			selected = previous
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
		scope, quota, err := v.appScope(ctx, t, organization, in)
		if err != nil {
			return err
		}
		if !creating {
			if selected.ID != q.loginID || selected.Scope != scope {
				return vault.ErrNotFound
			}
			return nil
		}
		if !growth {
			return noNewVaultData(ctx, t, q.action)
		}
		if !v.nativeReady(ctx, in) {
			logVaultGate(t, q.action, "workload_edge", "the workload edge is not enrolled or is not what was enrolled")
			return vault.ErrUnavailable
		}
		item := appGrantItem(quota, q.grant, q.path)
		if item == "" {
			return vault.ErrNotFound
		}
		_, names, err := v.apps(ctx, scope)
		if err != nil {
			return err
		}
		if replacing {
			// Only a SecretID can be replaced: a Kubernetes login has none.
			if previous.Kind != "" || names[q.appName] != 1 || !previous.active(time.Now()) || previous.ReplacedBy != "" || previous.Epoch != q.appEpoch || !previous.matches(scope, quota) {
				return vault.ErrConflict
			}
		} else if len(names) >= 20 || names[q.appName] != 0 {
			return vault.ErrConflict
		}
		selected = vaultLogin{ID: change.SubjectID, Scope: scope, Epoch: q.appEpoch, Name: q.appName, Path: q.path, Item: item, Grant: q.grant, Credential: vaultRandomID(), Days: q.days, Creator: a.event.Actor.ID, State: loginPending,
			Kind: kind, Workload: workload, Audience: audience}
		if replacing {
			selected.Replaces = previous.ID
		}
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
		scope, quota, err := v.appScope(ctx, t, organization, in)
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
		scope, quota, err := v.appScope(ctx, t, organization, in)
		if err != nil || scope != selected.Scope {
			return vault.ErrIdentity
		}
		var current vaultLogin
		if ok, err := table.Get(ctx, selected.ID, &current); err != nil || !ok || current != selected {
			return vault.ErrIdentity
		}
		if creating && !growth {
			return noNewVaultData(ctx, t, q.action)
		}
		if creating && (!selected.matches(scope, quota) || !v.nativeReady(ctx, in)) {
			logVaultGate(t, q.action, "workload_edge", "the workload edge or the granted item changed during the request")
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
			var manifests []byte
			issued := time.Now().UTC()
			if kind == loginKubernetes {
				if q.esoFields != nil {
					if in.Spec.Vault == nil {
						return vault.ErrUnavailable
					}
					manifests, err = vaulteso.RenderLogin(vaulteso.Scope{
						Vault: current.Scope.Namespace, Namespace: current.Workload.Namespace,
						ServiceAccount: current.Workload.ServiceAccount, Path: current.Path,
					}, in.Spec.Vault.Host, current.ID, current.Audience, q.esoFields)
					if err != nil {
						return vault.ErrUnavailable
					}
				}
				if selected.Role, err = n.CreateApp(ctx, parent, selected.grant()); err != nil {
					return vault.ErrUnavailable
				}
				selected.Expires = issued.AddDate(0, 0, selected.Days)
			} else {
				if credential, err = n.IssueApp(ctx, parent, selected.grant()); err != nil || credential.Reveal() == "" {
					slog.Warn("vault: application login not issued", "project", scope.Namespace.ProjectID, "service", scope.Namespace.ServiceID, "err", err)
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
			a.staged = &stagedVaultApp{row: selected, previous: previous, overlapHours: q.overlapHours, provider: v}
			answer = func() any {
				if kind == loginKubernetes { // released only after the commit made it active
					made := selected
					made.State = loginActive
					view := made.view(issued)
					view.Kubernetes.ESOYAML = string(manifests)
					return view
				}
				out := map[string]any{"id": selected.ID, "roleId": credential.RoleID(), "secretId": credential.Reveal(), "expiresAt": credential.Expiry(), "namespace": scope.Namespace.Path}
				if replacing {
					out["previousExpiresAt"] = a.staged.previous.Expires
				}
				return out
			}
			return nil
		})
	})
	if err == vault.ErrNoNewData {
		return nil, err
	}
	if err != nil || answer == nil {
		return nil, vault.ErrUnavailable
	}
	return answer, nil
}
