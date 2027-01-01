package platformlife

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type vaultCredentialBlob struct {
	KeyID      string `json:"keyId"`
	Ciphertext string `json:"ciphertext"`
}
type vaultTLSIdentity struct{ CA, Cert, Key []byte }
type vaultAppRole = vault.AppRole

func (vaultTLSIdentity) String() string     { return "[private Vault TLS identity]" }
func (v vaultTLSIdentity) GoString() string { return v.String() }

const (
	vaultTLSPurpose    = "vault-private-tls-v1"
	vaultLoginPurpose  = "vault-provisioner-approle-v1"
	vaultMaxCredential = 128 << 10
)

// Authenticated fields come ONLY from the persisted installation, never a
// provider document. Changing the endpoint, cluster, seal or workload disk
// invalidates the ciphertext. TLS-only callers never open AppRole credentials.
func (in *Installation) vaultCredentialAAD(purpose string) ([]byte, error) {
	if purpose == vaultBootstrapPurpose {
		return in.vaultBootstrapAAD()
	}
	if in == nil || in.completeVault() == nil || (purpose != vaultTLSPurpose && purpose != vaultLoginPurpose) {
		return nil, vault.ErrIdentity
	}
	// Fixed v1 wire order. Later additions to VaultWorkload must not make an
	// unchanged installation's existing blob unreadable after a binary upgrade.
	// Three voters add the disks of the other two.
	w := in.Status.Vault.Workload
	aad := []any{purpose, in.ID, in.ServiceID, in.Status.Vault.SealID,
		w.Host, w.Address, w.SizeGiB, w.ClusterID, w.NamespaceUID, w.ClaimUID,
		w.VolumeUID, w.VolumeHandle, w.SealSecretUID, w.ServerCASum, w.ClientCertSum}
	if in.Spec.Vault.threeVoters() {
		aad = append(aad, w.Peers)
	}
	return json.Marshal(aad)
}
func (in *Installation) sealVaultCredential(keys *textcrypt.BlobKeys, purpose string, material any) (vaultCredentialBlob, error) {
	aad, err := in.vaultCredentialAAD(purpose)
	if err != nil {
		return vaultCredentialBlob{}, err
	}
	raw, err := json.Marshal(material)
	defer clear(raw)
	if err != nil || len(raw) > vaultMaxCredential {
		return vaultCredentialBlob{}, vault.ErrInvalid
	}
	id, blob, err := keys.Seal(raw, aad)
	if err != nil {
		return vaultCredentialBlob{}, vault.ErrUnavailable
	}
	return vaultCredentialBlob{KeyID: id, Ciphertext: base64.StdEncoding.EncodeToString(blob)}, nil
}
func (in *Installation) openVaultCredential(keys *textcrypt.BlobKeys, purpose string, b vaultCredentialBlob, out any) error {
	aad, err := in.vaultCredentialAAD(purpose)
	if err != nil {
		return err
	}
	if b.KeyID == "" || b.Ciphertext == "" || len(b.Ciphertext) > base64.StdEncoding.EncodedLen(vaultMaxCredential+64) {
		return vault.ErrUnavailable
	}
	sealed, err := base64.StdEncoding.Strict().DecodeString(b.Ciphertext)
	if err != nil {
		return vault.ErrUnavailable
	}
	data, err := keys.Open(b.KeyID, sealed, aad)
	defer clear(data)
	if err != nil || len(data) > vaultMaxCredential || json.Unmarshal(data, out) != nil {
		return vault.ErrUnavailable
	}
	return nil
}

func (m vaultTLSIdentity) matches(w VaultWorkload, now time.Time) bool {
	sum := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
	if sum(m.CA) != w.ServerCASum || sum(m.Cert) != w.ClientCertSum || !x509.NewCertPool().AppendCertsFromPEM(m.CA) {
		return false
	}
	pair, err := tls.X509KeyPair(m.Cert, m.Key)
	if err != nil || len(pair.Certificate) == 0 {
		return false
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	return err == nil && !leaf.IsCA && !now.Before(leaf.NotBefore) && now.Before(leaf.NotAfter) && slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth)
}

