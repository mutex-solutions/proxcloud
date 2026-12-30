## 2026-12-30: Scope GitHub one-job registration to the VM ledger

**What changed**
- The SDK registrar checks the private runners App binding, selected scale set and exact VM before handing a single JIT result to the runtime. Organization detail corroborates online and busy state; live behavior is not qualified.

**Why**
- An SDK registration reference alone proves neither online nor idle. Lost responses, stale authorization and uncertain identities must not trigger another write or release the VM slot.

**Diagrams updated:** `runner-sdk-jit.md` (C3/C4).
