## 2026-12-29: managed sandbox digest imports

**What changed**
- Managed services records the import worker pin and registry address before chart reconciliation. Apply verifies the exact worker can start and the registry answers from the same gVisor pod before publishing the binding. Check and the console read the current provider pair: disabling the registry hides readiness without removing the pull binding. Unbound providers retain their existing template settings.
- Imports reuse the project registry. A copy holds its ordinary source digest out of lifecycle deletion plans through settlement, and the trusted worker receives separate Pod-owned logins for source, push and verification. Custom sandboxes use a project-scoped kubelet pull login.
- The registry meter's per-repository template share feeds the same project usage row. A durable retirement record separates retained-only bytes from billable bytes without changing the quota or enabling physical deletion.

**Why**
- Operators can allow digest imports without enabling RUN builds or adding an object store. Disabling admission leaves existing template pulls and uncertain operations intact.

**Diagram updated:** `sandbox-api-port.md` (managed import admission and registry identities).
