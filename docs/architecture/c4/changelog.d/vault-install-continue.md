## 2026-12-31: Start the first Vault voter

**What changed:** `Store.ContinueVaultInstall` takes an onboarding from its pending Raft claim to a running voter in committed, repeatable phases. It is the only writer of the Vault workload record. Before the first key it repeats the placement and disk check of the claim. The capacity check now also reads the requests of the pods on the system machines.

**Why:** Nothing mounted the claim, so no voter could start. The stock storage driver does not answer the portal, so the disk is proven by the claim UID in the names of the volume and the Proxmox disk, and by a login that OpenBao creates only on an empty disk.

**Diagrams updated:** none. Updated the code view.
