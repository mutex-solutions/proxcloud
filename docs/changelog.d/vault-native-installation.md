### Added

- Vault preparation can select a separate workload-facing HTTPS endpoint with its own VIP and TLS Secret, routed only to the dedicated portal listener after bootstrap. Kubernetes portals can opt in to a fixed private VIP that preserves the edge's source IP.

### Fixed

- Native Vault rolls to a new immutable ConfigMap when its proxy configuration changes and can mount a replacement TLS Secret without deleting the one in use.
- The native edge renders a complete HAProxy configuration and rejects bundle names reserved for private Vault Secrets.
