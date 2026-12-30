## 2026-12-30: Fresh Vault namespace preparation

**What changed:** Explicit preparation serializes the private settings and sealed generation before a create-only Kubernetes namespace request. The UID comes from that response and is checked against an independent read. Ambiguous outcomes stay pending.

**Why:** Missing configuration is not proof of a new disk or permission to overwrite cluster resources. No PVC, key-bearing Secret or bootstrap file is created by this phase.

**Diagrams updated:** none; updated the lifecycle code view.
