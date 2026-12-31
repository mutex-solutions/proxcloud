## 2026-12-31: Records and claims of three Vault voters

**What changed:** The onboarding and workload records hold one claim receipt and one disk for each voter, and the stage of a three-voter installation (`vault_members.go`). One helper gives the names of the chart's objects for one voter, three voters and a data slot. Logins, site evidence and the provider need the full set of three disks on three Proxmox hosts. A snapshot takes its voters from the Raft configuration. In the phase `joining_voters` the platform stays held (`vaultHeld`). The chart keeps voters, and edges, on different Proxmox hosts by the zone label.

**Why:** The records could describe only one disk, so three voters could not be proven or named. The stored form, the digest and the login binding of a one-voter installation do not change.

**Diagrams updated:** none. Updated the code view.
