### Added

- **Use a project certificate on a cluster's public load balancer.** Choose **In a cluster** on *Certificates*.
  Put `proxcloud.io/lb-certificate` on the Service or under `spec.infrastructure.annotations` on a Gateway.
  Renewals reach the pair without a change in Kubernetes. The key stays out of the cluster. Anyone who can write
  Services can serve a certificate of that project by id. A delete names the Service still using it.
  See [Services](docs/managed-k8s.md#tls-from-a-project-certificate) and
  [Gateways](docs/managed-k8s-gateway-api.md#tls-on-the-platform-load-balancer).

### Changed

- **A full cluster load balancer keeps what works.** At 16 certificates or a 45 KiB config, a change that does not
  fit leaves its Service as it is served and adds a `TooLarge` warning. Before, a Service that was not changed
  could lose its listeners and its address. Services without an address get the room that is left.

### Upgrade notes

- The controller from chart 0.1.19 already forwards the annotation. Apply the cluster's **Platform update** first
  on protocol 1. A protocol 1 controller or a portal before 0.18 ignores the annotation and passes the port through
  without TLS. Before rolling back, close the port or switch to `proxcloud.io/lb-tls-secret` and verify TLS.
