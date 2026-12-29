### Added

- The portal Helm chart has an opt-in `values-ha.yaml` preview for three hosts. It sets up synchronous PostgreSQL replication, spreads the API and both consoles across hosts and limits disruptions during maintenance. Keep one API replica in production: not all work can resume on another pod.
- `api.csiGateway.extraHosts` adds DNS names or IP addresses to the gateway's server certificate without changing its CA or URL. Existing chart settings render as before.
