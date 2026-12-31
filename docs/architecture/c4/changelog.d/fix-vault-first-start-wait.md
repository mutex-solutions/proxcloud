## 2026-12-31: Wait for the whole first start of Vault

**What changed:** `ContinueVaultInstall` records the workload only after the evidence login has read the control data and used its Transit key. It checks the stored keys for the recovery login before any step.

**Why:** The provisioner login works after a few of the first-start requests. A restart before the last one leaves a disk that OpenBao refuses to unseal.

**Diagrams updated:** none. Updated the code view.
