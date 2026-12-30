### Added

- Added an explicit portal Helm opt-in for the native Vault listener. A dedicated ClusterIP, an edge source allowlist and an operator-managed TLS Secret are required. The public API, Ingress, HTTPRoutes and managed Vault defaults are unchanged.
