## 2026-12-30: Measured runner site admission

**What changed**
- Production startup composes the runner gate, isolated address allocator and scoped SDK registrar only if the independent image pin and a private site record matching an embedded reviewed salted commitment are present. Place checks re-read the matching provider revision, node, private import/linked smoke, local store and network; previously assigned VMs keep their exact placement.

**Why**
- A controller switch, an App connection, a runner image tag and a live firewall configuration are not evidence that a site passed the measured S0–S4 release gates. The production review matrix is empty.

**Diagrams updated:** c4-code.md (C4.3).
