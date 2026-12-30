## 2026-12-30: Runner organization authorization

**What changed:** The project link flow separately stores runners-purpose, project-bound organization evidence. Admission looks up private group policy with a narrowed installation token and checks the grant revision again before committing.

**Why:** Seeing an installation through a repository grant does not authorize runners for its organization. GitHub authorization cannot certify that an image, network or scale set is ready.

**Diagrams updated:** none. Updated the Runner pools row in `c3-components.md`.
