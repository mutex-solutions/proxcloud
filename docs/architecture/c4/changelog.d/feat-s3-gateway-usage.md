## 2026-12-30: Managed S3 gateway usage preview

**What changed:** The tenant HAProxy frontend emits a versioned record with a transaction-scoped ID, request start time, bucket, operation class inputs, status and response-byte counter. A trusted operator replays stdout exports into the portal PostgreSQL `s3_gateway_usage` ledger with `cmd/s3-meter`. Reports group by UTC month and by project and bucket generation using inventory and its archive.

**Why:** Storage size snapshots cannot measure requests or egress. A gateway retry or log redelivery must not create another request, and a new owner of a reused bucket name must not receive the previous owner's late usage. Incomplete collection cannot support rating, so the ledger has no invoice path.

**Diagrams updated:** None; the preview adds an operator command and no endpoint or runtime dependency on PostgreSQL for gateway traffic.
