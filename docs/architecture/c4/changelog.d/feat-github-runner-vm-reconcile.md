## 2026-12-30: GitHub runner VM reconciliation

**What changed**
- The runner VM ledger checkpoints Proxmox clone intent, task and guest identity. The internal reconciler prepares only stopped, detached guests in `proxcloud-runners`, outside project pools. No startup or guest handoff is wired.

**Why**
- An ambiguous clone reply must not produce a second VM; unknown identity and remaining disk volumes keep the slot held instead of triggering an unsafe delete or slot release.

**Diagrams updated:** c4-code.md (C4.3).
