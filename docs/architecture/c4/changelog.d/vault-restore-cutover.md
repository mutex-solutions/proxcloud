## 2026-12-31: Open Vault again after a restore

**What changed:** `vaultRecoveryRun` has four more phases after the restore: it records the restored voter, settles every project through `VaultJobs.CutoverProjects`, takes a snapshot while the site is closed, and clears the case. `FileVaultContinuity` can move its head for one open case and clear that case at an exact head. A project's Vault binding has a `Generation`, a `RecoveryCase` and the phase `review`. `AbandonVaultRecovery` ends a case whose old voter was never stopped.

**Why:** A recovery case could be opened but never closed, so one restore, or one case opened by mistake, kept Vault closed for good. A snapshot brings back old logins, and data that a project had deleted. The journal and the project ledger decide which project may open; the rest waits for a review.

**Diagrams updated:** none. Updated the code view.
