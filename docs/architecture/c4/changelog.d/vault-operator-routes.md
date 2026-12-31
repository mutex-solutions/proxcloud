## 2026-12-31: Operator routes of an enrolled Vault

**What changed:** The admin API calls `IssueVaultCustody`, `ConfirmVaultCustody`, `RunSnapshot` and `Export` of `VaultJobs`, and reads `VaultJobs.Status`. The kit takes the break-glass login from the sealed bootstrap set. The confirmation removes that login in the commit that stores the receipt. The export reads the object store with the sealed reader key and does not need the voter.

**Why:** These methods had no caller outside the package, so no site could get the custody receipt and the first snapshot that publication requires.

**Diagrams updated:** none. Updated the code view.
