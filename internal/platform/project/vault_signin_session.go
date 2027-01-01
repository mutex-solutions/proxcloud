package project

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// VaultNativeSignInFinish exchanges the answer of the issuer for the token of a
// person. The state proves only which sign-in this is. Who may have the token
// is decided here again: the claims pass the strict sign-in rules, and the
// membership and the rights are read now. The session and its audit record are
// saved before the token leaves; any failure revokes it.
func (h *Handler) VaultNativeSignInFinish(ctx context.Context, installation, namespace, state, code, nonce string) (string, vault.NativeSession, error) {
	if h.vaultSignIn == (vault.SignIn{}) {
		return "", vault.NativeSession{}, vault.ErrNotFound
	}
	var issued *stagedVaultCLI
	var session vaultSessionRow
	err := h.withVaultApp(ctx, installation, namespace, vaultNativeOIDC, nil, nil, func(c context.Context, v *vaultProvider, scope vaultBindingRecord, _ *vaultQuota, n vault.Namespace, parent string, a *vaultAudit, epoch string) error {
		if err := v.sessionRoom(c, scope.ID, ""); err != nil {
			return err
		}
		start := time.Now().UTC()
		grant, err := n.FinishSignIn(c, parent, h.vaultSignIn, state, code, nonce)
		if err == vault.ErrUnavailable || err == vault.ErrRateLimited {
			return err
		}
		if err != nil {
			return vault.ErrDenied
		}
		expires := start.Add(time.Duration(grant.TTL()) * time.Second)
		issued = &stagedVaultCLI{scope, n, grant.AppSession, expires, grant.Write}
		a.event.Actor = &audit.AuditActor{Type: audit.ActorUser, ID: grant.Subject}
		p, err := h.svc.GetProjectByID(c, scope.Namespace.ProjectID)
		if err != nil || p == nil {
			return vault.ErrUnavailable
		}
		f, err := h.policy.facts(c, grant.Subject, p)
		if err != nil {
			return vault.ErrUnavailable
		}
		// The role lets in only this client and issuer, with a verified address and the scope.
		session, err = h.newHumanSession(c, &httpx.RequestContext{Sub: grant.Subject, Email: grant.Email, EmailVerified: true, IdP: grant.IdP, SSOScope: true,
			Issuer: h.vaultSignIn.Issuer, Azp: vault.SignInClient, SignInExpiry: expires}, f, scope, epoch, grant.Token(), grant.Accessor(), expires, grant.Write)
		if err != nil {
			return err
		}
		a.event.Actor.DisplayName = h.vaultActorName(c, grant.Subject)
		a.item, a.appSession = session.PublicID, &session
		return nil
	})
	if err != nil {
		if issued != nil {
			issued.discard(ctx, h.vaultProvider)
		}
		return "", vault.NativeSession{}, err
	}
	return issued.grant.Token(), vault.NativeSession{Policy: session.Human.policy(), Expires: session.Expires}, nil
}
