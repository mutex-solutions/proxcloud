## 2026-12-31: Restore Vault on a new disk

**What changed:** `VaultJobs.BeginVaultRecovery`, `ContinueVaultRecovery` and `RestoreVault` take a recovery case from the running voter to a restored one. `VaultWorkload.DataSlot` and `kamajik8s.VaultClaimRequest.Slot` name the disk of each restore. An Apply accepts the disks in `vaultJobRecord.RetainedDisks` next to the recorded one, and no other. The case is recorded in the independent continuity storage before the portal closes, and the operator's command can replace a used case. The proof that a restore needs is filled only from what the portal sees on the cluster in the same call.

**Why:** The restore code had no caller: nothing stopped the old voter, made a second disk or gave the target a login. A restore can take an hour, so it runs in the background, and the next call finds out how an interrupted one ended.

**Diagrams updated:** none. Updated the code view.
