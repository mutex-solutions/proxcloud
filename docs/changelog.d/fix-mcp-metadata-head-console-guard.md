### Fixed

- **The MCP resource metadata answers `HEAD` in both forms**, without a body and with the headers of `GET` (refs #721, #712). CLI probes and clients that check the endpoint with `HEAD` no longer receive `405`.
- **Both consoles answer `404` for `/MCP` in any case and for `/.well-known` itself**, as they already did for `/mcp` and paths under `/.well-known/` (refs #721, #712). A console no longer serves its HTML page for a metadata path a client may probe.
