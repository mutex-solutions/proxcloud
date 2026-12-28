## 2026-12-28: cluster identity at the registry token service

**What changed**
- The front accepts a bounded cluster login. The portal verifies a pod-bound token with the managed cluster's public key, then checks the live cluster, project and `registry_attachments` row before signing a pull-only pass.

**Why**
- A namespace can prove its identity without a stored pull password. Reading the public key from the management cluster keeps the tenant API and its address allowlist out of the pull path.

**Diagrams updated:** none (c2-containers.md and c3-components.md, registry token service rows).
