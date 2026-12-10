## 2026-12-06: PR #733 functions: the portal's side of public endpoints

**What changed**
- Functions, portal side: new `cloud_function_public.go` (the mark, the caller token route, the strip at the
  provider's save and in the deploy sync); the proxy routes take the public proxy's own token for public functions
  only; `function_hosts` holds labels and dates.
- Functions, cluster side: `SetExposure` and `Deployed.Marked`; `BuildDeployment` renders the mark.
- No new container or relation: the public `sandbox-proxy` is not built yet.

**Why**
- Groundwork for public endpoints, not offered in v0.15.0 (the provider's block stays off): a public function is served
  only while the operator's block and the member's choice both hold, its callers need a token the server minted, and the
  internet-facing proxy cannot wake a private one.

**Diagrams updated:** none (c2-containers.md and c3-components.md rows only)
