## 2026-12-30: Read-only cloud actions and operator checks leave the write-rate bucket

**What changed:** The API's write-rate limiter recognises read-only cloud action POSTs by their JSON `action` (`GET_`, `LIST_`, `SHOW_`, `IS_`, `DOWNLOAD`, public images), restoring the request body for the handler, and leaves out the operator's read-only connection checks. Every other POST still takes a token.

**Why:** MCP tools and API clients that only read (`get_kubeconfig`, `list_backups`, `list_flavors`, `test_proxmox_connection`, and others) were consuming the write bucket and could receive `429` without changing anything.

**Diagrams updated:** `c3-components.md`, Request limits row. No component or trust boundary changes.
