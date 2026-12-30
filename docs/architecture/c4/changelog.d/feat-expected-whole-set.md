## 2026-12-30: guarded node group and load balancer updates

**What changed:** The two whole-set actions optionally compare a read baseline under the existing write locks. Node groups use the live Application; listeners and pools use the freshly read balancer row.

**Why:** A console edit made between a plan and its application must not silently disappear. A conflict asks the client to review the plan again.

**C4 updated:** `c4-code.md`. No new store, service or trust boundary.
