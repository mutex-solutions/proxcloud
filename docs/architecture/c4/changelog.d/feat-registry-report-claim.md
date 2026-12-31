## 2026-12-31: Connect registry image reports through the platform settings

**What changed:** The platform passes an optional `spec.registry.imageReportClaim` to the registry Application. Only the front mounts the existing claim, read-only. The operator supplies the claim and report producer.

**Why:** The platform owns the Application, so manual chart edits would be lost. The run checks the claim before updating the Application because the registry stops the old pod before starting its replacement.

**Diagrams updated:** None. The existing export mount and report API are unchanged.
