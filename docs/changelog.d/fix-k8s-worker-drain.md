### Fixed

- During Kubernetes worker replacement or scale-down, the load balancer now removes a departing worker from a Service's pools as soon as it confirms the Machine is being deleted and another worker can serve. This reduces two-second connection delays when the old VM stops. A cordon alone leaves the worker in place. Update the cluster's load balancer controller as well as the portal. See #1508.
