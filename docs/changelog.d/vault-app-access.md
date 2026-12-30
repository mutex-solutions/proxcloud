### Added

- Added project management for read-only application logins scoped to one Vault secret. The default lifetime is 90 days, the maximum is one year, and workload sessions last at most five minutes. Creation requires a verified recovery journal and approved portal-only ingress. No credentials are exposed to MCP.
