## 2026-12-31: Remove a platform that has a Vault

**What changed:** `platformlife/vault_remove.go` lets a platform Remove delete a recorded Vault. `VaultJobs.WithdrawVault` disables the published provider under the exclusive site lock and writes the time on its row. `StartRun` and the stage `remove-cluster` accept the Remove only when a snapshot from after that time, with the current journal, was exported and the recovery kit is confirmed. The stage then runs the deletion of `vault/abandon` (extended to every recorded voter) before anything else of the platform goes. `Runner.VaultGone` (`admin.Handler.PlatformVaultGone`, `project.EndVaultService`) ends the provider, turns every binding into a tombstone and detaches the projects in the same commit that clears the seal and the status.

**Why:** A published Vault blocked the Remove for good, and its bindings and attachments would have blocked the deletion of every project that used it.

**Diagrams updated:** none. Updated the code view.
