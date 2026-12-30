## 2026-12-30: explicit project Vault enable

**What changed:** The customer console consumes the scoped project overview's `canEnable` decision. Confirmation re-reads the same overview before issuing one `POST /project/{id}/vault/enable` with the attached service and location IDs and an empty JSON object. Only a matching ready summary opens the data panels.

**Why:** An attachment, a disabled state or administrator rights alone say nothing about whether namespace creation is safe. The project API owns the site, growth, generation and dual-permission checks; the browser does not consult operator endpoints. A lost response is an unknown outcome, not permission to replay a write.

**Diagrams updated:** none. This adds a customer action across the existing console-to-project-API boundary; there is no direct console-to-OpenBao call.
