## 2026-12-30: tenant load balancer convergence

**What changed:** The single and paired appliance apply paths persist `converged` on the existing row. A configuration edit clears the previous proof. A change to source ranges alone also reaches a single appliance's firewall.

**Why:** `ACTIVE` and the aggregate applied hash can describe a pair where only one appliance took a change.

**C4 updated:** `c4-code.md`. No new routes, storage or client permission.
