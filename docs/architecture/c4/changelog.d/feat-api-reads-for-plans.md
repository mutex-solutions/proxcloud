## 2026-12-29: resource settings on project reads

**What changed**
- API level 4 reads configured NICs and firewall group IDs for a server detail response after its regular row refresh. It verifies the VM's current SMBIOS UUID separately from the pending NIC configuration and does not store either field. Security group rule changes return the firewall's updated list.
- Single-appliance load balancers keep the flavor slug. Cluster rows show the source ranges saved in the application. Bucket detail reads check object lock with the project's S3 client; usage updates keep the last known setting.

**Why**
- A read client can compare the settings it manages without treating a failed lookup as an empty attachment set. A rule change can use the current firewall rule IDs even if the cache write failed.

**C4 updated:** `c4-code.md` (C4.2, VM firewall and public IPs). No containers or trust boundaries changed.
