package project

import (
	"context"
	"slices"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

// SetVaultSignIn switches on the sign-in with OpenBao's own command line and
// console. The zero value leaves it off.
func (h *Handler) SetVaultSignIn(s vault.SignIn) { h.vaultSignIn = s }

// VaultNativeSignIn answers the address where a person signs in at the issuer.
// Nobody else can start a sign-in, so this is the moment to bring the role up to
// date: the subjects come from the rights that hold now, under the project lock.
// Membership that cannot be read refuses the sign-in, and nobody with the right
// removes the role. It gives out no token and no session.
func (h *Handler) VaultNativeSignIn(ctx context.Context, installation, namespace, role, redirect, nonce string) (string, error) {
	if h.vaultSignIn == (vault.SignIn{}) {
		return "", vault.ErrNotFound
	}
	if role == "" {
		role = vault.SignInReader
	}
	if role != vault.SignInReader && role != vault.SignInWriter {
		return "", vault.ErrDenied
	}
	var out string
	err := h.withVaultApp(ctx, installation, namespace, "VAULT_NATIVE_SIGN_IN", nil, func(c context.Context, _ *vaultProvider, row vaultBindingRecord, _ *vaultQuota, n vault.Namespace, parent string, _ *vaultAudit, epoch string) error {
		subjects, err := h.signInSubjects(c, row, epoch, role == vault.SignInWriter)
		if err != nil {
			return err
		}
		if err := n.PrepareSignIn(c, parent, h.vaultSignIn, role, subjects); err != nil {
			return err
		}
		out, err = n.SignInURL(c, h.vaultSignIn, role, redirect, nonce)
		return err
	})
	if err != nil {
		return "", err
	}
	return out, nil
}

// signInSubjects are the people who may have a CLI token of this kind now.
// ponytail: two reads for each member of the organization; read the custom
// roles once if a sign-in of a large organization is slow.
func (h *Handler) signInSubjects(ctx context.Context, row vaultBindingRecord, epoch string, write bool) ([]string, error) {
	p, err := h.svc.GetProjectByID(ctx, row.Namespace.ProjectID)
	if err != nil || p == nil || p.OrganizationID == "" || p.OrganizationID != row.Owner.Organization || appEpoch(p) != epoch {
		return nil, vault.ErrDenied
	}
	members, err := h.svc.orgRepo.Members(ctx, p.OrganizationID)
	if err != nil {
		return nil, vault.ErrUnavailable
	}
	var out []string
	for _, m := range members {
		if m.Sub == "" {
			continue
		}
		f, err := h.policy.facts(ctx, m.Sub, p)
		if err != nil {
			return nil, vault.ErrUnavailable
		}
		if f.OrgMember && vaultRights(f, vaultToken) == nil && (!write || vaultRights(f, vaultWrite) == nil) {
			out = append(out, m.Sub)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
