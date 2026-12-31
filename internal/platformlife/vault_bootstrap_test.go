package platformlife

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func vaultBootstrapFixture(t *testing.T) (*Installation, *Secrets, *textcrypt.BlobKeys) {
	t.Helper()
	in, sec, keys := vaultSpecFixture(t), new(Secrets), testCertKeys(t)
	sec.ID = in.ID
	if err := in.PrepareVaultSeal(keys, sec, true); err != nil {
		t.Fatal(err)
	}
	in.Status.Vault.Onboarding = VaultOnboarding{Operation: uuid.NewString(), Phase: vaultClaimPending}
	return in, sec, keys
}

func TestVaultBootstrapMadeOnce(t *testing.T) {
	in, sec, keys := vaultBootstrapFixture(t)
	now := time.Now()
	before := vaultCheckpoint(in, sec)
	first, err := in.prepareVaultBootstrap(keys, sec, now)
	if err != nil {
		t.Fatal(err)
	}
	again, err := in.prepareVaultBootstrap(keys, sec, now.AddDate(1, 0, 0))
	if err != nil || !reflect.DeepEqual(first, again) {
		t.Fatal("retry made other identities", err)
	}
	if err := before.check(keys, &Run{Kind: RunApply, InstallationID: in.ID}, in, sec); err != ErrVaultPreserved {
		t.Fatal("a platform run could store a bootstrap")
	}
	if _, err := first.Roles.SelfInit(); err != nil {
		t.Fatal(err)
	}
	in.Status.StoreBootstrapDone = true
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSUpload}
	if _, err := in.VaultBackupStore(first.Writer, first.Reader); err != nil {
		t.Fatal("store keys refused", err)
	}
	stored, err := json.Marshal([]any{in, sec})
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range [][]byte{first.ServerCA.Key, first.ClientCA.Key, []byte(first.Writer.SecretKey), []byte(first.Roles.BreakGlass.SecretID)} {
		if bytes.Contains(stored, secret) || bytes.Contains(fmt.Appendf(nil, "%v%+v%#v", first, first, first), secret) {
			t.Fatal("unsealed material in storage or log formatting")
		}
	}

	sealed := *sec.Vault
	for name, change := range map[string]func(){
		"installation": func() { in.ID, sec.ID = "pi-ffffffff", "pi-ffffffff" },
		"seal":         func() { in.Status.Vault.SealID, sec.Vault.Generation = "other", "other" },
		"operation":    func() { in.Status.Vault.Onboarding.Operation = uuid.NewString() },
		"blob":         func() { sec.Vault.Bootstrap.Ciphertext = "AA==" },
		"purpose":      func() { sec.Vault.Bootstrap = vaultCredentialBlob{sec.Vault.KeyID, sec.Vault.Sealed} },
	} {
		id, st := in.ID, *in.Status.Vault
		change()
		held := *sec.Vault
		if _, err := in.prepareVaultBootstrap(keys, sec, now); err == nil || *sec.Vault != held {
			t.Error("opened or replaced with another", name)
		}
		in.ID, sec.ID, *in.Status.Vault, *sec.Vault = id, id, st, sealed
	}
	// A lost blob of an installation that has a workload or a login is not a fresh one.
	for name, change := range map[string]func(){
		"workload":     func() { in.Status.Vault.Workload.ClusterID = uuid.NewString() },
		"login":        func() { sec.Vault.Provisioner.KeyID = "old" },
		"no operation": func() { in.Status.Vault.Onboarding = VaultOnboarding{} },
	} {
		st := *in.Status.Vault
		sec.Vault.Bootstrap = vaultCredentialBlob{}
		change()
		if _, err := in.prepareVaultBootstrap(keys, sec, now); err == nil || sec.Vault.Bootstrap != (vaultCredentialBlob{}) {
			t.Error("new identities with", name)
		}
		*in.Status.Vault, *sec.Vault = st, sealed
	}
}

func TestVaultBootstrapCertificates(t *testing.T) {
	in, sec, keys := vaultBootstrapFixture(t)
	now := time.Now()
	m, err := in.prepareVaultBootstrap(keys, sec, now)
	if err != nil {
		t.Fatal(err)
	}
	verify := func(ca, leaf vaultKeyPair, host string, usage x509.ExtKeyUsage, at time.Time) error {
		pair, err := tls.X509KeyPair(leaf.Cert, leaf.Key)
		if err != nil {
			t.Fatal(err)
		}
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM(ca.Cert)
		_, err = pair.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: host, KeyUsages: []x509.ExtKeyUsage{usage}, CurrentTime: at})
		return err
	}
	voter := "bao-" + in.ID + "-0.bao-" + in.ID + ".vault.svc"
	check := func(m vaultBootstrap, at time.Time) {
		t.Helper()
		for host, leaf := range map[string]vaultKeyPair{voter: m.Server, in.Spec.Vault.Host: m.Edge} {
			if err := verify(m.ServerCA, leaf, host, x509.ExtKeyUsageServerAuth, at); err != nil {
				t.Error(host, err)
			}
			if verify(m.ServerCA, leaf, "x"+host, x509.ExtKeyUsageServerAuth, at) == nil || verify(m.ServerCA, leaf, host, x509.ExtKeyUsageClientAuth, at) == nil || verify(m.ClientCA, leaf, host, x509.ExtKeyUsageServerAuth, at) == nil {
				t.Error("certificate valid for another use", host)
			}
		}
		if err := verify(m.ClientCA, m.Client, "", x509.ExtKeyUsageClientAuth, at); err != nil {
			t.Error(err)
		}
		if verify(m.ServerCA, m.Client, "", x509.ExtKeyUsageClientAuth, at) == nil || verify(m.ClientCA, m.Client, "", x509.ExtKeyUsageServerAuth, at) == nil {
			t.Error("portal certificate valid for another use")
		}
	}
	check(m, now)

	// What the enrollment reads: the portal trusts the server authority and shows the client leaf.
	if in.dropVaultBootstrap(keys, sec, false) == nil {
		t.Fatal("dropped before the logins were enrolled")
	}
	sec.Vault.RuntimeTLS.KeyID, sec.Vault.Provisioner.KeyID = "enrolled", "enrolled"
	for _, confirmed := range []bool{false, false, true, true} {
		if err := in.dropVaultBootstrap(keys, sec, confirmed); err != nil {
			t.Fatal(err)
		}
		want := vaultBootstrap{ServerCA: m.ServerCA, ClientCA: m.ClientCA}
		want.Roles.Recovery = m.Roles.Recovery
		if !confirmed {
			want.Roles.BreakGlass = m.Roles.BreakGlass
		}
		got, err := in.prepareVaultBootstrap(keys, sec, now)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatal("wrong material kept", confirmed, err)
		}
		if _, err := got.Roles.SelfInit(); err == nil {
			t.Fatal("installation can be initialized again")
		}
	}

	// Years later the kept authorities sign new leaves, never past their own end.
	kept, err := in.prepareVaultBootstrap(keys, sec, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, years := range []int{vaultLeafYears, vaultCAYears - 1} {
		later := now.AddDate(years, 0, 0)
		if err := kept.issueLeaves(in, later); err != nil {
			t.Fatal(err)
		}
		check(kept, later)
		pair, err := tls.X509KeyPair(kept.Client.Cert, kept.Client.Key)
		if err != nil || pair.Leaf.NotAfter.After(now.AddDate(vaultCAYears, 0, 1)) || bytes.Equal(kept.Client.Cert, m.Client.Cert) {
			t.Error("unexpected renewal", years)
		}
	}
}
