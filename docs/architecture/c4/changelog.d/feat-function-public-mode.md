## 2026-12-07: PR #769 sandbox-proxy gets a public mode for function hosts (no new element)

**What changed**
- Sandbox proxy (`internal/sandboxproxy/fn_public.go`, `fn.go`, `cmd/sandbox-proxy/main.go`): behaviour change.
  With `FUNCTION_PUBLIC_DOMAIN` the same binary is the public proxy: it serves only functions whose Deployment
  carries the public mark, under the public zone, and checks the host, the mark, the caller token and the rate limit
  before it wakes or reports anything, with a bearer of its own. A body cap, a bound on the start of an answer, an
  idle bound and a connection cap per replica; a served request ends within about 5 s of the mark going. A setting
  of the private proxy, or no certificate or token, ends the process at start.
- No container, component or relation is added: the public Deployment comes with the sandbox chart later.

**Why**
- Groundwork for public function endpoints, not offered in v0.15.0: they need an internet-facing proxy that cannot start
  as the private one, refuses before it costs anything, and holds no path to a private function.

**Diagrams updated:** none (c3-components.md, row "Sandbox proxy").
