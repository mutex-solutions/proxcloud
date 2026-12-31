## 2026-12-31: Recover interrupted runner operations

- Use the fresh matching private-group proof for scale-set calls without changing the database fencing snapshot. Recover pending creates under the listener lease only after a scoped list confirms the name is unused.
- After VM and disk cleanup, reconcile an interrupted mint against the exact reserved name and set. A recovered ID is checkpointed before removal, and the slot stays held until absence is proven.