// SaveVaultProvisioner is an internal lifecycle enrollment, not a route. The
// caller supplies the independently verified installation recipe under audit.
// Only a previously witnessed workload can enroll, once: a partial record is
// not a reason to replace either identity. No snapshot/custody authority here.
// A caller that holds platform-run passes the context of its lock session.
func (s *Store) SaveVaultProvisioner(ctx context.Context, id string, ca, cert, key []byte, roleID, secretID string) error {
	if s == nil || s.DB == nil || s.Keys == nil || s.enc == nil || !s.enc.HasKey() || !vaultInstallationID.MatchString(id) {
		return vault.ErrUnavailable
	}
	return s.DB.WithTx(ctx, func(tc context.Context) error {
		if err := s.DB.LockXact(tc, "platform-run:"+id); err != nil || s.DB.LockXact(tc, "vault-site:"+id) != nil {
			return vault.ErrUnavailable
		}
		in, err := s.Get(tc, id)
		if err != nil || in == nil || in.ID != id {
			return vault.ErrUnavailable
		}
		// Keep the stored document opaque: do not decrypt/re-encrypt unrelated
		// legacy service keys when adding the two already encrypted fields.
		var sec Secrets
		found, err := s.secrets().GetForUpdate(tc, id, &sec)
		if err != nil || !found {
			return vault.ErrUnavailable
		}
		if err := in.enrollVaultProvisioner(s.Keys, &sec, vaultTLSIdentity{ca, cert, key}, vaultAppRole{RoleID: roleID, SecretID: secretID}); err != nil {
			return err
		}
		ok, err := s.secrets().SetByID(tc, id, pgdoc.M{
			"vault.runtimeTls": sec.Vault.RuntimeTLS, "vault.provisioner": sec.Vault.Provisioner,
			"updatedAt": time.Now().UTC(),
		}, nil)
		if err != nil || !ok {
			return vault.ErrUnavailable
		}
		return nil
	})
}
func (in *Installation) enrollVaultProvisioner(keys *textcrypt.BlobKeys, sec *Secrets, m vaultTLSIdentity, role vaultAppRole) error {
	if in == nil || in.recordedVault() == nil || sec == nil || sec.ID != in.ID || sec.Vault == nil || sec.Vault.Generation != in.Status.Vault.SealID || sec.Vault.RuntimeTLS != (vaultCredentialBlob{}) || sec.Vault.Provisioner != (vaultCredentialBlob{}) {
		return vault.ErrIdentity
	}
	if len(m.CA) > 32<<10 || len(m.Cert) > 32<<10 || len(m.Key) > 16<<10 || !m.matches(in.Status.Vault.Workload, time.Now()) || !vaultClusterID.MatchString(role.RoleID) || !vaultClusterID.MatchString(role.SecretID) || role.RoleID == role.SecretID {
		return vault.ErrInvalid
	}
	if err := sec.Vault.withKey(keys, in.ID, in.Status.Vault.SealID, func([]byte) error { return nil }); err != nil {
		return vault.ErrUnavailable
	}
	t, err := in.sealVaultCredential(keys, vaultTLSPurpose, m)
	if err != nil {
		return err
	}
	a, err := in.sealVaultCredential(keys, vaultLoginPurpose, role)
	if err != nil {
		return err
	}
	sec.Vault.RuntimeTLS, sec.Vault.Provisioner = t, a
	return nil
}

// vaultProvisionerStored says whether exactly these identities are enrolled.
// Any other stored one is an error, never a reason to enroll again.
func (in *Installation) vaultProvisionerStored(keys *textcrypt.BlobKeys, sec *Secrets, m vaultTLSIdentity, role vaultAppRole) (bool, error) {
	if sec.Vault.RuntimeTLS == (vaultCredentialBlob{}) && sec.Vault.Provisioner == (vaultCredentialBlob{}) {
		return false, nil
	}
	var identity vaultTLSIdentity
	defer func() { clear(identity.Key) }()
	var login vaultAppRole
	if in.openVaultCredential(keys, vaultTLSPurpose, sec.Vault.RuntimeTLS, &identity) != nil || in.openVaultCredential(keys, vaultLoginPurpose, sec.Vault.Provisioner, &login) != nil ||
		!reflect.DeepEqual(identity, m) || login != role {
		return false, ErrVaultPreserved
	}
	return true, nil
}

