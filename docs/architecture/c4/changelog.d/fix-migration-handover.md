## 2026-12-28: Retry refused handovers and bill from confirmation

**What changed**
- Retry keeps the server ID and resumes only the checked pool move. A conflict still blocks it.
- Confirmation sets `handedOverAt` as it clears `pendingMigration`. The billing and archive paths use this time without changing the creation date.

**Why**
- A refused move could hold quota indefinitely. A delayed move could charge the project for time in staging.

**Diagrams updated:** `c4-code.md` describes recovery and the billing receipt.
