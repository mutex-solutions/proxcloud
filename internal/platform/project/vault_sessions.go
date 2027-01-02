package project

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	vaultAppSession   = "app"
	vaultHumanSession = "human"
	vaultSessionLimit = 100
	vaultPersonLimit  = 5
)

// ID is the token digest, never the bearer or the public revocation handle.
// A blocked row leaves its digest and has no portal expiry: every release then
// refuses the token and none prunes the accessor before cleanup succeeded.
type vaultSessionRow struct {
	ID         string             `json:"id"`
	PublicID   string             `json:"publicId"`
	Kind       string             `json:"kind"`
	Scope      vaultBindingRecord `json:"scope"`
	Accessor   string             `json:"accessor"`
	Expires    time.Time          `json:"expires"`
	Blocked    bool               `json:"blocked,omitempty"`
	TokenEnd   time.Time          `json:"tokenEnd,omitzero"` // expiry of a blocked token
	LoginID    string             `json:"loginId,omitempty"`
	Credential string             `json:"credential,omitempty"`
	Item       string             `json:"item,omitempty"`
	Path       string             `json:"path,omitempty"`
	Grant      vault.AppPolicy    `json:"grant,omitzero"`
	Human      *vaultHuman        `json:"human,omitempty"`
}

// Only the verified claims used by GuardVault, not an HTTP request or token.
// Every human token is read-capable at most, plus write if explicitly issued.
type vaultHuman struct {
	Subject       string             `json:"subject"`
	MembershipID  string             `json:"membershipId"`
	Epoch         string             `json:"epoch"`
	Issuer        string             `json:"issuer"`
	Client        string             `json:"client"`
	IdP           string             `json:"idp"`
	Email         string             `json:"email"`
	EmailVerified bool               `json:"emailVerified"`
	Entra         *httpx.EntraClaims `json:"entra,omitempty"`
	SSOScope      bool               `json:"ssoScope"`
	Write         bool               `json:"write"`
}

// policy is what a client shows as the policy of the token.
func (u *vaultHuman) policy() string {
	if u.Write {
		return "pc-kv-cli-write"
	}
	return "pc-kv-cli-read"
}

// Build the session only from the authenticated interactive request, never
// from client-supplied identity fields. The issuer supplies the shorter of
// the source sign-in and upstream service-token expiries.
func (h *Handler) newHumanSession(ctx context.Context, rc *httpx.RequestContext, f rbac.Facts, scope vaultBindingRecord, epoch, token, accessor string, expires time.Time, write bool) (vaultSessionRow, error) {
	if !vaultCallerAllowed(ctx, rc, vaultToken) || expires.After(rc.SignInExpiry) || token == "" || token == accessor || expires.After(time.Now().Add(time.Hour)) {
		return vaultSessionRow{}, vault.ErrDenied
	}
	s := vaultSessionRow{ID: appDigest(token), PublicID: vaultRandomID(), Kind: vaultHumanSession, Scope: scope, Accessor: accessor, Expires: expires.UTC(),
		Human: &vaultHuman{Subject: rc.Sub, MembershipID: f.MembershipID, Epoch: epoch, Issuer: rc.Issuer, Client: rc.Azp,
			IdP: rc.IdP, Email: rc.Email, EmailVerified: rc.EmailVerified, Entra: rc.Entra, SSOScope: rc.SSOScope, Write: write}}
	action := vaultReveal
	if write {
		action = vaultWrite
	}
	if err := h.authorizeHuman(ctx, s, scope, epoch, action, f); err != nil {
		return vaultSessionRow{}, err
	}
	return s, nil
}

func (h *Handler) authorizeHuman(ctx context.Context, s vaultSessionRow, scope vaultBindingRecord, epoch, action string, f rbac.Facts) error {
	user := s.Human
	if s.Kind != vaultHumanSession || user == nil || s.Blocked || s.Scope != scope || scope.Phase != vaultReady || !scope.Namespace.Valid() ||
		s.LoginID != "" || s.Credential != "" || s.Item != "" || !vaultObjectID.MatchString(s.PublicID) || s.Accessor == "" || !s.Expires.After(time.Now()) ||
		user.Subject == "" || user.Epoch == "" || user.Epoch != epoch || !f.OrgMember || f.MembershipID == "" || f.MembershipID != user.MembershipID ||
		f.Project == nil || f.Project.ID != scope.Namespace.ProjectID || vaultRights(f, vaultReveal) != nil || !rbac.Decide(f, rbac.ProjectCloudResourceAPIAcc).Allowed {
		return vault.ErrDenied
	}
	switch vaultPermission(action) {
	case rbac.VaultRead:
	case rbac.VaultWrite:
		if !user.Write {
			return vault.ErrDenied
		}
	default:
		return vault.ErrDenied
	}
	if vaultRights(f, action) != nil {
		return vault.ErrDenied
	}
	if h.vaultGuard == nil {
		return vault.ErrUnavailable
	}
	return h.vaultGuard(ctx, &httpx.RequestContext{Sub: user.Subject, Email: user.Email, EmailVerified: user.EmailVerified,
		Issuer: user.Issuer, Azp: user.Client, IdP: user.IdP, Entra: user.Entra, SSOScope: user.SSOScope})
}

