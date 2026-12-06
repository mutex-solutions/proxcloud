## 2026-12-05: PR #712 MCP answers are not held by a proxy; consoles answer 404 for the API's paths (no new element)

**What changed**
- MCP server (`internal/platform/mcp/mcp.go`): behaviour change. Every answer of `/mcp` carries
  `X-Accel-Buffering: no` and `Cache-Control: no-cache, no-transform`, set by the gate on the writer itself (no
  wrapper, so the library's flush of each event reaches the connection). Row `/mcp` of the API surface in
  c2-containers.md.
- MCP server: one more public route, `GET /.well-known/oauth-protected-resource/mcp`, the RFC 9728 path form of the
  resource metadata, the same document as the root form (`pkg/auth/auth.go` lists it as public). Same row.
- Consoles (`web/nginx.conf`, one file for `web/client` and `web/admin`): behaviour change. `/mcp`, `/mcp/...` and
  `/.well-known/...` answer `404` in place of the single-page app's page; every other path is served as before.
- No container, component or relation is added or removed.

**Why**
- A client of protocol version 2026-07-28 opens a `subscriptions/listen` stream at connect; the server sends one
  event and keeps the stream open. Without the header, an nginx that buffers and speaks HTTP/1.0 to the API held
  that event, and the client waited out its own limit (60 s measured) before the connect went on.
- A client that builds the metadata URL from the resource's path was answered `401`, and a client pointed at a
  console hostname read HTML as metadata.

**Diagrams updated:** none (c2-containers.md, API surface table, row `/mcp`).
