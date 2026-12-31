package project

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type stagedVaultCLI struct {
	scope   vaultBindingRecord
	ns      vault.Namespace
	grant   vault.AppSession
	expires time.Time
	write   bool
}

func (v *vaultProvider) issueCLI(ctx context.Context, t vaultTarget, q vaultRequest, f rbac.Facts, a *vaultAudit) (vaultAnswer, error) {
	rc := httpx.RC(ctx)
	if v.db == nil || !vaultCallerAllowed(ctx, rc, vaultToken) || a.event.Actor == nil || a.event.Actor.ID != rc.Sub || rc.Sub == "" {
		return nil, vault.ErrDenied
	}
	write := q.write && vaultRights(f, vaultWrite) == nil
	err := v.access.WithVaultAccess(ctx, t.installation, t.service, t.location, t.region, func(c context.Context, in *platformlife.Installation, _ bool) error {
		scope, _, err := v.appScope(c, t, a.event.OrganizationID, in)
		if err == vault.ErrConflict {
			return err
		}
		if err != nil || !v.nativeReady(c, in) {
			return vault.ErrUnavailable
		}
		if err := v.sessionRoom(c, scope.ID, rc.Sub); err != nil {
			return err
		}
		return v.withAppNamespace(c, in, scope, func(n vault.Namespace, parent string) error {
			grant, expires, err := n.IssueCLI(c, parent, write, rc.SignInExpiry)
			if err != nil {
				return vault.ErrUnavailable
			}
			a.cli = &stagedVaultCLI{scope, n, grant, expires, write}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return func() any {
		s := a.cli
		return map[string]any{"token": s.grant.Token(), "namespace": s.scope.Namespace.Path, "expiresAt": s.expires, "write": s.write, "sessionId": a.item}
	}, nil
}

// The installation callback has returned and the original project lock still
// holds. Recheck the actual grant, not just the read permission on POST /token.
func (h *Handler) commitCLI(ctx context.Context, rc *httpx.RequestContext, f rbac.Facts, epoch string, a *vaultAudit) error {
	s := a.cli
	row, err := h.newHumanSession(ctx, rc, f, s.scope, epoch, s.grant.Token(), s.grant.Accessor(), s.expires, s.write)
	if err != nil {
		return err
	}
	a.item = row.PublicID
	err = h.vaultProvider.commitSession(ctx, row, a)
	a.committed = err == nil
	return err
}

func (s *stagedVaultCLI) discard(ctx context.Context, v *vaultProvider) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := v.withRevocation(cleanup, s.scope, func(n vault.Namespace, parent string) error {
		return n.RevokeAppAccessor(cleanup, parent, s.grant.Accessor())
	}); err != nil {
		// The original orphan can still revoke itself if provisioning is down.
		self, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		_ = s.ns.RevokeAppToken(self, s.grant.Token())
	}
}