func (h *Handler) checkHumanSession(ctx context.Context, s vaultSessionRow, scope vaultBindingRecord, epoch, action string) error {
	if s.Human == nil {
		return vault.ErrDenied
	}
	p, err := h.svc.GetProjectByID(ctx, scope.Namespace.ProjectID)
	if err != nil || p == nil || p.OrganizationID != scope.Owner.Organization || !p.IsEnabled() || p.DisabledByOperator || p.Deleting() || appEpoch(p) != epoch {
		return vault.ErrDenied
	}
	f, err := h.policy.facts(ctx, s.Human.Subject, p)
	if err != nil {
		return vault.ErrUnavailable
	}
	return h.authorizeHuman(ctx, s, scope, epoch, action, f)
}

var vaultBlockedExpiry = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

func (v *vaultProvider) blockSession(ctx context.Context, s vaultSessionRow) (vaultSessionRow, error) {
	if s.Blocked {
		return s, nil
	}
	table, digest := v.db.C(vaultSessionTable), s.ID
	s.ID, s.Blocked, s.TokenEnd, s.Expires = "blocked:"+digest, true, s.Expires, vaultBlockedExpiry
	return s, v.db.WithTx(ctx, func(tx context.Context) error {
		if ok, err := table.DeleteByID(tx, digest); err != nil || !ok {
			return vault.ErrUnavailable
		}
		if _, err := table.InsertOne(tx, s); err != nil {
			return vault.ErrUnavailable
		}
		return nil
	})
}

// A blocked token counts until its own expiry, not until the retry succeeded.
func unexpiredSessions(field, id string) pgdoc.M {
	now := pgdoc.M{"$gt": time.Now().UTC()}
	return pgdoc.M{field: id, "expires": now, "$or": []pgdoc.M{{"blocked": pgdoc.M{"$ne": true}}, {"tokenEnd": now}}}
}

// Sign-ins share the project lock: only the count of commitSession, under its
// own lock, is binding. The one before the token is issued saves the attempt.
// Count both kinds, including blocked tokens still awaiting upstream cleanup.
// A person, unlike a workload, has a subject and may hold only a few of them.
func (v *vaultProvider) sessionRoom(ctx context.Context, id, subject string) error {
	table, filter := v.db.C(vaultSessionTable), unexpiredSessions("scope.id", id)
	count, err := table.Count(ctx, filter)
	if err != nil {
		return vault.ErrUnavailable
	}
	if count >= vaultSessionLimit {
		return vault.ErrRateLimited
	}
	if subject == "" {
		return nil
	}
	filter["human.subject"] = subject
	if count, err = table.Count(ctx, filter); err != nil {
		return vault.ErrUnavailable
	}
	if count >= vaultPersonLimit {
		return vault.ErrRateLimited
	}
	return nil
}

