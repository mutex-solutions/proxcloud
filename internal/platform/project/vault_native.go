package project

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/semaphore"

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
func (s vaultSessionRow) allows(l vaultLogin, now time.Time) bool {
	return !s.Blocked && s.Human == nil && (s.Kind == vaultAppSession || s.Kind == "" && s.PublicID == "") &&
		s.Scope == l.Scope && s.LoginID == l.ID && s.Credential == l.Credential && s.Item == l.Item &&
		s.Accessor != "" && s.Grant == l.Grant && (s.Path == l.Path || s.Path == "" && s.Grant == (vault.AppPolicy{})) && s.Expires.After(now) && !s.Expires.After(l.Expires) && l.active(now)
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

// Leave room in the shared pool for other bindings and console requests.
const vaultNativeAtOnce = 4

type vaultNativeSlots struct {
	sem   *semaphore.Weighted
	users int // Slot holders and requests waiting outside the pool.
}

type vaultNativeAdmission struct {
	mu     sync.Mutex
	active map[string]*vaultNativeSlots
}

func (a *vaultNativeAdmission) acquire(ctx context.Context, id string) (release func(), err error) {
	a.mu.Lock()
	if a.active == nil {
		a.active = make(map[string]*vaultNativeSlots)
	}
	slots := a.active[id]
	if slots == nil {
		slots = &vaultNativeSlots{sem: semaphore.NewWeighted(vaultNativeAtOnce)}
		a.active[id] = slots
	}
	slots.users++
	a.mu.Unlock()

	forget := func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		slots.users--
		if slots.users == 0 {
			delete(a.active, id)
		}
	}
	if err := slots.sem.Acquire(ctx, 1); err != nil {
		forget()
		return nil, err
	}
	return func() {
		slots.sem.Release(1)
		forget()
	}, nil
}

