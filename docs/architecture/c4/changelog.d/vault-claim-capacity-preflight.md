## 2026-12-31: Raft claim capacity preflight

**What changed:** Before recording the namespace or claim intent, Vault compares the saved system hosts with seed MachineDeployments and workload Nodes under the installation lock. It uses the existing CAPI credential to verify each local boot store can fit the claim with 15% left free, and checks that the live `std` StorageClass uses that store. Missing or inconsistent observations stop preparation without returning provider errors. For an older prepared namespace, the installation editor can restore a mismatched system host list to the live placement without running Apply or changing the seal.

**Why:** The storage class waits for a consumer. No host has been chosen, so free space on one host cannot compensate for a shortage on another. This check does not reserve space or prove disk ownership.

**Diagrams updated:** none (no new route or writer).
