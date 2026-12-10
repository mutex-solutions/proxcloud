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
- Functions, portal side: the two writers of a function's policy no longer cross. The deploy sync reads the function
  again and writes under its record's lock, which a deployment's claim waits for; a deployment whose rules differ
  from the ones of the policy on record is applied only with that policy written (a 403 fails it, the function
  keeps what it had); an apply that failed after its policy write records that policy, so the way back writes the
  serving rules over it before the claim goes; the claim of a deployment also holds the deployment that served when
  its request read the function.
- No new container or relation.

**Why**
- Egress rules per function, after v0.15.0 (allow lists not offered until sandbox chart 0.3.0): a restriction is
  accepted only where the site can enforce it, and a rollback cannot bring back wider rules without saying so.

**Diagrams updated:** none (c3-components.md rows only)
