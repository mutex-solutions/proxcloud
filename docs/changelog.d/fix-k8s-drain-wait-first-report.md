### Fixed

- **The optional worker drain wait no longer gives up when it is asked first.** When a worker's VM deletion arrived before the load balancer controller's first drain report, the portal answered at once without a confirmation. It now looks for that report within the same three seconds, and then for both appliances. Deletion is still never refused (#1508).
