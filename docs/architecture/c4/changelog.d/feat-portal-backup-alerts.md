## 2026-12-30: Monitor scheduled portal backups

**What changed:** The portal chart can publish two Prometheus rules using existing Barman Cloud metrics. The rules are optional and independent of API and database readiness.

**Why:** A healthy portal can have a stale backup or no successful backup. Operators need to know when a scheduled backup fails or its metrics disappear.

**Diagrams updated:** none. Existing site monitoring evaluates the rules; the chart adds no scraper or database client.
