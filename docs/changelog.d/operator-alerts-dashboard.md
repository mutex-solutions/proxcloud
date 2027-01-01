### Added

- Operators get [alert rules](docs/monitoring.md#alerts), a Grafana [dashboard](docs/monitoring.md#dashboard) and a Prometheus scrape job for the portal. The alerts tell when the portal stops to answer, to charge or to meter, before time is lost that cannot be billed later. `docs/monitoring.md` says for each alert what it means and what to look at first. The Helm chart loads the rules with `api.metrics.prometheusRule.enabled` (off by default). The ServiceMonitor of the chart now sets the labels `job="proxcloud-api"` and `site`.
