### Added

- Customers can scrape the last known states of servers, databases, Kubernetes clusters and load balancers in one project with Prometheus. The free [project metrics endpoint](docs/api.md#project-metrics) also reports available database disk usage and cluster node counts. Operators enable it with `PROXCLOUD_PROJECT_METRICS_ENABLED=true`. A new `metrics` project token grants access only to that scrape.
