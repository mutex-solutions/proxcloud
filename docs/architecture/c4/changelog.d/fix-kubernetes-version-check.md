## 2026-12-28: resume a Kubernetes upgrade after a missed control plane change

**What changed:** The maintenance pass in `internal/platformlife/lostmachine.go` reuses the platform admin client for `kamajiversion.go`. Once Kamaji is Ready at the requested version, the portal can ask the provider to check an old version again. It writes only a live annotation, not the chart, spec or status.

**Why:** If discovery fails when the provider starts, it never watches the TenantControlPlane. Cluster API then waits for a version update before it can replace the workers.

**Diagrams updated:** `c3-components.md` (platform cluster API and hosted control plane versions).
