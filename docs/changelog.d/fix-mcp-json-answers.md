### Upgrade notes

- **MCP: a request to `/mcp` is answered as `application/json`** (#748). A script that sends JSON-RPC to `/mcp` by
  hand and reads the answer out of the `data:` line of an event stream must read the JSON body instead. MCP clients
  accept both forms; the `subscriptions/listen` stream stays an event stream.

### Fixed

- **MCP: a request is answered with one JSON body, not an event stream** (#748, `internal/platform/mcp/mcp.go`).
  Every answer to a request came as a `text/event-stream` with one event: a form an edge may buffer or treat as a
  long-lived stream, and one a simple client must parse as a stream. The stream ended after its event, so no delay was
  measured. Such a request now gets one `application/json` body. `subscriptions/listen` (protocol 2026-07-28) still
  answers `text/event-stream` and stays open, and every answer still carries `X-Accel-Buffering: no` and
  `Cache-Control: no-cache, no-transform`. `TestMCPAnswersAreNotHeldByAProxy` and `TestMCPToolCallsPassTheWriteLimit`
  check the form. The MCP TypeScript SDK 1.32.2, the Python SDK 2.3.0, `@modelcontextprotocol/client` 2.2.0 (protocol
  2026-07-28 and 2025-11-25) and `mcp-remote` 0.17.4 connect, list and call tools as before. Not run on a lab.
