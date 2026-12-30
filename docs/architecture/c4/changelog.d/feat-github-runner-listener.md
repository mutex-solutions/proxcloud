## 2026-12-30: GitHub runner scale-set listener

**What changed**
- An internal listener acquires a per-pool lease and uses the pinned GitHub SDK with the organization-bound runners App. The ledger records a scale-set create intent before GitHub and commits job events before advancing the acknowledgement cursor. The adapter is not wired to production startup.

**Why**
- A replay or empty poll must not lose job events or release a live VM. An ambiguous scale-set create retains quota; only a confirmed idle runner deregistration authorizes its VM retirement.

**Diagrams updated:** c4-code.md (C4.3).
