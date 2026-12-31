package platformlife

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/url"
	"time"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const (
	vaultBootstrapPurpose = "vault-bootstrap-v1"
	// The authorities outlive the leaves: issueLeaves signs new ones with them.
	vaultCAYears   = 10
	vaultLeafYears = 2
)

// vaultKeyPair is a PEM certificate and its PKCS#8 key.
type vaultKeyPair struct{ Cert, Key []byte }

func (vaultKeyPair) String() string     { return "[private Vault key pair]" }
func (v vaultKeyPair) GoString() string { return v.String() }

// vaultBootstrap is everything a new installation needs before its first voter
// runs. It is made once for one onboarding operation and kept sealed, so a
// retry installs the same identities. The two authorities stay for the life of
// the installation, and so does the recovery login: every snapshot holds it.
// dropVaultBootstrap removes the rest when it has been used.
type vaultBootstrap struct {
	// The server authority signs the voters and the private edge. The client
	// authority signs only the portal: neither may stand in for the other.
	ServerCA, ClientCA   vaultKeyPair
	Server, Edge, Client vaultKeyPair
	Peers                [vaultHAVoters - 1]vaultKeyPair `json:",omitzero"` // the second and third voter
	Roles                vault.BootstrapRoles
	Writer, Reader       S3Key
	// Rotated holds the service logins that recovery case RecoveryCase gives
	// the restored voter, Restore the login of its empty target. See
	// prepareRecoveryLogins.
	RecoveryCase string               `json:",omitempty"`
	Rotated      vault.BootstrapRoles `json:",omitzero"`
	Restore      vaultAppRole         `json:",omitzero"`
	// Replaces is set while a renewal is open: the end of the certificates that
	// Server, Edge and Peers replace. See VaultJobs.RenewCertificates.
	Replaces time.Time `json:",omitzero"`
}

func (vaultBootstrap) String() string     { return "[private Vault bootstrap]" }
func (v vaultBootstrap) GoString() string { return v.String() }

func (in *Installation) vaultBootstrapAAD() ([]byte, error) {
	if in == nil || in.Status.Vault == nil || !vaultInstallationID.MatchString(in.ID) || !vaultSealID.MatchString(in.Status.Vault.SealID) || !vaultClusterID.MatchString(in.Status.Vault.Onboarding.Operation) {
		return nil, vault.ErrIdentity
	}
	return json.Marshal([]string{vaultBootstrapPurpose, in.ID, in.Status.Vault.SealID, in.Status.Vault.Onboarding.Operation})
}

// prepareVaultBootstrap returns the stored set of this onboarding operation, or
// makes it. The caller holds the platform-run lock and saves sec before any of
// it leaves the portal. A set that does not open, or an installation that has
// a workload or a login already, is never a reason to make new identities.
func (in *Installation) prepareVaultBootstrap(keys *textcrypt.BlobKeys, sec *Secrets, now time.Time) (vaultBootstrap, error) {
	var m vaultBootstrap
	if err := in.checkVaultBootstrap(keys, sec); err != nil {
		return m, err
	}
	if sec.Vault.Bootstrap != (vaultCredentialBlob{}) {
		err := in.openVaultCredential(keys, vaultBootstrapPurpose, sec.Vault.Bootstrap, &m)
		return m, err
	}
	if !in.Spec.Vault.enabled() || in.Status.Vault.Workload != (VaultWorkload{}) || sec.Vault.RuntimeTLS != (vaultCredentialBlob{}) || sec.Vault.Provisioner != (vaultCredentialBlob{}) {
		return m, ErrVaultPreserved
	}
	for _, r := range []*vaultAppRole{&m.Roles.Provisioner, &m.Roles.Evidence, &m.Roles.Snapshot, &m.Roles.BreakGlass, &m.Roles.Recovery} {
		*r = vaultAppRole{RoleID: uuid.NewString(), SecretID: uuid.NewString()}
	}
	for _, k := range []struct {
		to   *S3Key
		name string
	}{{&m.Writer, "pc-vault-write-"}, {&m.Reader, "pc-vault-read-"}} {
		key, err := newS3Key("")
		if err != nil {
			return vaultBootstrap{}, err
		}
		*k.to = S3Key{AccessKey: k.name + in.ID, SecretKey: key.SecretKey}
	}
	var err error
	if m.ServerCA, err = vaultCertificate("server CA "+in.ID, "", nil, now); err != nil {
		return vaultBootstrap{}, err
	}
	if m.ClientCA, err = vaultCertificate("client CA "+in.ID, "", nil, now); err != nil {
		return vaultBootstrap{}, err
	}
	if err := m.issueLeaves(in, now); err != nil {
		return vaultBootstrap{}, err
	}
	blob, err := in.sealVaultCredential(keys, vaultBootstrapPurpose, m)
	if err != nil {
		return vaultBootstrap{}, err
	}
	sec.Vault.Bootstrap = blob
	return m, nil
}

