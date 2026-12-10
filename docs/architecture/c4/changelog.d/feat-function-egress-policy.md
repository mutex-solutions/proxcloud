## 2026-12-07: PR #770 functions: an egress policy of each function's own

**What changed**
- Functions, cluster side: `Apply` writes the CiliumNetworkPolicy `<id>-egress` before the Deployment when asked,
  owned by it after; `ApplyEgress` for a function that has its Deployment; `Delete` removes one without an owner.
  `sandbox.BuildEgressPolicy` takes the selector label and the owner; a sandbox's policy is unchanged.
- Functions, portal side: new `cloud_function_egress.go`; the record holds `egressPolicyAt`; the deploy sync writes
  the policies of older functions. A 403 from the cluster means no policies there, remembered a minute per provider.
- No new container or relation.

**Why**
- Groundwork for egress rules per function, not offered in v0.15.0: every function needs a policy of its own before the
  site-wide allow can go, and the portal must keep working on clusters whose function role cannot write one yet.

**Diagrams updated:** none (c3-components.md rows only)
