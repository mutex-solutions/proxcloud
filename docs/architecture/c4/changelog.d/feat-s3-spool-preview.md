## 2026-12-30: Restartable S3 gateway collection and operator preview

**What changed:** A trusted site log shipper publishes immutable, contiguous segments to an operator-controlled local spool. `s3-meter collect` reuses the event ledger, then advances a provider/source cursor in PostgreSQL. The admin console reads provider-month counters through `GET /api/v1/admin/service/{id}/s3-usage-preview`; the operator CLI compares the same counters with independently observed totals.

**Why:** An interrupted delivery must not count a request twice or skip uncommitted records. Operators need to distinguish the unmatched subset and missing logs before interpreting a total. Only the CLI ingests: neither tenants nor the operator HTTP API can submit events. There is no metering dependency in the gateway request path, and no link to rating or invoices.

**Diagrams updated:** None; this extends the operator command, admin API/console and portal database. A trusted external shipper is required but is not deployed by the product.
