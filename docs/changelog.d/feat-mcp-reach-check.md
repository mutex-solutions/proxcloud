### Added

- **An operator check of whether the MCP endpoint is usable from outside** (#774, `internal/platform/admin/mcpreach.go`,
  `web/admin/src/pages/system/HmacKeysPage.tsx`). `GET /api/v1/admin/mcp/reach` (permission `admin:hmac_key:manage`,
  the button "Check" under "MCP endpoint" on the API keys page) asks the API's own public URL as an MCP client does, so
  every request passes the edge in front of it: the RFC 9728 metadata document, the four metadata URLs of each identity
  provider it names (a discovering client, a bridge command too, waits 5 s on each URL that does not answer), `/mcp`
  without a credential (`401` with the pointer) and the time to the first byte of a `subscriptions/listen` stream (a
  proxy or CDN that buffers the stream holds that byte, and a client of protocol 2026-07-28 waits its own limit). One
  row per request; each waits at most 5 s, a slower answer than 1 s is a warning. The stream is opened with the
  caller's own bearer token, sent only to that URL. It runs from the API's network, not from the agent's machine.
  `TestMCPReach` runs it against a fake that holds the stream and one that does not, `TestMCPReachAnswers` against
  answers that are not the expected ones, `TestMCPReachThroughTheAppRouter` on the real router with signed tokens. Not
  verified on a lab.
