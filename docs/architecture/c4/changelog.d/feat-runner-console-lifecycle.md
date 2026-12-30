## 2026-12-30: Project runner console discovery and lifecycle status

**What changed:** The customer console checks the project’s runner-preview flag and runners-purpose connection before offering pool management. It reads pool summaries, operations, slot and job records through project routes. Commands refresh server state instead of predicting activation or quota release.

**Why:** A linked organization, a quota preview, an accepted control request and an observed running VM are distinct. The browser cannot verify private group policy or provider admission.

**Diagrams updated:** none. The console uses the existing project API and runner controller boundaries.
