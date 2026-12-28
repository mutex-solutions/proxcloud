### Fixed

- During Kubernetes worker replacement or scale-down, the load balancer can send new connections to other ready workers before the old VM stops. Update both the portal and the cluster's controller. See #1508.
