# Files for your Prometheus and Grafana

[docs/monitoring.md](../../docs/monitoring.md) says how to switch the metrics on and what each alert asks of you.

| File | Where it goes |
|---|---|
| [`scrape.yaml`](scrape.yaml) | `scrape_config_files` of Prometheus, with your targets, token, CA and `server_name`. With Helm and the Prometheus Operator use `api.metrics.serviceMonitor` instead. |
| [`alerts.yaml`](../charts/proxcloud/files/monitoring/alerts.yaml) | `rule_files` of Prometheus. It is in the folder of the chart, which renders the same file with `api.metrics.prometheusRule.enabled`. |
| [`dashboard.json`](dashboard.json) | Import it in Grafana and choose the data source at the top. |

After a change run `python3 deploy/tests/test_monitoring.py` (needs Docker): `promtool` checks the files and plays every
alert. `TestMonitoringFiles` in `test/integration` compares the names with what the API reports.
