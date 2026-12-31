## 2026-12-31: Seed CD cleanup proves its case with the default grants

**What changed:** Without a separate inventory reader, `SeedReferences` no longer needs the portal token to see every guest. It scans the guests the token sees, checks `VM.Audit` on the project's pool and asks `GET /cluster/nextid` whether the number of the CD's VM is free in the whole cluster. A separate reader must still prove complete ACL visibility. A sweep reads each guest once for all CDs and again before a removal. A busy guest stops a pass and keeps the first observation. The sources of servers destroyed outside the portal are retired by the same scan on clusters, not only on standalone nodes.

**Why:** The documented grants give the token nothing on `/access` and `/vms`, so the old proof could not pass and no CD was ever removed.

**Diagrams updated:** `c3-components.md`, seed inventory and Seed artifact safety row. No new component or grant.
