## 2026-12-30: recover a keyed cloud create

**What changed:** A project read route checks the caller's retained create state. Server and disk import queues bind receipts transactionally. Other creates settle by attempt ID; uncertain outcomes do not expire automatically.

**Why:** Losing an answer or failing to write a resource row must not automatically allow a duplicate create. Explicit dispatch markers separate validation and first-write refusals from a provider response carrying a retry hint.

**C4 updated:** `c4-code.md`. Existing `cloudIdempotency` documents; no new service or API level.
