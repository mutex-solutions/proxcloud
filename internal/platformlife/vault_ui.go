package platformlife

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

// VaultEdgeUI is VaultEdgeIdentity for the browser console of OpenBao: a site
// that does not serve it has no such page.
func (s *Store) VaultEdgeUI(ctx context.Context, id, pin string) error {
	in, err := s.vaultEdge(ctx, id, pin)
	if err == nil && !in.Status.Vault.Native.UI {
		return vault.ErrNotFound
	}
	return err
}

// VaultUIAsset reads one static file of the console through the private edge,
// with the portal's client certificate and without a token.
// ponytail: a TLS connection per file, keep the client if a page load is slow.
func (s *Store) VaultUIAsset(ctx context.Context, id, path string) (vault.Asset, error) {
	in, err := s.vaultInstallation(ctx, id, true)
	if err != nil || in == nil || in.recordedVault() == nil || !in.Status.Vault.Native.UI {
		return vault.Asset{}, vault.ErrUnavailable
	}
	sec, err := s.Secrets(ctx, id)
	if err != nil || sec == nil || sec.ID != id || sec.Vault == nil {
		return vault.Asset{}, vault.ErrUnavailable
	}
	var m vaultTLSIdentity
	defer func() { clear(m.Key) }()
	if in.openVaultCredential(s.Keys, vaultTLSPurpose, sec.Vault.RuntimeTLS, &m) != nil || !m.matches(in.Status.Vault.Workload, time.Now()) {
		return vault.Asset{}, vault.ErrUnavailable
	}
	c, err := in.recordedVault().PrivateClient(m.CA, m.Cert, m.Key)
	if err != nil {
		return vault.Asset{}, vault.ErrUnavailable
	}
	defer c.CloseIdleConnections()
	return c.Asset(ctx, path)
}

// VaultUIReady tells whether a customer can open the console now. A voter
// serves it only after its restart, so the page itself is the proof. Sign-in
// must still be on.
func (s *Store) VaultUIReady(ctx context.Context, in *Installation) bool {
	if s == nil || s.VaultSignIn == "" || in == nil || in.Status.Vault == nil || !in.Status.Vault.Native.UI {
		return false
	}
	_, err := s.VaultUIAsset(ctx, in.ID, vault.UIRoot)
	return err == nil
}
