## 2026-12-31: Read-only S3 event reconciliation before signing

**What changed:** The operator CLI compares an incomplete draft to the managed provider’s PostgreSQL ledger for one UTC request-start month. It reuses the seal's eligible-event query but reads a single statement snapshot without a table lock. The seal and posting transactions retain their original lock and snapshot digest.

**Why:** Equal provider-wide counters do not exclude different event sets. An operator can now locate discrepancies before asking either independent authority to sign. No completeness, ownership or billing authority is transferred to the preflight.

**Diagrams updated:** None; the change uses the existing operator CLI and ledger.