func (v *vaultProvider) commitSession(ctx context.Context, s vaultSessionRow, a *vaultAudit) error {
	if s.Blocked || s.Accessor == "" || !vaultObjectID.MatchString(s.PublicID) || time.Until(s.Expires) < time.Second {
		return vault.ErrUnavailable
	}
	table := v.db.C(vaultSessionTable)
	subject := ""
	if s.Human != nil {
		subject = s.Human.Subject
	}
	if table.Ensure(ctx) != nil { // not created on demand inside a transaction
		return vault.ErrUnavailable
	}
	return v.db.WithTx(ctx, func(tx context.Context) error {
		if v.db.LockXact(tx, "vault-sessions:"+s.Scope.ID) != nil {
			return vault.ErrUnavailable
		}
		if _, err := table.DeleteMany(tx, pgdoc.M{"scope.id": s.Scope.ID, "expires": pgdoc.M{"$lte": time.Now().UTC()}}); err != nil {
			return vault.ErrUnavailable
		}
		if err := v.sessionRoom(tx, s.Scope.ID, subject); err != nil {
			return err
		}
		if s.Kind == vaultAppSession && a.event.Action == "VAULT_APP_LOGIN" {
			now := time.Now().UTC()
			ok, err := v.db.C(vaultLoginTable).SetFieldsOne(tx, pgdoc.M{
				"_id": s.LoginID, "state": loginActive, "credential": s.Credential, "item": s.Item, "scope.id": s.Scope.ID, "expires": pgdoc.M{"$gt": now},
			}, pgdoc.M{"lastUsedAt": now}, nil)
			if err != nil || !ok {
				return vault.ErrUnavailable
			}
		}
		if _, err := table.InsertOne(tx, s); err != nil {
			return vault.ErrUnavailable
		}
		return a.record(tx, audit.OutcomeSuccess)
	})
}

type vaultSessionView struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Principal string    `json:"principal"`
	Expires   time.Time `json:"expiresAt"`
	Blocked   bool      `json:"blocked"`
}

func (s vaultSessionRow) view() (vaultSessionView, error) {
	principal := s.LoginID
	switch {
	case s.Kind == vaultHumanSession && s.Human != nil && s.LoginID == "":
		principal = s.Human.Subject
	case s.Kind == vaultAppSession && s.Human == nil && vaultObjectID.MatchString(s.LoginID):
	default:
		return vaultSessionView{}, vault.ErrIdentity
	}
	if principal == "" || !vaultObjectID.MatchString(s.PublicID) {
		return vaultSessionView{}, vault.ErrIdentity
	}
	expires := s.Expires
	if s.Blocked {
		expires = s.TokenEnd
	}
	return vaultSessionView{s.PublicID, s.Kind, principal, expires, s.Blocked}, nil
}

func (v *vaultProvider) cleanupSession(ctx context.Context, n vault.Namespace, parent string, s vaultSessionRow) error {
	if err := n.RevokeAppAccessor(ctx, parent, s.Accessor); err != nil && err != vault.ErrNotFound {
		return vault.ErrUnavailable
	}
	if _, err := v.db.C(vaultSessionTable).DeleteByID(ctx, s.ID); err != nil {
		return vault.ErrUnavailable
	}
	return nil
}

func (v *vaultProvider) manageSessions(ctx context.Context, t vaultTarget, q vaultRequest, a *vaultAudit) (vaultAnswer, error) {
	if v.db == nil || a.event.Actor == nil || a.event.Actor.ID == "" {
		return nil, vault.ErrDenied
	}
	table := v.db.C(vaultSessionTable)
	var answer vaultAnswer
	err := v.admit(ctx, t, q.action, func(c context.Context, in *platformlife.Installation, _ bool) error {
		scope, _, err := v.appScope(c, t, a.event.OrganizationID, in)
		if err != nil {
			return err
		}
		var rows []vaultSessionRow
		if err := table.Find(c, unexpiredSessions("scope.id", scope.ID), &rows, pgdoc.Limit(vaultSessionLimit+1)); err != nil || len(rows) > vaultSessionLimit {
			return vault.ErrUnavailable
		}
		views := make([]vaultSessionView, 0, len(rows))
		var selected *vaultSessionRow
		for i, s := range rows {
			if s.Scope != scope || s.Kind == "" && s.PublicID == "" { // older five-minute app tokens have no handle
				continue
			}
			view, err := s.view()
			if err != nil {
				return err
			}
			views = append(views, view)
			if s.PublicID == q.sessionID {
				if selected != nil {
					return vault.ErrIdentity
				}
				selected = &rows[i]
			}
		}
		if q.action == vaultSessionList {
			answer = func() any { return map[string]any{"sessions": views} }
			return nil
		}
		if selected == nil {
			return vault.ErrNotFound
		}
		// No regional journal entry: a restore rotates the namespace generation.
		// Keep the handle and accessor until cleanup succeeds, even on timeout.
		blocked, err := v.blockSession(c, *selected)
		if err != nil {
			return err
		}
		if err := v.withAppNamespace(c, in, scope, func(n vault.Namespace, parent string) error {
			return v.cleanupSession(c, n, parent, blocked)
		}); err != nil {
			return err
		}
		answer = func() any { return map[string]string{"id": selected.PublicID} }
		return nil
	})
	return answer, err
}