// No public route is registered here. These callbacks belong exclusively to
// the separately authenticated installation router. Never accept a portal
// identity from the edge; human claims come only from the stored session.
// Precheck only establishes that a credential still has a record here. Review
// and use make the authoritative checks under the lock.
func (h *Handler) withVaultApp(ctx context.Context, installation, namespace, action string, precheck func(context.Context, vaultBindingRecord) error, review func(context.Context, vaultTarget, vaultBindingRecord, *vaultAudit, string) error, use func(context.Context, *vaultProvider, vaultBindingRecord, *vaultQuota, vault.Namespace, string, *vaultAudit, string) error) error {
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
	a := vaultAudit{attempt: pgdoc.NewID(), service: t.service, log: h.audit.Log, event: audit.AuditEvent{EventContext: audit.ContextProject, Action: action, RequestInterface: audit.InterfaceVaultApp, ResourceType: "VAULT", ProjectID: t.project, OrganizationID: row.Owner.Organization}}
	if action != vaultNativeLogin {
		a.event.RequestInterface = audit.InterfaceVaultNative
	}
	if precheck != nil {
		if err := precheck(ctx, row); err != nil {
			if a.record(ctx, audit.OutcomeFailure) != nil {
				return vault.ErrUnavailable
			}
			return err
		}
	}
	if !h.vaultRates.allow(row.ID, time.Now()) {
		return vault.ErrRateLimited
	}
	// The slot queue and advisory lock share one wait budget. Once the lock is
	// held, the operation uses the request context, not the acquisition deadline.
	wait, stopWaiting := context.WithTimeout(ctx, vaultProjectWait)
	deadline, _ := wait.Deadline()
	release, err := h.vaultNative.acquire(wait, row.ID)
	stopWaiting()
	if errors.Is(err, context.DeadlineExceeded) {
		return vault.ErrRateLimited
	}
	if err != nil {
		return vault.ErrUnavailable
	}
	defer release()
	called := false
	err = v.db.WithAdvisoryLockWait(ctx, "vault:"+row.ID, vaultReadOnly(action), time.Until(deadline), func(locked context.Context) error {
		called = true
		epoch, err := h.checkAppProject(locked, t, row)
		if err != nil {
			return err
		}
		if err := a.record(locked, "INTENT"); err != nil {
			return err
		}
		if review != nil {
			if err := review(locked, t, row, &a, epoch); err != nil {
				return err
			}
		}
		err = v.admit(locked, t, action, func(c context.Context, in *platformlife.Installation, growth bool) error {
			current, quota, err := v.appScope(c, t, row.Owner.Organization, in)
			if err != nil || current != row || !v.nativeReady(c, in) {
				logVaultGate(t, action, "workload_edge", "the workload edge or the project's record is not what was enrolled")
				return vault.ErrUnavailable
			}
			quota.growth = growth
			return v.withAppNamespace(c, in, row, func(n vault.Namespace, parent string) error { return use(c, v, row, quota, n, parent, &a, epoch) })
		})
		if err != nil {
			return err
		}
		if after, err := h.checkAppProject(locked, t, row); err != nil || after != epoch {
			return vault.ErrDenied
		}
		if action == vaultNativeLogin || action == vaultNativeOIDC {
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
		if err == vault.ErrDenied || err == vault.ErrRateLimited || err == vault.ErrNotFound || err == vault.ErrConflict || err == vault.ErrInvalid || err == vault.ErrNoNewData {
			return err
		}
		if !called && errors.Is(err, context.DeadlineExceeded) {
			return vault.ErrRateLimited
		}
		return vault.ErrUnavailable
	}
	return nil
}

func (h *Handler) VaultAppNativeLogin(ctx context.Context, installation, namespace, roleID, secretID string) (string, vault.NativeSession, error) {
	if !appUUID.MatchString(roleID) || !appUUID.MatchString(secretID) || roleID == secretID {
		return "", vault.NativeSession{}, vault.ErrDenied
	}
	return h.nativeLogin(ctx, installation, namespace, "", roleID, secretID)
}

// VaultKubernetesLogin takes the login ID as the role. The enrolled cluster
// itself reviews the account token, which goes nowhere else.
func (h *Handler) VaultKubernetesLogin(ctx context.Context, installation, namespace, role, jwt string) (string, vault.NativeSession, error) {
	if !vaultObjectID.MatchString(role) || jwt == "" {
		return "", vault.NativeSession{}, vault.ErrDenied
	}
	return h.nativeLogin(ctx, installation, namespace, loginKubernetes, role, jwt)
}

// appLogin finds the one active login that a workload names.
func (v *vaultProvider) appLogin(ctx context.Context, row vaultBindingRecord, kind, role string) (vaultLogin, error) {
	field := "role"
	if kind == loginKubernetes {
		field = "_id"
	}
	var rows []vaultLogin
	if err := v.db.C(vaultLoginTable).Find(ctx, pgdoc.M{"scope.id": row.ID, field: role}, &rows, pgdoc.Limit(2)); err != nil {
		return vaultLogin{}, vault.ErrUnavailable
	}
	if len(rows) != 1 || rows[0].Kind != kind || rows[0].Scope != row || !rows[0].validKind() || !rows[0].active(time.Now()) {
		return vaultLogin{}, vault.ErrDenied
	}
	return rows[0], nil
}

func (v *vaultProvider) recordedLogin(ctx context.Context, row vaultBindingRecord, kind, role, epoch string, a *vaultAudit) (vaultLogin, error) {
	l, err := v.appLogin(ctx, row, kind, role)
	if err != nil {
		return l, err
	}
	if l.Epoch != epoch {
		return l, vault.ErrDenied
	}
	a.event.Actor = &audit.AuditActor{Type: "VAULT_APP", ID: l.ID, DisplayName: l.Name}
	a.item = l.ID
	return l, nil
}

// secret is the SecretID, or the token of the account.
func (h *Handler) nativeLogin(ctx context.Context, installation, namespace, kind, role, secret string) (string, vault.NativeSession, error) {
	var review func(context.Context, vaultTarget, vaultBindingRecord, *vaultAudit, string) error
	if kind == loginKubernetes {
		review = func(c context.Context, t vaultTarget, row vaultBindingRecord, a *vaultAudit, epoch string) error {
			l, err := h.vaultProvider.recordedLogin(c, row, kind, role, epoch, a)
			if err != nil {
				return err
			}
			p, err := h.svc.GetProjectByID(c, t.project)
			if err != nil || p == nil {
				return vault.ErrUnavailable
			}
			return h.reviewVaultWorkload(c, p, t.location, l.Workload, l.Audience, secret)
		}
	}
	var session vault.AppSession
	var ns vault.Namespace
	var policy string
	var expires time.Time
	precheck := func(c context.Context, row vaultBindingRecord) error {
		_, err := h.vaultProvider.appLogin(c, row, kind, role)
		return err
	}
	err := h.withVaultApp(ctx, installation, namespace, vaultNativeLogin, precheck, review, func(c context.Context, v *vaultProvider, row vaultBindingRecord, quota *vaultQuota, n vault.Namespace, parent string, a *vaultAudit, epoch string) error {
		now := time.Now().UTC()
		l, err := v.recordedLogin(c, row, kind, role, epoch, a)
		if err != nil {
			return err
		}
		if !l.matches(row, quota) {
			return vault.ErrDenied
		}
		if err := v.sessionRoom(c, row.ID, ""); err != nil {
			return err
		}
		ns = n
		if kind == loginKubernetes {
			if session, err = n.LoginWorkload(c, parent, l.grant(), l.Role); err != nil {
				return vault.ErrUnavailable // not the fault of the reviewed account
			}
		} else if session, err = n.LoginApp(c, parent, l.grant(), role, secret); err != nil {
			return vault.ErrDenied
		}
		expires = now.Add(time.Duration(session.TTL()) * time.Second)
		if l.Expires.Before(expires) {
			expires = l.Expires
		}
		if !expires.After(time.Now()) {
			return vault.ErrDenied
		}
		policy = l.grant().PolicyName()
		a.appSession = &vaultSessionRow{ID: appDigest(session.Token()), PublicID: vaultRandomID(), Kind: vaultAppSession, Scope: row,
			LoginID: l.ID, Credential: l.Credential, Item: l.Item, Path: l.Path, Grant: l.Grant, Accessor: session.Accessor(), Expires: expires}
		return nil
	})
	if err != nil || time.Until(expires) < time.Second || session.Token() == "" {
		if session.Token() != "" {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = ns.RevokeAppToken(cleanup, session.Token())
		}
		if err == nil {
			err = vault.ErrUnavailable
		}
		return "", vault.NativeSession{}, err
	}
	return session.Token(), vault.NativeSession{Policy: policy, Expires: expires}, nil
}

// vaultHolder is the checked holder of one recorded token: a person, or an
// application with its current fixed grant.
type vaultHolder struct {
	provider *vaultProvider
	quota    *vaultQuota
	ns       vault.Namespace
	parent   string
	audit    *vaultAudit
	session  vaultSessionRow
	login    vaultLogin
	write    bool // only for capabilities
}

// person tells the two kinds apart. withNativeSession has checked the kind.
func (s *vaultHolder) person() bool { return s.session.Human != nil }

func (s *vaultHolder) appAllows(path, cap string) bool {
	return slices.Contains(s.login.Grant.Capabilities(s.login.Path, path), cap)
}

// item only returns committed inventory items; callers check the grant first.
func (s *vaultHolder) item(path string) (string, error) {
	slot, ok := s.quota.Secrets[path]
	if !ok || slot.Pending {
		return "", vault.ErrNotFound
	}
	return slot.ID, nil
}

// Native sessions store no display name. Keep the verified subject even if the name lookup fails.
func (h *Handler) vaultActorName(ctx context.Context, sub string) string {
	u, err := h.users.Live(ctx, sub)
	if err != nil || u == nil {
		return ""
	}
	return u.FullName()
}

func (v *vaultProvider) appSession(ctx context.Context, row vaultBindingRecord, digest string) (vaultSessionRow, error) {
	var s vaultSessionRow
	if found, err := v.db.C(vaultSessionTable).Get(ctx, digest, &s); err != nil || !found || s.Scope != row || s.Blocked || !s.Expires.After(time.Now()) {
		return vaultSessionRow{}, vault.ErrDenied
	}
	return s, nil
}

// withNativeSession checks the record of the token, then the current login or
// the current rights of the person. Everything but a login goes through here.
// An action of the console needs its own right, any other one the right to read.
func (h *Handler) withNativeSession(ctx context.Context, installation, namespace, action, token string, use func(context.Context, *vaultHolder) error) error {
	if token == "" || len(token) > 8192 {
		return vault.ErrDenied
	}
	right := vaultReveal
	if vaultPermission(action) != "" {
		right = action
	}
	digest := appDigest(token)
	precheck := func(c context.Context, row vaultBindingRecord) error {
		_, err := h.vaultProvider.appSession(c, row, digest)
		return err
	}
	var expiry time.Time
	err := h.withVaultApp(ctx, installation, namespace, action, precheck, nil, func(c context.Context, v *vaultProvider, row vaultBindingRecord, quota *vaultQuota, n vault.Namespace, parent string, a *vaultAudit, epoch string) error {
		session, err := v.appSession(c, row, digest)
		if err != nil || token == parent {
			return vault.ErrDenied
		}
		s := vaultHolder{provider: v, quota: quota, ns: n, parent: parent, audit: a, session: session}
		expiry = s.session.Expires
		if s.session.Kind == vaultHumanSession {
			if err := h.checkHumanSession(c, s.session, row, epoch, right); err != nil {
				return err
			}
			sub := s.session.Human.Subject
			a.event.Actor = &audit.AuditActor{Type: audit.ActorUser, ID: sub, DisplayName: h.vaultActorName(c, sub)}
			if err := use(c, &s); err != nil {
				return err
			}
			return h.checkHumanSession(c, s.session, row, epoch, right)
		}
		l := &s.login
		if found, err := v.db.C(vaultLoginTable).Get(c, s.session.LoginID, l); err != nil || !found || !l.matches(row, quota) || l.Epoch != epoch || !s.session.allows(*l, time.Now()) {
			return vault.ErrDenied
		}
		a.event.Actor = &audit.AuditActor{Type: "VAULT_APP", ID: l.ID, DisplayName: l.Name}
		return use(c, &s)
	})
	if err == nil && !expiry.After(time.Now()) {
		return vault.ErrDenied
	}
	return err
}

func (h *Handler) VaultAppRead(ctx context.Context, installation, namespace, token, path string, version uint64) (vault.Secret, error) {
	if !vault.ValidPath(path) {
		return vault.Secret{}, vault.ErrDenied
	}
	var result vault.Secret
	err := h.withNativeSession(ctx, installation, namespace, vaultNativeRead, token, func(c context.Context, s *vaultHolder) error {
		if !s.person() && !s.appAllows("secret/data/"+path, "read") {
			return vault.ErrDenied
		}
		var err error
		if s.audit.item, err = s.item(path); err != nil {
			return err
		}
		s.audit.version = version
		result, err = s.audit.readSecret(c, s.ns, token, path, version) // always the holder's own token
		return err
	})
	if err != nil {
		return vault.Secret{}, err
	}
	return result, nil
}

// VaultNativeSession answers for the token itself. Its generated policy has no
// default policy, so Vault would refuse to look it up.
func (h *Handler) VaultNativeSession(ctx context.Context, installation, namespace, token string) (vault.NativeSession, error) {
	var out vault.NativeSession
	err := h.withNativeSession(ctx, installation, namespace, vaultNativeLookup, token, func(_ context.Context, s *vaultHolder) error {
		out.Expires = s.session.Expires
		switch {
		case !s.person():
			out.Policy = s.login.grant().PolicyName()
		default:
			out.Policy = s.session.Human.policy()
		}
		return nil
	})
	return out, err
}

// VaultNativeRevoke ends the session here before Vault is asked. If the cleanup
// fails, the blocked row stays for the maintenance job.
func (h *Handler) VaultNativeRevoke(ctx context.Context, installation, namespace, token string) error {
	return h.withNativeSession(ctx, installation, namespace, "VAULT_NATIVE_REVOKE", token, func(c context.Context, s *vaultHolder) error {
		s.audit.item = s.session.PublicID
		blocked, err := s.provider.blockSession(c, s.session)
		if err != nil {
			return err
		}
		return s.provider.cleanupSession(c, s.ns, s.parent, blocked)
	})
}

// VaultNativeHistory is for persons only. A workload can list a directory
// if granted, but never read the version history metadata.
func (h *Handler) VaultNativeHistory(ctx context.Context, installation, namespace, token, path string) (vault.History, error) {
	if !vault.ValidPath(path) {
		return vault.History{}, vault.ErrDenied
	}
	var out vault.History
	err := h.withNativeSession(ctx, installation, namespace, vaultNativeMeta, token, func(c context.Context, s *vaultHolder) error {
		if !s.person() {
			return vault.ErrDenied
		}
		var err error
		if s.audit.item, err = s.item(path); err != nil {
			return err
		}
		out, err = s.ns.History(c, token, path)
		return err
	})
	if err != nil {
		return vault.History{}, err
	}
	return out, nil
}

// VaultNativeList names the direct children of a directory, "" for the root,
// from the same inventory as the console. A directory ends with a slash.
func (h *Handler) VaultNativeList(ctx context.Context, installation, namespace, token, dir string) ([]string, error) {
	var out []string
	err := h.withNativeSession(ctx, installation, namespace, vaultNativeList, token, func(c context.Context, s *vaultHolder) error {
		if !s.person() && !s.appAllows("secret/metadata/"+dir, "list") {
			return vault.ErrDenied
		}
		out = vaultChildren(s.quota.Secrets, dir)
		if !s.person() && len(out) > 0 {
			// Restrict the provider's answer to committed inventory children.
			keys, err := s.ns.ListKV(c, token, dir)
			if err != nil {
				return err
			}
			out = slices.DeleteFunc(out, func(key string) bool { return !slices.Contains(keys, key) })
		}
		if len(out) == 0 {
			return vault.ErrNotFound
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// VaultNativeChange runs a write or a Transit request as the same operation of
// the console: one lock, rate, inventory and audit action for both, but the
// caller's own token at Vault. Workload grants allow only CAS updates to
// existing secrets and named Transit operations, not creation or deletion.
func (h *Handler) VaultNativeChange(ctx context.Context, installation, namespace, token, operation, name string, body []byte) (any, error) {
	q, err := nativeChange(operation, name, body)
	if err != nil {
		return nil, err
	}
	var answer vaultAnswer
	err = h.withNativeSession(ctx, installation, namespace, q.action, token, func(c context.Context, s *vaultHolder) error {
		if !s.person() {
			switch q.action {
			case vaultWrite:
				if q.cas == 0 || !s.appAllows("secret/data/"+q.path, "update") {
					return vault.ErrDenied
				}
				if _, err := s.item(q.path); err != nil {
					return err
				}
			case vaultEncrypt, vaultDecrypt:
				if !s.appAllows("transit/"+operation+"/"+q.key, "update") {
					return vault.ErrDenied
				}
			default:
				return vault.ErrDenied
			}
		}
		s.audit.item, s.audit.version = cmp.Or(s.quota.Secrets[q.path].ID, s.quota.Keys[q.key].ID), q.version
		var err error
		answer, err = s.quota.execute(c, s.ns, token, s.parent, q, s.audit)
		return err
	})
	if err != nil {
		return nil, err
	}
	switch q.action {
	case vaultDelete, vaultUndo:
		return nil, nil
	case vaultWrite:
		return map[string]any{"version": answer().(map[string]uint64)["version"], "deletion_time": "", "destroyed": false}, nil
	}
	return answer(), nil
}

// nativeChange reads the body of an OpenBao client. As in the console, a write
// needs its check-and-set version and a deletion names one version.
func nativeChange(operation, name string, body []byte) (vaultRequest, error) {
	obj, err := vaultObject(body, 2)
	if err != nil || !utf8.Valid(body) {
		return vaultRequest{}, vault.ErrInvalid
	}
	q, members, valid := vaultRequest{path: name}, 1, vault.ValidPath(name)
	switch operation {
	case "write":
		q.action, members = vaultWrite, 2
		var options map[string]json.RawMessage
		if options, err = vaultObject(obj["options"], 1); err == nil {
			valid = valid && json.Unmarshal(options["cas"], &q.cas) == nil && q.cas != ^uint64(0)
			q.fields, err = vaultFields(obj["data"])
		}
	case "delete", "undelete":
		q.action = vaultDelete
		if operation == "undelete" {
			q.action = vaultUndo
		}
		var versions []json.Number // the command line sends strings
		if err = json.Unmarshal(obj["versions"], &versions); err == nil && len(versions) == 1 {
			q.version, err = strconv.ParseUint(string(versions[0]), 10, 64)
		}
		valid = valid && q.version != 0
	case "encrypt", "decrypt":
		q.path, q.key, valid = "", name, vault.ValidKey(name)
		if operation == "encrypt" {
			q.action = vaultEncrypt
			q.plaintext, err = vaultPlaintext(obj["plaintext"])
			break
		}
		q.action = vaultDecrypt
		err = json.Unmarshal(obj["ciphertext"], &q.ciphertext)
		valid = valid && vault.ValidCiphertext(q.ciphertext)
	default:
		valid = false
	}
	if err != nil || !valid || len(obj) != members {
		return vaultRequest{}, vault.ErrInvalid
	}
	return q, nil
}

func vaultChildren(slots map[string]vaultSlot, dir string) []string {
	if dir != "" {
		dir += "/"
	}
	var out []string
	for _, name := range vaultNames(slots) {
		rest, ok := strings.CutPrefix(name, dir)
		if !ok {
			continue
		}
		if first, _, deeper := strings.Cut(rest, "/"); deeper {
			rest = first + "/"
		}
		out = append(out, rest)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// VaultNativeCapabilities tells what the token can do on the routes that the
// native endpoint serves. A new route there needs its answer here.
func (h *Handler) VaultNativeCapabilities(ctx context.Context, installation, namespace, token string, paths []string) (map[string][]string, error) {
	out := make(map[string][]string, len(paths))
	err := h.withNativeSession(ctx, installation, namespace, vaultNativeCaps, token, func(c context.Context, s *vaultHolder) error {
		s.write = s.person() && h.checkHumanSession(c, s.session, s.session.Scope, s.session.Human.Epoch, vaultWrite) == nil
		for _, path := range paths {
			out[path] = s.capabilities(path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *vaultHolder) capabilities(path string) []string {
	if !s.person() {
		if caps := s.login.Grant.Capabilities(s.login.Path, path); len(caps) > 0 {
			return caps
		}
		return []string{"deny"}
	}
	if name, ok := strings.CutPrefix(path, "secret/data/"); ok && vault.ValidPath(name) {
		if s.write {
			return []string{"create", "read", "update"}
		}
		return []string{"read"}
	}
	if name, ok := strings.CutPrefix(strings.TrimSuffix(path, "/")+"/", "secret/metadata/"); ok && s.person() && (name == "" || vault.ValidPath(strings.TrimSuffix(name, "/"))) {
		return []string{"list", "read"}
	}
	for _, change := range []struct {
		prefix  string
		granted bool
		valid   func(string) bool
	}{{"secret/delete/", s.write, vault.ValidPath}, {"secret/undelete/", s.write, vault.ValidPath}, {"transit/encrypt/", s.write, vault.ValidKey}, {"transit/decrypt/", s.person(), vault.ValidKey}} {
		if name, ok := strings.CutPrefix(path, change.prefix); ok && change.granted && change.valid(name) {
			return []string{"update"}
		}
	}
	return []string{"deny"}
}
