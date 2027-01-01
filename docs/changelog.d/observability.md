### Added

- [Optional monitoring](docs/monitoring.md) for Helm, the installer and Docker Compose. Each API replica can serve private, bearer-protected Prometheus metrics for HTTP, PostgreSQL, upstream calls, jobs and billing health. The repository includes a scrape example, alerts and a Grafana dashboard. Operators can also export API, upstream and durable create spans to their own OTLP/HTTP collector.
- Free [project metrics](docs/api.md#project-metrics) for resource states, database disk usage, Kubernetes worker counts and available server CPU, memory and uptime. The customer console can issue scrape-only tokens and show a ready-to-copy Prometheus job. Scrapes make no provider calls and do not affect metering or charges. Operator metrics, tracing and project metrics are independent and off by default.

### Fixed

- The customer console accepts an API address with a trailing slash without putting duplicate slashes in request paths.
