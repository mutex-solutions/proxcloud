package platformlife

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

func loginFixture(t *testing.T, in *Installation) (vaultTLSIdentity, vaultAppRole) {
	t.Helper()
	issuer := newTestIssuer(t)
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, leaf, issuer.cert, &priv.PublicKey, issuer.key)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	enc := func(typ string, b []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b}) }
	m := vaultTLSIdentity{enc("CERTIFICATE", issuer.cert.Raw), enc("CERTIFICATE", der), enc("PRIVATE KEY", key)}
	sum := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
	in.Status.Vault.Workload.ServerCASum = sum(m.CA)
	in.Status.Vault.Workload.ClientCertSum = sum(m.Cert)
	return m, vaultAppRole{RoleID: "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa", SecretID: "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb"}
}

func TestVaultProvisionerEnrollment(t *testing.T) {
	in, sec, keys, _ := vaultWorkloadFixture(t)
	m, role := loginFixture(t, in)
	old := *sec.Vault
	before := vaultCheckpoint(in, sec)
	if err := in.enrollVaultProvisioner(keys, sec, m, role); err != nil {
		t.Fatal(err)
	}
	if old.Generation != sec.Vault.Generation || old.Sealed != sec.Vault.Sealed || old.KeyID != sec.Vault.KeyID {
		t.Fatal("replaced static seal")
	}
	if err := before.check(keys, &Run{Kind: RunApply, InstallationID: in.ID}, in, sec); err != ErrVaultPreserved {
		t.Fatal("generic checkpoint could set login")
	}
	if err := in.enrollVaultProvisioner(keys, sec, m, role); err == nil {
		t.Fatal("credential overwrite accepted")
	}
	var dec vaultAppRole
	if err := in.openVaultCredential(keys, vaultLoginPurpose, sec.Vault.Provisioner, &dec); err != nil || dec != role {
		t.Fatal("wrong AppRole round trip")
	}
	var tls vaultTLSIdentity
	if err := in.openVaultCredential(keys, vaultTLSPurpose, sec.Vault.RuntimeTLS, &tls); err != nil || !bytes.Equal(tls.Key, m.Key) {
		t.Fatal("wrong TLS round trip")
	}
	for _, rec := range []any{in, sec} {
		b, err := json.Marshal(rec)
		if err != nil || bytes.Contains(b, []byte(role.SecretID)) || bytes.Contains(b, []byte(role.RoleID)) || bytes.Contains(b, []byte("PRIVATE KEY")) {
			t.Fatal("unsealed login data in storage or status")
		}
	}
	if fmt.Sprintf("%#v", role) != role.String() || fmt.Sprintf("%#v", m) != m.String() {
		t.Fatal("credentials not redacted")
	}
	if in.openVaultCredential(keys, vaultTLSPurpose, sec.Vault.Provisioner, &tls) == nil || in.openVaultCredential(nil, vaultLoginPurpose, sec.Vault.Provisioner, &dec) == nil {
		t.Fatal("credential purpose or key not checked")
	}
	in.Status.Vault.Workload.ClaimUID = "10000000-0000-4000-a000-00000000abcd"
	if in.openVaultCredential(keys, vaultLoginPurpose, sec.Vault.Provisioner, &dec) == nil {
		t.Fatal("copied login accepted on replacement disk")
	}
}

func TestVaultProvisionerRejectsPartialOrMismatchingIdentity(t *testing.T) {
	for _, which := range []string{"partial", "missing seal", "wrong generation", "invalid SecretID", "reused RoleID", "unsealed keys", "wrong CA", "wrong cert", "wrong key", "missing work record"} {
		t.Run(which, func(t *testing.T) {
			in, sec, keys, _ := vaultWorkloadFixture(t)
			m, role := loginFixture(t, in)
			switch which {
			case "partial":
				sec.Vault.Provisioner.KeyID = "old"
			case "missing seal":
				sec.Vault.Sealed = ""
			case "wrong generation":
				sec.Vault.Generation = "other"
			case "invalid SecretID":
				role.SecretID = ""
			case "reused RoleID":
				role.SecretID = role.RoleID
			case "unsealed keys":
				keys = nil
			case "wrong CA":
				m.CA = nil
			case "wrong cert":
				m.Cert = m.CA
			case "wrong key":
				m.Key = []byte("fake")
			case "missing work record":
				in.Status.Vault.Workload = VaultWorkload{}
			}
			saved := *sec.Vault
			if in.enrollVaultProvisioner(keys, sec, m, role) == nil || saved != *sec.Vault {
				t.Fatal("failed enrollment changed protected record")
			}
		})
	}
	var s *Store
	if err := s.WithVaultProvisioner(t.Context(), nil, func(*vault.Client, string) error { t.Fatal("dispatch without identity"); return nil }); err == nil {
		t.Fatal("missing store accepted")
	}
}
