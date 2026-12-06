## 2026-12-07: PR #774 an operator check asks the API's own public URL whether /mcp is usable (no new element)

**What changed**
- proxcloud-api (`internal/platform/admin/mcpreach.go`): new behaviour. `GET /api/v1/admin/mcp/reach` sends requests
  from the API to its own public URL (`PROXCLOUD_SELF_API_BASE_URL`), through the edge: the resource metadata, the
  identity provider's metadata URLs it names, `POST /mcp` without a credential and a `subscriptions/listen` stream
  opened with the caller's own bearer token, which goes only to that URL. Row `/mcp` of c2-containers.md.
- No container, component or relation is added or removed.

**Why**
- A slow MCP connect came from a hop in front of the API (a silent identity provider, a buffering proxy), which the
  operator could only find with curl from outside.

**Diagrams updated:** none (c2-containers.md, API surfaces, row `/mcp`).
