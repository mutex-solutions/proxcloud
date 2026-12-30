### Fixed

- **Read-only cloud actions and operator checks no longer take a request of the write rate limit** (refs #721, #678). A cloud action POST whose JSON `action` is a read (`GET_`, `LIST_`, `SHOW_`, `IS_`, `DOWNLOAD`, `PUBLIC_IMAGES`, `PUBLIC_IMAGES_AS_CLOUD_RESOURCE`) and the operator's read-only connection checks (`metrics-test`, `object-store/test`, `service/proxmox/auth`, `sandbox/release-check`) pass without spending the principal's write token. The limiter reads the action name and restores the request body unchanged; every tool that `tools/list` marks read-only now passes, while a write action still answers `429` with the seconds to wait.
- **The write-limit route test now rejects a read-only POST pattern that matches no route**, so a stale exemption cannot stay in the list unnoticed.

### Changed

- Clarified that only nginx's handling of `X-Accel-Buffering` is tested; other ingress controllers, Gateways, proxies and CDNs have not been tested here.
- Documented `HEAD` on both MCP metadata forms for CLI health probes.
