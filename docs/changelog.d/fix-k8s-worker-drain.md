### Fixed

- During Kubernetes worker replacement or scale-down, the load balancer can send new connections to other ready workers before the old VM stops. Update both the portal and the cluster's controller. See #1508.
- This early removal ends when the cluster's controller sends no update for 90 seconds, so a stalled drain cannot leave a Service without a working backend. See #1508.
