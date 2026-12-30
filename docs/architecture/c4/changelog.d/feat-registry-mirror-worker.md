## 2026-12-30: Deploy the registry mirror worker separately

**What changed:** The platform reconciles the opt-in worker, its dedicated Secret and its network policy alongside the registry front. The operator selects upstream policy through the registry settings.

**Why:** The worker must fetch public content without mounting image storage or holding the portal signing key. Writes still go through the front's quota checks.

**Diagrams updated:** None. The worker is part of the existing registry component.
