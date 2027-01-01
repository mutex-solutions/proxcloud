### Fixed

- A load balancer pair reports `converged: true` once both appliances serve the configuration, also while a keepalived update is pending on the appliance that holds the address. The update stays visible in the status message.
- Changing the timeout of a sandbox that still starts answers `409` instead of `500`, on the project API and the E2B-compatible API. A template build whose parent template changed while the build was being prepared answers `409` with the reason instead of `500`.
