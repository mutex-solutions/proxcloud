## 2026-12-31: HTTP routing and cookie sessions on tenant load balancers

**What changed:** A tenant load balancer takes ordered host and path rules and cookie sessions. There is no new container, table, route or job: the rules are part of the row's listeners and pools.

- **Offer:** the operator's offer route writes `config.lbHttpRouting` of a Proxmox provider and audits the boolean. Missing is off. `false` means closed after use, so that project discovery can still tell managers that rules may be removed.
- **Admission:** `UPDATE_CONFIG` reads the row and the project again under the balancer's lock, requires the configuration as read when a policy exists before or after the change, and asks the row's own provider for the offer when a rule or cookie is new. A named HTTPS rule or redirect that is new or moved needs a certificate valid for its host now.
- **Rendering:** rules become ordered backend selections in the existing HAProxy. Fixed answers and redirects use backends without servers, and cookies use the same member tokens on both appliances. A configuration without a policy is unchanged.
- **Delivery:** the stored policy is checked before a VM is started, and the resolved file and its encoded size before hashes, firewall rules or files change. An invalid or oversized one leaves the last configuration in service and clears `converged`. Failures keep their retry class without the guest's or the provider's text. The row's `httpPolicyServed` keeps both rules, and the order of standby and holder, in force after the last rule or cookie is removed, until the appliances have taken that removal.
- **Firewall:** the port of a tenant's TLS or HTTPS listener stays closed while none of its certificates is issued, on load balancers with and without rules.

**Why:** All actions must follow one first-match order, two writers must not drop each other's rules, a closed offer must still allow every reduction, and affinity must survive a reload or a switch without shared session state.

**C4 updated:** `c3-components.md` (provider offers, project cloud handlers), `c4-code.md` (C4.2a: request, update, renderer and push).
