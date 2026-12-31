### Fixed

- Restricted Kubernetes clusters of a provider that names no Proxmox now get the Platform addresses of the Proxmox
  provider that hosts them.
- A stored Platform address that a later change makes overlap a tenant, public or load balancer range is left out alone,
  and the provider's page names it. Before, every Platform address was removed without a word.
- The registry Check fails, instead of warning, when the apply would stop on a missing image report claim.
- The customer and operator guides say that ProxCloud does not scan images and only shows reports from a source the
  operator connects.
