## 2026-12-31: Verified S3 periods are joined as streams

**What changed:** The offline exporters sort their archives by event ID, with temporary files in the private output directory when needed. `s3-meter seal` and `check-draft` join the evidence with one ordered read of the PostgreSQL ledger instead of loading both, and take no lock on the ledger. The signatures cover the same bytes as before and are checked before anything is stored. The sealed projection also holds the total of the requests that were signed without an owner. A posting relies on the sealed projection and the receipt only; it reads neither the ledger nor the current project.

**Why:** A real site has tens of millions of requests a month, and the evidence already fixes usage and payer. A later request, a changed project or one request without an owner must not hold every invoice.

**Diagrams updated:** None. No new container, network path or data store.
