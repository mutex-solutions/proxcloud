## 2026-12-06: PR #PRNUM sandbox-proxy keeps function hosts to a source list (no new element)

**What changed**
- Sandbox proxy (`internal/sandboxproxy/fn.go`, `cmd/sandbox-proxy/main.go`): behaviour change.
  `FUNCTION_INTERNAL_SOURCES` (CIDR ranges, read at start, empty by default) serves a function host only to a peer
  address inside them; any other caller gets the unknown-host `404` before a lookup or a wake. The peer address alone
  counts, never a forwarded header. Empty keeps every caller served; sandbox hosts are not affected.
- No container, component or relation is added or removed.

**Why**
- A function host is internal, but whoever reaches the proxy's address could call it. The list is the proxy's part of
  keeping private functions private once a public path exists; the chart value that sets it comes later.

**Diagrams updated:** none (c3-components.md, row "Sandbox proxy").
