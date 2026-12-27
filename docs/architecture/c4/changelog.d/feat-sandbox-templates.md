## 2026-12-27: sandbox catalog and template availability

**What changed**
- Provider registration and the admin form read the same release catalog. Only the operator can add missing names to an
  existing provider. The client shows the API's reason for each unavailable template action.

**Why**
- Operators can offer more built-ins without replacing local images or startup commands. Import needs a trusted worker;
  builds and named snapshots need build storage. A single import warning could not explain those differences.

**Diagrams updated:** none; `frontend-sandbox.md` describes the data flow.
