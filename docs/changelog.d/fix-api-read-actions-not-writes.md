### Fixed

- The read actions used by MCP and the operator's read-only connection checks no longer consume write-rate tokens (refs #721, #678). Unknown actions and ambiguous bodies still count as writes. A rate-limited write returns `429` with the seconds to wait.
- **The write-limit route test now rejects a read-only POST pattern that matches no route**, so a stale exemption cannot stay in the list unnoticed.

### Changed

- Clarified that only nginx's handling of `X-Accel-Buffering` is tested; other ingress controllers, Gateways, proxies and CDNs have not been tested here.
- Documented `HEAD` on both MCP metadata forms for CLI health probes.