func (in *Installation) checkVaultBootstrap(keys *textcrypt.BlobKeys, sec *Secrets) error {
	if _, err := in.vaultBootstrapAAD(); err != nil || sec == nil || sec.ID != in.ID {
		return ErrVaultPreserved
	}
	return sec.Vault.withKey(keys, in.ID, in.Status.Vault.SealID, func([]byte) error { return nil })
}

// dropVaultBootstrap removes the one-use material after the logins are
// enrolled. The break-glass login stays until the operator has confirmed the
// recovery kit. Safe to repeat.
func (in *Installation) dropVaultBootstrap(keys *textcrypt.BlobKeys, sec *Secrets, confirmed bool) error {
	if err := in.checkVaultBootstrap(keys, sec); err != nil {
		return err
	}
	if sec.Vault.RuntimeTLS == (vaultCredentialBlob{}) || sec.Vault.Provisioner == (vaultCredentialBlob{}) {
		return ErrVaultPreserved
	}
	var m vaultBootstrap
	if err := in.openVaultCredential(keys, vaultBootstrapPurpose, sec.Vault.Bootstrap, &m); err != nil {
		return err
	}
	kept := vaultBootstrap{ServerCA: m.ServerCA, ClientCA: m.ClientCA, RecoveryCase: m.RecoveryCase, Rotated: m.Rotated, Restore: m.Restore}
	kept.Roles.Recovery = m.Roles.Recovery
	if !m.Replaces.IsZero() { // the voters may not have them yet
		kept.Server, kept.Edge, kept.Peers, kept.Replaces = m.Server, m.Edge, m.Peers, m.Replaces
	}
	if !confirmed {
		kept.Roles.BreakGlass = m.Roles.BreakGlass
	}
	blob, err := in.sealVaultCredential(keys, vaultBootstrapPurpose, kept)
	if err != nil {
		return err
	}
	sec.Vault.Bootstrap = blob
	return nil
}

// issueLeaves signs the voter, edge and portal certificates with the kept
// authorities. A renewal calls it again: the trust files stay as they are.
// renewVaultLeaves also records the new client certificate and seals the logins
// again.
func (m *vaultBootstrap) issueLeaves(in *Installation, now time.Time) error {
	type leaf struct {
		to         *vaultKeyPair
		name, host string
		ca         *vaultKeyPair
	}
	names := in.vaultNames()
	leaves := []leaf{
		{&m.Server, "voter " + in.ID, names.host(0), &m.ServerCA},
		{&m.Edge, "private edge " + in.ID, in.Spec.Vault.Host, &m.ServerCA},
		{&m.Client, "portal " + in.ID, "", &m.ClientCA},
	}
	for i := 1; i < in.Spec.Vault.voters(); i++ {
		leaves = append(leaves, leaf{&m.Peers[i-1], "voter " + in.ID, names.host(i), &m.ServerCA})
	}
	for _, l := range leaves {
		pair, err := vaultCertificate(l.name, l.host, l.ca, now)
		if err != nil {
			return err
		}
		*l.to = pair
	}
	return nil
}

// vaultCertificate makes an ECDSA P-256 pair: an authority without ca, else a
// server certificate for host, or a client certificate without a host.
func vaultCertificate(name, host string, ca *vaultKeyPair, now time.Time, clientURI ...*url.URL) (vaultKeyPair, error) {
	fail := func() (vaultKeyPair, error) { return vaultKeyPair{}, vault.ErrInvalid }
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fail()
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return fail()
	}
	c := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "ProxCloud Vault " + name},
		NotBefore: now.Add(-time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true,
	}
	parent, signer := c, any(key)
	switch {
	case ca == nil:
		c.IsCA, c.MaxPathLenZero = true, true
		c.KeyUsage, c.NotAfter = x509.KeyUsageCertSign, now.AddDate(vaultCAYears, 0, 0)
	default:
		pair, err := tls.X509KeyPair(ca.Cert, ca.Key)
		if err != nil {
			return fail()
		}
		parent, signer = pair.Leaf, pair.PrivateKey
		c.NotAfter = now.AddDate(vaultLeafYears, 0, 0)
		if c.NotAfter.After(parent.NotAfter) {
			c.NotAfter = parent.NotAfter
		}
		c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		if host != "" {
			c.DNSNames, c.ExtKeyUsage = []string{host}, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		} else {
			c.URIs = clientURI
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, c, parent, &key.PublicKey, signer)
	if err != nil {
		return fail()
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return fail()
	}
	return vaultKeyPair{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})}, nil
}
