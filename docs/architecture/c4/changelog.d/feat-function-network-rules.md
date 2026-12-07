## 2026-12-07: PR #779 functions: outbound rules per function

**What changed**
- Functions, cluster side: the function's egress policy is rendered from its outbound rules (`Snapshot.Network`,
  the sandbox `Network` type). `SiteWideEgressPresent` reads the site-wide allow `function-tenant-egress-internet`
  by name: absent on a 404 alone (the client's get no longer takes a 2xx without an object for absent), present
  only when the answer is that policy; `GetClusterScoped` joins the cluster surface for that read alone.
- Functions, portal side: `network` on a function, part of its deployment, compared in one normal form
  (`sandbox.Network.Same`: masked prefixes, lower-case names, sorted without repeats, resolvers only where an
  allow list names a domain). Rules
  that keep anything out are taken only where the policy can be written, and never applied without it; an allow
  list also only after a 404 read of the site-wide allow (a deny holds over that allow); a rollback that widens
  them answers a `warning`; a change of them is audited as `SET_NETWORK`.
- No new container or relation.

**Why**
- v0.15.0 per-function egress: a restriction is accepted only where the site can enforce it, and a rollback cannot
  bring back wider rules without saying so.

**Diagrams updated:** none (c3-components.md rows only)
