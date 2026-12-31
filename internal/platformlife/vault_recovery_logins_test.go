package platformlife

import (
	"testing"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

func TestVaultRecoveryLoginsChangeOnlyAfterTheRestore(t *testing.T) {
	in, sec, keys, _ := vaultWorkloadFixture(t)
	in.Status.Vault.Onboarding.Operation = uuid.NewString()
	id := func() vaultAppRole { return vaultAppRole{RoleID: uuid.NewString(), SecretID: uuid.NewString()} }
	old := vault.BootstrapRoles{Provisioner: id(), Evidence: id(), Snapshot: id(), Recovery: id()}
	seal := func(purpose string, v any) vaultCredentialBlob {
		blob, err := in.sealVaultCredential(keys, purpose, v)
		if err != nil {
			t.Fatal(err)
		}
		return blob
	}
	sec.Vault.Provisioner = seal(vaultLoginPurpose, old.Provisioner)
	material := VaultEvidenceMaterial{EvidenceRoleID: old.Evidence.RoleID, EvidenceSecretID: old.Evidence.SecretID, SnapshotRoleID: old.Snapshot.RoleID, SnapshotSecretID: old.Snapshot.SecretID}
	const first, second = "aa222222-2222-4222-a222-222222222222", "bb222222-2222-4222-a222-222222222222"

	sec.Vault.Bootstrap = seal(vaultBootstrapPurpose, vaultBootstrap{})
	if _, err := in.prepareRecoveryLogins(keys, sec, first, material); err == nil {
		t.Fatal("prepared a restore without the login that can finish it")
	}
	sec.Vault.Bootstrap = seal(vaultBootstrapPurpose, vaultBootstrap{Roles: vault.BootstrapRoles{Recovery: old.Recovery}})
	inUse := sec.Vault.Provisioner
	b, err := in.prepareRecoveryLogins(keys, sec, first, material)
	if err != nil || sec.Vault.Provisioner != inUse || b.Roles.Recovery != old.Recovery {
		t.Fatal("changed a login in use before the restore", err)
	}
	for _, p := range [][2]vaultAppRole{{old.Provisioner, b.Rotated.Provisioner}, {old.Evidence, b.Rotated.Evidence}, {old.Snapshot, b.Rotated.Snapshot}} {
		if p[0].RoleID != p[1].RoleID || p[0].SecretID == p[1].SecretID {
			t.Fatal("not a new SecretID of the same role")
		}
	}
	if again, err := in.prepareRecoveryLogins(keys, sec, first, material); err != nil || again.Rotated != b.Rotated {
		t.Fatal("a repeat lost the logins of its own case", err)
	}
	if err := in.useRecoveryLogins(keys, sec, b, &material); err != nil || !material.valid() ||
		material.EvidenceSecretID != b.Rotated.Evidence.SecretID || material.SnapshotSecretID != b.Rotated.Snapshot.SecretID {
		t.Fatal("logins not taken over", err)
	}
	var now vaultAppRole
	if err := in.openVaultCredential(keys, vaultLoginPurpose, sec.Vault.Provisioner, &now); err != nil || now != b.Rotated.Provisioner {
		t.Fatal("provisioner not taken over", err)
	}
	if next, err := in.prepareRecoveryLogins(keys, sec, second, material); err != nil || next.Rotated.Provisioner.SecretID == now.SecretID || next.Rotated.Provisioner.RoleID != old.Provisioner.RoleID {
		t.Fatal("another case reused the logins", err)
	}
}
