### Added

- The tenant Kubernetes chart supports registry identity on workers running Kubernetes 1.35 or later. Where a registry is configured, the chart can use short-lived pod credentials without storing a pull secret on the node. Workers get the provider when created or replaced; clusters on sites without a registry do not roll for it.
