## 2026-12-30: Vault grant changes and independent recovery fences

**What changed:** AppRole grant mutations stage and verify a numbered journal intent under the regional lock. An opt-in local continuity volume holds a scoped monotonic head and one-way recovery case outside both rollback sets.

**Why:** A failed or interrupted rights change cannot return authority, and agreement between two rolled-back copies cannot reopen access. The independent filesystem is not a default, an HA service, or a substitute for operator-controlled recovery isolation.

**Diagrams updated:** none. Updated the Vault code view and added the continuity runbook.
