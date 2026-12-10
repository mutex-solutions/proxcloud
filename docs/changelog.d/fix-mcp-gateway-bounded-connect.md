### Fixed

- **Sandbox MCP gateway: a server that never answers no longer holds the start** (#746,
  `cmd/mcp-gateway/main.go`, `docs/managed-sandbox.md`). The 45 s bound of the start did not cover a server's `initialize`, so one silent server
  kept the gateway "starting" and `--config` ended at 50 s without naming it. Now such a server fails the start within
  the 45 s with its name, the others still connect, and the silent one is stopped in the background. A client's session
  without a request for an hour is now closed (before, every session stayed for the sandbox's life); the client gets
  404 for it and must start a new one.
