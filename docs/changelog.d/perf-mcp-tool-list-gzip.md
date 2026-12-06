### Changed

- **MCP: answers are gzip-compressed for a client that accepts it** (#772, `internal/platform/mcp/mcp.go`). The tool list
  went over the wire as 62,517 bytes of JSON for the operator toolset (125 tools) and 56,286 for the customer toolset
  (78 tools), on every connect. A client that sends `Accept-Encoding: gzip` now gets each `application/json` answer
  to an accepted credential compressed: 12,113 and 12,706 bytes. The `subscriptions/listen` event stream is never compressed, so its events
  are not held back; a client that does not ask for gzip, or refuses it with `q=0`, gets the answers as before.
  `TestMCPToolListIsCompressedNotTheStream` checks both. The MCP TypeScript SDK, the Python SDK,
  `@modelcontextprotocol/client` and `mcp-remote` ask for gzip and connect, list and call tools as before. The
  number of tokens a model reads for the tool list does not change. Not run on a lab.
