## 2026-12-31: Fewer rights for the portal's pods, and a stricter sandbox pod policy

**What changed:**
- Chart `proxcloud`: the API, console and job pods have no service account token, run under the seccomp profile `RuntimeDefault` and without privilege escalation. The API and the jobs drop all capabilities.
- Chart `proxcloud-sandbox` 0.3.3: the policies on tenant and build pods refuse a toleration of `proxcloud.io/sandbox-system`. The platform BOM still pins 0.3.2.
- `internal/templateupdates` keeps the state of the GitHub token for one minute.

**Why:** The portal's pods never call the cluster they run in. A tenant pod has no place on the nodes that hold the platform's own pods.

**Diagrams updated:** none, as no container and no edge changes.
