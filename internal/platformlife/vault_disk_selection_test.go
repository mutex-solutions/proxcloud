package platformlife

import "testing"

func TestVaultClaimExactSelection(t *testing.T) {
	for _, mode := range []string{"exact", "old revision", "other installation", "old namespace", "old operation", "wrong phase", "dirty receipt", "nil record"} {
		t.Run(mode, func(t *testing.T) {
			in := newDiskFixture(t).in
			in.Rev = 5
			q := VaultClaimSelection{Revision: 5, Operation: diskOp, NamespaceUID: diskNS}
			id := in.ID
			switch mode {
			case "old revision":
				in.Rev++
			case "other installation":
				id = "pi-aaaaaaaa"
			case "old namespace":
				q.NamespaceUID = diskClass
			case "old operation":
				q.Operation = diskPVC
			case "wrong phase":
				in.Status.Vault.Onboarding.Phase = vaultClaimIntent
			case "dirty receipt":
				in.Status.Vault.Onboarding.ClaimGiB = 16
			case "nil record":
				in.Status.Vault = nil
			}
			if q.matches(id, in) != (mode == "exact") {
				t.Fatal("wrong selection")
			}
		})
	}
}
