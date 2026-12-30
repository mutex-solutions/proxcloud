## 2026-12-30: MCP metadata answers HEAD; console metadata guard covers case and bare well-known path

**What changed:** The RFC 9728 metadata routes answer `HEAD` with `GET`'s headers and no body. The console nginx guard is case-insensitive and also matches `/.well-known` without a trailing slash.

**Why:** CLI health probes use `HEAD`, and MCP clients may probe `/MCP` or `/.well-known` directly; the console previously served its single-page HTML with `200` for those paths.

**Diagrams updated:** [Containers](c2-containers.md#containers). No component or trust boundary changes.
