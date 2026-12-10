### Changed

- **The MCP gateway is built with MCP Go SDK 1.9.0** (#PRNUM, was 1.8.0; `go.mod`, `go.sum`, `cmd/mcp-gateway/main_test.go`). The gateway now follows
  a redirect of a remote server only within the origin of the request and only when it keeps the method: a redirect to
  another host, port or scheme (http to https on the same host aside), or one that turns the POST into a GET, fails
  that server's start with `redirect not followed`. A remote server must be in the catalog at its final URL. Of the 30
  remote servers in `cmd/mcp-gateway/catalog.json` only `mercadoLibre` answers with a redirect (to a documentation page
  on another host), so it did not serve MCP before either. Other behaviour changes of the SDK (standard JSON-RPC error
  codes, exact number decoding in structured tool results, bounded client caches) need nothing from the gateway. New
  test `TestRemoteServerThroughTheSDKTransport` runs initialize and tools/list through the real SDK transports
  (streamable HTTP and SSE) against a mock upstream, with the server's key on every request, after a same-origin
  redirect, and refuses a cross-origin redirect. Sandboxes get it with the next rebuilt `mcp-gateway` template and its
  pin (`docs/managed-sandbox.md` §9).
