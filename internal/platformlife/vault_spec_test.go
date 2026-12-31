package platformlife

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func vaultSpecFixture(t *testing.T) *Installation {
	t.Helper()
	in := storeRunInstallation(t)
	in.Spec.Vault = &VaultSpec{Enabled: true, Host: "vault.example.invalid", Address: "10.200.200.209", PortalSources: []string{"192.168.50.13/32"}, SizeGiB: 16, SnapshotBudgetGiB: 8}
	in.Spec.ObjectStore.AdminSources = []string{"192.168.50.0/24"}
	return in
}

func TestVaultSettings(t *testing.T) {
	in := vaultSpecFixture(t)
	if err := in.Validate(); err != nil && strings.Contains(err.Error(), "spec.vault") {
		t.Fatal(err)
	}
	in.Spec.Vault.Native = vaultNativeSpecFixture()
	in.Spec.Vault.TLS = &StoreTLS{Mode: StoreTLSUpload}
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	old := in.Spec
	var next Spec
	if err := json.Unmarshal([]byte(`{}`), &next); err != nil {
		t.Fatal(err)
	}
	KeepVault(&old, &next)
	if !reflect.DeepEqual(old.Vault, next.Vault) {
		t.Fatal("old PUT lost settings")
	}
	next.Vault.PortalSources[0] = "changed"
	next.Vault.Native.TLSSecret = "changed"
	next.Vault.TLS.Mode = "changed"
	if old.Vault.PortalSources[0] == "changed" || old.Vault.TLS.Mode == "changed" || old.Vault.Native.TLSSecret == "changed" {
		t.Fatal("old settings aliased")
	}
	next.Vault = &VaultSpec{}
	KeepVault(&old, &next)
	b := vaultBOM(t)
	if b.For(next).Feature(FeatureVault) != nil || b.For(old).Feature(FeatureVault) == nil || withoutVault(t).For(old).Feature(FeatureVault) != nil {
		t.Fatal("wrong Vault selection")
	}
	if len(in.VaultProblems()) != 1 || in.dataRefusal(RunApply, true) != ErrVaultUnavailable {
		t.Fatal("requested activation without a release gate")
	}
	in.Status.Vault = &VaultStatus{SealID: "existing"}
	if in.dataRefusal(RunApply, true) != ErrVaultPreserved {
		t.Fatal("recorded state not preserved")
	}
}

func TestVaultSettingsRejectUnsafePlacement(t *testing.T) {
	for name, change := range map[string]func(*Installation){
		"store disabled":    func(in *Installation) { in.Spec.ObjectStore = nil },
		"over budget":       func(in *Installation) { in.Spec.Vault.SnapshotBudgetGiB = 51 },
		"no budget":         func(in *Installation) { in.Spec.Vault.SnapshotBudgetGiB = 0 },
		"multi-voter":       func(in *Installation) { in.Spec.Vault.Replicas = 3 },
		"small disk":        func(in *Installation) { in.Spec.Vault.SizeGiB = 15 },
		"store address":     func(in *Installation) { in.Spec.Vault.Address = in.Spec.ObjectStore.GatewayIP },
		"store host":        func(in *Installation) { in.Spec.Vault.Host = in.Spec.ObjectStore.Host },
		"recorded registry": func(in *Installation) { in.Status.Registry = &RegistryStatus{Address: in.Spec.Vault.Address} },
		"recorded native VIP": func(in *Installation) {
			in.Spec.Vault.Native = vaultNativeSpecFixture()
			in.Status.Registry = &RegistryStatus{Address: in.Spec.Vault.Native.PublicAddress}
		},
		"native cert missing": func(in *Installation) {
			in.Spec.Vault.Native = vaultNativeSpecFixture()
			in.Spec.Vault.Native.PublicCertificateSecret = ""
		},
		"outside pool":   func(in *Installation) { in.Spec.Vault.Address = "192.168.50.99" },
		"wide source":    func(in *Installation) { in.Spec.Vault.PortalSources = []string{"192.168.50.0/24"} },
		"unknown source": func(in *Installation) { in.Spec.Vault.PortalSources = []string{"192.168.51.1/32"} },
		"no room": func(in *Installation) {
			for n := range in.Spec.Clusters[0].NodeGroups {
				in.Spec.Clusters[0].NodeGroups[n].MemoryMiB = 512
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := vaultSpecFixture(t)
			change(in)
			if err := in.Validate(); err == nil || !strings.Contains(err.Error(), "spec.vault") {
				t.Fatal("unsafe settings passed")
			}
		})
	}
}
