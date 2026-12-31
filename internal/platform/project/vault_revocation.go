package project

import (
	"context"
	"log/slog"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// Recovery can only narrow access. Even an interrupted create whose portal
// authorization committed must never resume issuance of a one-time secret.
func (l *vaultLogin) blockGrant(scope vaultBindingRecord, e platformlife.VaultFenceEntry) error {
	if l.Scope != scope || l.ID != e.SubjectID || scope.Namespace.ProjectID != e.ProjectID ||
		e.Action != "create_login" && e.Action != "revoke_login" {
		return vault.ErrIdentity
	}
	switch l.State {
	case loginPending, loginAuthorized, loginActive, loginBlocked:
		l.State = loginBlocked
		return nil
	default:
		return vault.ErrIdentity
	}
}

// The regional lock is already held. A busy project is retried on the next
// pass, never treated as a successful apply by finishFence.
func (v *vaultProvider) blockPendingGrant(ctx context.Context, in *platformlife.Installation, region string, e platformlife.VaultFenceEntry) error {
	if e.Action == "delete_namespace" {
		return v.resumeRemoval(ctx, in, region, e)
	}
	t := vaultTarget{e.ProjectID, in.Status.Providers.Vault, in.ServiceID, region, in.ID}
	blocked := false
	err := v.db.WithTryAdvisoryLock(ctx, "vault:"+t.project+":"+t.service, func(c context.Context) error {
		table := v.db.C(vaultLoginTable)
		var l vaultLogin
		if ok, err := table.Get(c, e.SubjectID, &l); err != nil || !ok {
			return vault.ErrIdentity
		}
		scope, _, err := v.appScope(c, t, l.Scope.Owner.Organization, in)
		if err != nil || l.blockGrant(scope, e) != nil {
			return vault.ErrIdentity
		}
		err = v.saveBlockedLogin(c, l)
		blocked = err == nil
		return err
	})
	if err != nil || !blocked {
		return vault.ErrUnavailable
	}
	return nil
}

// Block the credential's sessions in the same commit. Their accessors must
// survive portal expiry even if we never reach the first upstream call.
func (v *vaultProvider) saveBlockedLogin(ctx context.Context, l vaultLogin) error {
	if l.State != loginBlocked {
		return vault.ErrIdentity
	}
	return v.db.WithTx(ctx, func(tx context.Context) error {
		if ok, err := v.db.C(vaultLoginTable).Replace(tx, l.ID, l); err != nil || !ok {
			return vault.ErrUnavailable
		}
		// A missing table is not created on demand inside a transaction.
		table := v.db.C(vaultSessionTable)
		var sessions []vaultSessionRow
		if table.Ensure(tx) != nil || table.Find(tx, pgdoc.M{
			"scope.id": l.Scope.ID, "scope.namespace.id": l.Scope.Namespace.ID, "scope.namespace.path": l.Scope.Namespace.Path,
			"loginId": l.ID, "credential": l.Credential, "item": l.Item, "human": nil, "blocked": pgdoc.M{"$ne": true},
		}, &sessions) != nil {
			return vault.ErrUnavailable
		}
		for _, s := range sessions {
			if _, err := v.blockSession(tx, s); err != nil {
				return err
			}
		}
		return nil
	})
}

// RetryVaultRevocations runs independently of the slower snapshot job. Give
// sessions the first part of the minute without starving login cleanup.
func (h *Handler) RetryVaultRevocations(ctx context.Context) {
	v := h.vaultProvider
	if v == nil {
		return
	}
	order := pgdoc.Sort(pgdoc.SortKey{Field: "cleanupCheck", Kind: pgdoc.KNum, NullsFirst: true}, pgdoc.Asc("_id"))
	sessionCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	sessions := v.db.C(vaultSessionTable)
	var tokens []vaultSessionRow
	if err := sessions.Find(sessionCtx, pgdoc.M{"blocked": true}, &tokens, order, pgdoc.Limit(vaultSessionLimit)); err != nil {
		slog.Warn("vault: blocked session scan failed")
	}
	for _, s := range tokens {
		if sessionCtx.Err() != nil {
			break
		}
		v.retryRevocation(sessionCtx, sessions, pgdoc.M{"_id": s.ID, "blocked": true}, s.Scope, func(c context.Context) error {
			var current vaultSessionRow
			if ok, err := sessions.Get(c, s.ID, &current); err != nil || !ok || current.Scope != s.Scope || current.PublicID != s.PublicID || current.Accessor != s.Accessor || !current.Blocked {
				return vault.ErrConflict
			}
			// An app token was issued before its portal expiry, even when that
			// expiry was clipped to the login's. One full hard TTL beyond it
			// proves upstream expiry. Never infer this from a human sign-in.
			if current.Kind == vaultAppSession && current.Human == nil && !current.TokenEnd.IsZero() && time.Since(current.TokenEnd) >= vault.AppTokenMaxSeconds*time.Second {
				_, err := sessions.DeleteByID(c, current.ID)
				return err
			}
			return v.withRevocation(c, current.Scope, func(n vault.Namespace, parent string) error {
				return v.cleanupSession(c, n, parent, current)
			})
		})
	}
	logins := v.db.C(vaultLoginTable)
	var grants []vaultLogin
	// An authorized login under a free project lock is an interrupted issuance:
	// the issuing request holds that lock until it saved the handles.
	due := pgdoc.M{"$or": []pgdoc.M{
		{"state": pgdoc.M{"$in": []string{loginBlocked, loginAuthorized}}},
		{"state": loginActive, "replacedBy": pgdoc.M{"$exists": true}, "expires": pgdoc.M{"$lte": time.Now().UTC()}},
	}}
	if err := logins.Find(ctx, due, &grants, order, pgdoc.Limit(32)); err != nil {
		slog.Warn("vault: blocked login scan failed")
	}
	for _, l := range grants {
		if ctx.Err() != nil {
			return
		}
		v.retryRevocation(ctx, logins, pgdoc.M{"_id": l.ID, "state": l.State}, l.Scope, func(c context.Context) error {
			return v.cleanupBlockedLogin(c, l)
		})
	}
}

func (v *vaultProvider) retryRevocation(ctx context.Context, table *pgdoc.Store, filter pgdoc.M, scope vaultBindingRecord, use func(context.Context) error) {
	// Rotate even busy projects and unreachable sites to the back of the
	// queue, but never advance past rows the job timed out before trying.
	ok, err := table.SetFieldsOne(ctx, filter, pgdoc.M{"cleanupCheck": time.Now().UnixMicro()}, nil)
	if err == nil && ok {
		// Wait: reads of a busy project overlap, so a try would always lose.
		err = v.db.WithAdvisoryLockWait(ctx, "vault:"+scope.ID, false, vaultProjectWait, use)
	}
	if err != nil && err != vault.ErrConflict {
		slog.Warn("vault: revocation cleanup remains pending")
	}
}

// Both the issuing request and maintenance hold the project lock here.
func (v *vaultProvider) cleanupBlockedLogin(ctx context.Context, l vaultLogin) error {
	var current vaultLogin
	if ok, err := v.db.C(vaultLoginTable).Get(ctx, l.ID, &current); err != nil || !ok || current != l {
		return vault.ErrConflict
	}
	switch current.State {
	case loginBlocked:
	case loginActive:
		if !vaultObjectID.MatchString(current.ReplacedBy) || current.Expires.After(time.Now()) {
			return vault.ErrConflict
		}
		fallthrough
	case loginAuthorized:
		current.State = loginBlocked
		if err := v.saveBlockedLogin(ctx, current); err != nil {
			return err
		}
	default:
		return vault.ErrConflict
	}
	return v.withRevocation(ctx, l.Scope, func(n vault.Namespace, parent string) error {
		return v.cleanupApp(ctx, n, parent, current)
	})
}

func (v *vaultProvider) withRevocation(ctx context.Context, saved vaultBindingRecord, use func(vault.Namespace, string) error) error {
	o := saved.Owner
	t := vaultTarget{saved.Namespace.ProjectID, saved.Namespace.ServiceID, o.Location, o.Region, o.Installation}
	return v.access.WithVaultAccess(ctx, t.installation, t.service, t.location, t.region, func(c context.Context, in *platformlife.Installation, _ bool) error {
		scope, _, err := v.appScope(c, t, o.Organization, in)
		if err == vault.ErrConflict {
			return err // closed for a review: its end is what the cleanup waits for
		}
		if err != nil || scope != saved {
			return vault.ErrIdentity
		}
		return v.withAppNamespace(c, in, scope, use)
	})
}
