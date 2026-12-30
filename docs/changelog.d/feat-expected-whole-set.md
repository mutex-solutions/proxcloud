### Added

- **API level 6** lets clients pass the configuration they read as `data.expected` when replacing Kubernetes node groups or load balancer listeners and pools. If another edit changed those settings, the server returns `409` instead of overwriting them. Requests without `expected` work as before.
