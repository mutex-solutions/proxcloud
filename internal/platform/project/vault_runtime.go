package project

import (
	"context"
	"log/slog"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// Callbacks keep the installation lock, provisioner and scoped lease live only
// for their nested operation. Returning a token/client in a resolved DTO would
// release the fence too early and make revocation failures invisible.
type vaultAccess interface {
	WithVaultAccess(context.Context, string, string, string, string, func(context.Context, *platformlife.Installation, bool) error) error
	WithVaultRead(context.Context, string, string, string, string, func(context.Context, *platformlife.Installation, bool) error) error
}

type vaultProvisioner interface {
	WithVaultProvisioner(context.Context, *platformlife.Installation, func(*vault.Client, string) error) error
}

type vaultProvider struct {
	db            *pgdoc.DB
	access        vaultAccess
	login         vaultProvisioner
	bindings      vaultBindings
	quota         func(context.Context, string, vaultSite) (*vaultQuota, error)
	hasInventory  func(context.Context, string) (bool, error)
	verifyPending func(context.Context, *platformlife.Installation, vault.Binding) error
}

// SetVaultRuntime uses one installation store for the site gate and the
// authenticated mTLS identity. No endpoint or role is supplied by the caller.
func (h *Handler) SetVaultRuntime(jobs *platformlife.VaultJobs) {
	h.vaultProvider = nil
	if jobs == nil || jobs.Store == nil || jobs.Store.DB == nil || h.cloud == nil || h.cloud.DB() != jobs.Store.DB {
		return
	}
	db := jobs.Store.DB
	h.vaultProvider = &vaultProvider{
		db: db, access: jobs, login: jobs.Store, bindings: vaultBindingStore{db},
		hasInventory: func(ctx context.Context, id string) (bool, error) {
			return db.C("vault_inventory").Exists(ctx, pgdoc.M{"_id": id})
		},
		verifyPending: func(ctx context.Context, in *platformlife.Installation, b vault.Binding) error {
			return jobs.Store.WithVaultProvisioner(ctx, in, func(client *vault.Client, token string) error {
				_, err := client.VerifyNamespace(ctx, token, b)
				return err
			})
		},
		quota: func(ctx context.Context, id string, site vaultSite) (*vaultQuota, error) {
			return loadVaultQuota(ctx, db, id, site)
		},
	}
	jobs.BlockGrant = h.vaultProvider.blockPendingGrant
	jobs.ForgetItem = h.vaultProvider.finishPendingForget
	jobs.CutoverProjects = h.vaultProvider.cutoverProjects
}

// vaultReadOnly names the requests that share the project lock and the proof of
// the site: they change neither the site nor a row that another reader uses.
func vaultReadOnly(action string) bool {
	switch action {
	case vaultOverview, vaultReviewShow, vaultMetadata, vaultPaths, vaultVersions, vaultReveal, vaultKeys, vaultEncrypt, vaultDecrypt,
		vaultAppList, vaultAppPreview, vaultSessionList, vaultNativeLogin, vaultNativeOIDC, vaultNativeRead, vaultNativeLookup, vaultNativeMeta, vaultNativeList, vaultNativeCaps:
		return true
	}
	return false
}

// logVaultGate says why a request ends in a 503. read is what the gate saw, never a secret or its path.
func logVaultGate(t vaultTarget, action, gate string, read any) {
	slog.Warn("vault: request refused", "project", t.project, "service", t.service, "action", action, "gate", gate, "read", read)
}

// noNewVaultData refuses what needs room or a fresh backup. ctx is of the callback of the site.
func noNewVaultData(ctx context.Context, t vaultTarget, action string) error {
	gate := platformlife.VaultGateOf(ctx)
	logVaultGate(t, action, gate.Name, gate.Read)
	return vault.ErrNoNewData
}

func (v *vaultProvider) admit(ctx context.Context, t vaultTarget, action string, use func(context.Context, *platformlife.Installation, bool) error) error {
	admission := v.access.WithVaultAccess
	if vaultReadOnly(action) {
		admission = v.access.WithVaultRead
	}
	return admission(ctx, t.installation, t.service, t.location, t.region, use)
}

func vaultOperationRole(action string) string {
	switch action {
	case vaultVersions, vaultReveal, vaultRelease:
		return vault.ProjectKVRead
	case vaultWrite, vaultDelete, vaultUndo:
		return vault.ProjectKVWrite
	case vaultDestroy:
		return vault.ProjectKVAdmin
	case vaultRestore:
		return vault.ProjectKVRestore
	case vaultKeys, vaultDecrypt:
		return vault.ProjectTransitRead
	case vaultEncrypt:
		return vault.ProjectTransitWrite
	case vaultCreate, vaultRotate:
		return vault.ProjectTransitAdmin
	case vaultKeyConfig, vaultKeyDelete:
		return vault.ProjectTransitManage
	}
	return ""
}

type vaultSetup struct {
	client      *vault.Client
	token, role string
	ns          vault.Namespace
}

func (*vaultSetup) String() string   { return "[redacted]" }
func (*vaultSetup) GoString() string { return "[redacted]" }

func (s *vaultSetup) reconcile(ctx context.Context, i vault.Intent) (vault.Binding, error) {
	return s.client.ReconcileNamespace(ctx, s.token, i)
}

func (s *vaultSetup) prepare(ctx context.Context, b vault.Binding) error {
	if err := s.client.PrepareEngines(ctx, s.token, b); err != nil {
		return err
	}
	n, err := s.client.VerifyNamespace(ctx, s.token, b)
	if err != nil {
		return err
	}
	if err := n.PrepareProjectPolicies(ctx, s.token); err != nil {
		return err
	}
	return n.VerifyEmptyProject(ctx, s.token)
}

func (s *vaultSetup) verify(ctx context.Context, b vault.Binding) error {
	n, err := s.client.VerifyNamespace(ctx, s.token, b)
	if err != nil {
		return err
	}
	if err = n.VerifyEngines(ctx, s.token); err != nil {
		return err
	}
	roles := []string{s.role}
	switch s.role {
	case "":
		// Readiness covers the console contract. Existing namespaces get the
		// fixed destroy and key management scopes on first use.
		roles = []string{vault.ProjectKVRead, vault.ProjectKVWrite, vault.ProjectKVRestore, vault.ProjectTransitRead, vault.ProjectTransitWrite, vault.ProjectTransitAdmin}
	case vault.ProjectKVAdmin:
		roles = nil // withChild adds and checks this role
	case vault.ProjectTransitManage:
		// Verify the original admin grant before setting up the dedicated
		// config/delete role in withChild. Verification stays read-only.
		roles = []string{vault.ProjectTransitAdmin}
	}
	for _, role := range roles {
		if err = n.VerifyProjectPolicy(ctx, s.token, role); err != nil {
			return err
		}
	}
	s.ns = n
	return nil
}

type vaultSession interface {
	vaultNamespaceSetup
	withChild(context.Context, func(vaultData, string, string) error) error
}

func (s *vaultSetup) withChild(ctx context.Context, use func(vaultData, string, string) error) error {
	if s.role == "" {
		return vault.ErrDenied
	}
	// Existing ready namespaces predate these fixed roles. Add one only on an
	// authorized destroy or key management request, never on a readiness read.
	var err error
	switch s.role {
	case vault.ProjectKVAdmin:
		err = s.ns.PrepareProjectKVAdmin(ctx, s.token)
	case vault.ProjectTransitManage:
		err = s.ns.PrepareTransitManagement(ctx, s.token)
	}
	if err != nil {
		return err
	}
	return s.ns.WithProjectToken(ctx, s.token, s.role, func(child string) error {
		if child == "" || child == s.token {
			return vault.ErrIdentity
		}
		return use(s.ns, child, s.token)
	})
}

func (v *vaultProvider) serve(ctx context.Context, s vaultSession, t vaultTarget, owner vaultOwner, growth bool, q vaultRequest, f rbac.Facts, a *vaultAudit) (vaultAnswer, error) {
	b, err := resolveVaultBinding(ctx, v.bindings, s, t, owner, q.action == vaultEnable)
	if err != nil {
		logVaultGate(t, q.action, "namespace", err)
		return nil, vault.ErrUnavailable
	}
	site := vaultSite{binding: b, growth: growth, secretLimit: vaultSecretLimit, keyLimit: vaultKeyLimit}
	id := t.project + ":" + t.service
	quota, err := v.quota(ctx, id, site)
	if err != nil || quota == nil || !quota.valid(b) {
		logVaultGate(t, q.action, "inventory", "the inventory of the project could not be read or is of another namespace")
		return nil, vault.ErrUnavailable
	}
	if q.path != "" {
		a.item = quota.Secrets[q.path].ID
	} else if q.key != "" {
		a.item = quota.Keys[q.key].ID
	}
	switch q.action {
	case vaultOverview, vaultEnable:
		n := quota.counts()
		summary := vaultSummary{State: vaultReady, Service: t.service, Location: t.location, SecretCount: n.Secrets, KeyCount: n.Keys, SecretLimit: quota.secretLimit, KeyLimit: quota.keyLimit,
			Read: rbac.Decide(f, rbac.VaultRead).Allowed, Write: rbac.Decide(f, rbac.VaultWrite).Allowed, Admin: rbac.Decide(f, rbac.VaultAdmin).Allowed, CanRemove: vaultRights(f, vaultRemove) == nil}
		return func() any { return summary }, nil
	case vaultPaths:
		paths := vaultNames(quota.Secrets)
		return func() any {
			return map[string]any{"paths": paths, "quarantined": append([]string{}, quota.QuarantinedSecrets...)}
		}, nil
	}
	var answer vaultAnswer
	execute := func(ctx context.Context) error {
		return s.withChild(ctx, func(ns vaultData, child, service string) error {
			var e error
			answer, e = quota.execute(ctx, ns, child, service, q, a)
			return e
		})
	}
	if vaultReadOnly(q.action) && (quota.Secrets[q.path].Pending || quota.Keys[q.key].Pending) {
		// Repair writes the whole inventory, and other readers share the
		// project lock: one at a time, each from the current row.
		err = v.db.WithAdvisoryLockWait(ctx, "vault-repair:"+id, false, vaultProjectWait, func(ctx context.Context) error {
			if quota, err = v.quota(ctx, id, site); err != nil || quota == nil || !quota.valid(b) {
				return vault.ErrUnavailable
			}
			return execute(ctx)
		})
	} else {
		err = execute(ctx)
	}
	if err != nil {
		return nil, err
	}
	if answer == nil {
		return nil, vault.ErrUnavailable
	}
	return answer, nil
}

// Everything that can touch the managed site, including the live evidence
// checks, runs after a durable intent. All errors suppress any staged value.
func (v *vaultProvider) run(ctx context.Context, t vaultTarget, q vaultRequest, f rbac.Facts, a *vaultAudit) (vaultAnswer, error) {
	if f.Project == nil || f.Project.ID != t.project || !f.OrgMember || f.MembershipID == "" ||
		t.project != q.project || t.service != q.service || t.location == "" || t.location != q.location || t.region == "" || t.installation == "" ||
		a.event.OrganizationID == "" || a.event.ProjectID != t.project || a.service != t.service || a.event.Action != q.action {
		return nil, vault.ErrIdentity
	}
	if err := q.rights(f); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if q.action == vaultMetadata {
		return a.dispatch(ctx, func() (vaultAnswer, error) { return v.metadata(ctx, t, a.event.OrganizationID) })
	}
	if q.action == vaultToken {
		return a.dispatch(ctx, func() (vaultAnswer, error) { return v.issueCLI(ctx, t, q, f, a) })
	}
	if q.action == vaultSessionList || q.action == vaultSessionRevoke {
		a.item = q.sessionID
		return a.dispatch(ctx, func() (vaultAnswer, error) { return v.manageSessions(ctx, t, q, a) })
	}
	if q.action == vaultForget {
		return v.forgetItem(ctx, t, q, a)
	}
	if q.action == vaultAppPreview {
		return a.dispatch(ctx, func() (vaultAnswer, error) {
			policy := q.grant.ACL(q.path)
			if policy == "" {
				return nil, vault.ErrInvalid
			}
			return func() any { return map[string]string{"policy": policy} }, nil
		})
	}
	if q.action == vaultAppList || q.action == vaultAppCreate || q.action == vaultAppReplace || q.action == vaultAppRevoke {
		return a.dispatch(ctx, func() (vaultAnswer, error) { return v.manageApps(ctx, t, q, f, a) })
	}
	return a.dispatch(ctx, func() (vaultAnswer, error) {
		var answer vaultAnswer
		err := v.admit(ctx, t, q.action, func(locked context.Context, in *platformlife.Installation, growth bool) error {
			if in == nil || in.ID != t.installation || in.ServiceID != t.location || in.Status.Providers == nil || in.Status.Providers.Vault != t.service ||
				in.Status.Vault == nil || in.Status.Vault.SealID == "" || in.Status.Vault.Workload.ClusterID == "" {
				return vault.ErrIdentity
			}
			if !growth && (q.action == vaultEnable || q.action == vaultWrite || q.action == vaultRestore || q.action == vaultCreate || q.action == vaultRotate) {
				return noNewVaultData(locked, t, q.action)
			}
			owner := vaultOwner{a.event.OrganizationID, t.installation, t.location, t.region, in.Status.Vault.Workload.ClusterID, in.Status.Vault.SealID}
			id := t.project + ":" + t.service
			row, found, err := v.bindings.load(locked, id)
			if err != nil || found && !row.owned(t, owner) {
				logVaultGate(t, q.action, "binding", "the project's record cannot be read or belongs to another Vault")
				return vault.ErrUnavailable
			}
			if q.action == vaultRemove || found && row.removing() {
				var e error
				answer, e = v.remove(locked, t, row, found, q, a)
				return e
			}
			if q.action == vaultReviewShow || q.action == vaultReviewEnd {
				if !found || row.Phase != vaultReview {
					return vault.ErrConflict
				}
				var e error
				answer, e = v.review(locked, in, row, q)
				return e
			}
			if found && row.Phase == vaultReview {
				if q.action != vaultOverview {
					return vault.ErrConflict
				}
				l, err := v.quota(locked, id, vaultSite{binding: row.Namespace, secretLimit: vaultSecretLimit, keyLimit: vaultKeyLimit})
				if err != nil {
					return vault.ErrUnavailable
				}
				n := l.counts()
				summary := vaultSummary{State: vaultReview, Service: t.service, Location: t.location, SecretCount: n.Secrets, KeyCount: n.Keys, SecretLimit: l.secretLimit, KeyLimit: l.keyLimit,
					CanReview: vaultRights(f, vaultReviewEnd) == nil, CanRemove: vaultRights(f, vaultRemove) == nil}
				// No binding row: a closed Vault has no usage, login or connection to show.
				if err := v.describe(locked, &summary, in, t, vaultBindingRecord{}, q, f); err != nil {
					return err
				}
				answer = func() any { return summary }
				return nil
			}
			pending := found && row.Phase != vaultReady
			canOffer := growth && vaultRights(f, vaultEnable) == nil
			if q.action == vaultOverview && canOffer && (!found || pending) || q.action == vaultEnable && pending {
				// Never start or resume setup over unexpected inventory.
				if v.hasInventory == nil {
					return vault.ErrUnavailable
				}
				if exists, err := v.hasInventory(locked, id); err != nil || exists {
					logVaultGate(t, q.action, "inventory", "the project's inventory cannot be read or is not empty before setup")
					return vault.ErrUnavailable
				}
			}
			if q.action == vaultOverview && (!found || pending) {
				summary := vaultSummary{State: "disabled", Service: t.service, Location: t.location, SecretLimit: vaultSecretLimit, KeyLimit: vaultKeyLimit, CanEnable: canOffer, CanRemove: vaultRights(f, vaultRemove) == nil}
				if pending {
					summary.State = vaultPending
				}
				// GET never reconciles an ID-less intent. An acknowledged ID can
				// only be checked read-only; POST rechecks before any writes. A setup
				// that cannot be resumed can still be removed.
				if canOffer && row.Phase == vaultConfiguring && (v.verifyPending == nil || v.verifyPending(locked, in, row.Namespace) != nil) {
					summary.CanEnable = false
				}
				if err := v.describe(locked, &summary, in, t, vaultBindingRecord{}, q, f); err != nil {
					return err
				}
				answer = func() any { return summary }
				return nil
			}
			if q.action != vaultEnable {
				if !found {
					return vault.ErrNotFound
				}
				if pending {
					return vault.ErrConflict
				}
			}
			return v.login.WithVaultProvisioner(locked, in, func(client *vault.Client, token string) error {
				if client == nil || token == "" {
					return vault.ErrUnavailable
				}
				setup := &vaultSetup{client: client, token: token, role: vaultOperationRole(q.action)}
				var e error
				answer, e = v.serve(locked, setup, t, owner, growth, q, f, a)
				if e != nil || answer == nil || q.action != vaultOverview && q.action != vaultEnable {
					return e
				}
				if row, _, e = v.bindings.load(locked, id); e != nil { // enabling has just saved it
					logVaultGate(t, q.action, "binding", "the project's record cannot be read")
					return vault.ErrUnavailable
				}
				summary := answer().(vaultSummary)
				if e = v.describe(locked, &summary, in, t, row, q, f); e != nil {
					return e
				}
				answer = func() any { return summary }
				return nil
			})
		})
		if err != nil {
			return nil, err
		}
		if answer == nil || ctx.Err() != nil {
			return nil, vault.ErrUnavailable
		}
		return answer, nil
	})
}
