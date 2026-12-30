## 2026-12-30: Fair managed runner scheduling

**What changed**
- A cancellable controller schedules per-pool reconciliation passes in bounded keyset pages, using a bounded worker set and per-installation rate-limit holds.

**Why**
- A noisy organization, slow provider, or rate-limited installation must not take another installation's worker turns. The pool lease and quota ledger remain authoritative for effects across replicas.

**Diagrams updated:** c4-code.md (C4.3).
