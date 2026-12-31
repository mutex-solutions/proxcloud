## 2026-12-31: show scoped Vault application login expiry warnings

**What changed:** The existing AppRole list projects one expiry window for each active grant that matches the current inventory and project generation. The console renders fixed warning text.

**Why:** Administrators need time to replace a login. A stale or revoked grant must not trigger a replacement prompt. The mail outbox does not yet support safe production delivery of Vault reminders.

**Diagrams updated:** none. Updated the code view; no additional service or scheduled job.
