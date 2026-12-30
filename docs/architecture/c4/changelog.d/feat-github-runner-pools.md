## 2026-12-30: GitHub runner pool admission and reservations

**What changed**
- Added a compute quota preview, guarded pool and VM ledger, listener cursor and operator fleet view inside the existing API. External runner adapters remain planned.

**Why**
- Count every live or reserved VM against the pool cap, including during removal, without charging quota for both the pool and each guest.

**Diagrams updated:** c3-components.md (C3b), c4-code.md (C4.3).
