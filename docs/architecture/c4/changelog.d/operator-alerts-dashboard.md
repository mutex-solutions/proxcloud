## 2026-12-31: Alerts and a dashboard for the operator metrics

**What changed:** The repository ships alert rules, a Grafana dashboard and a scrape job for the operator's own Prometheus. The chart can render the rules as a PrometheusRule from the same file, and its ServiceMonitor names the job `proxcloud-api` and the site after the namespace.

**Why:** A site that stops charging or metering loses money after 30 minutes. The rules warn at 15 and call at 25. One file serves every kind of install, and a test holds its names to what the API reports.

**Diagrams updated:** c1-context.md, c3-components.md (C3d); deployment notes in c2-containers.md (C2c).
