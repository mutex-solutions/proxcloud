## 2026-12-30: Fenced runner boot and handoff

**What changed:** The controller's VM work lock now spans irreversible boot, mint and handoff intents. The runtime owns its address reservation separately from project addresses, proves the exact isolated attachment, VM and image before boot and credential delivery, and confirms cleanup before releasing the slot.

**Why:** A prepared clone is not a verified guest; retrying a lost registration or handoff response could give a credential to a different runner. No production site qualification is configured.

**Diagrams updated:** none. See `docs/github-runners.md` for the state and evidence boundaries.
