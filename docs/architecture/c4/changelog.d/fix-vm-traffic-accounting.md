## 2026-12-31: Serialize traffic samples per server

- The hourly job, minute sampler and manual refresh share a PostgreSQL advisory lock per server. `metrics.Service` holds it from the live read through the counter updates and monthly usage save, so an older observation cannot look like a reset.
- The job selects the UTC cycle per server. Collection and billing now look up `usageMetrics` by server and exact cycle start. A newer `nicCounter` cannot replace the closing month's usage with zero.
