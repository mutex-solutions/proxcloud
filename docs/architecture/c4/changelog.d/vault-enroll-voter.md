## 2026-12-31: Enroll the first Vault voter

**What changed:** `Store.ContinueVaultInstall` has two more phases after `running`. It calls `SaveVaultProvisioner`, `PrepareVaultBackupStore` and `PrepareSiteEvidence` on the lock session it already holds, and then reduces the sealed bootstrap set in the commit that ends in `awaiting_custody`. The continuity interface can say whether the scope of a cluster was prepared.

**Why:** These steps had no caller, so no installation had a private runtime or a journal, and no snapshot could start. The store users keep the first secret they get, so the portal checks that both names are free before it commits the phase that makes them ours.

**Diagrams updated:** none. Updated the code view.