// VaultPrivateRuntime opens only the private mTLS material, checks its
// fingerprints and live disk, mount, version and cluster identity. It neither
// opens the provisioner AppRole nor authenticates to Bao.
func (in *Installation) VaultPrivateRuntime(ctx context.Context, wl *kamajik8s.Client, sec *Secrets, keys *textcrypt.BlobKeys) (*vault.Client, error) {
	if in == nil || in.recordedVault() == nil || wl == nil || sec == nil || sec.ID != in.ID || sec.Vault == nil {
		return nil, vault.ErrUnavailable
	}
	var m vaultTLSIdentity
	defer func() { clear(m.Key) }()
	if err := in.openVaultCredential(keys, vaultTLSPurpose, sec.Vault.RuntimeTLS, &m); err != nil || !m.matches(in.Status.Vault.Workload, time.Now()) {
		return nil, vault.ErrUnavailable
	}
	c, err := in.VaultMaintenanceClient(ctx, wl, sec, keys, m.CA, m.Cert, m.Key)
	if err != nil {
		return nil, vault.ErrUnavailable
	}
	return c, nil
}

// WithVaultProvisioner is the post-audit identity step, NOT a site readiness
// gate. Ignore external service connection material. Use only current stored
// installation/seed identity. Never expose the client or token to an API user.
func (s *Store) WithVaultProvisioner(ctx context.Context, expected *Installation, use func(*vault.Client, string) error) error {
	if s == nil || s.DB == nil || s.enc == nil || s.Keys == nil || expected == nil || expected.recordedVault() == nil || use == nil {
		return vault.ErrUnavailable
	}
	in, err := s.Get(ctx, expected.ID)
	if err != nil || in == nil || in.ID != expected.ID || in.Rev != expected.Rev || in.ServiceID != expected.ServiceID || in.recordedVault() == nil || !reflect.DeepEqual(in.Status.Vault, expected.Status.Vault) {
		logVaultGate(expected.ID, "provisioner", "the installation changed during the request")
		return vault.ErrIdentity
	}
	sec, err := s.Secrets(ctx, in.ID)
	if err != nil || sec == nil || sec.ID != in.ID || sec.Vault == nil || sec.Vault.Provisioner == (vaultCredentialBlob{}) {
		logVaultGate(in.ID, "provisioner", "the stored login of the portal could not be read")
		return vault.ErrUnavailable
	}
	var c *vault.Client
	if p := vaultProofOf(ctx, in); p != nil && p.client != nil {
		c = p.client
	} else {
		_, wl := RollClients(ctx, in, sec)
		if wl == nil {
			logVaultGate(in.ID, "provisioner", "the platform cluster could not be reached through the seed")
			return vault.ErrUnavailable
		}
		if c, err = in.VaultPrivateRuntime(ctx, wl, sec, s.Keys); err != nil {
			logVaultGate(in.ID, "provisioner", "the recorded disk, the identity of the portal or the active voter could not be verified")
			return err
		}
		defer c.CloseIdleConnections()
	}
	var role vaultAppRole
	if err := in.openVaultCredential(s.Keys, vaultLoginPurpose, sec.Vault.Provisioner, &role); err != nil {
		logVaultGate(in.ID, "provisioner", "the stored login of the portal could not be opened")
		return err
	}
	used := false
	err = c.WithProvisioner(ctx, role.RoleID, role.SecretID, func(token string) error { used = true; return use(c, token) })
	if err != nil && !used {
		logVaultGate(in.ID, "provisioner_login", err)
	}
	return err
}
