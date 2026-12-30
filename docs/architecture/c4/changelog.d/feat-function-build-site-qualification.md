## 2026-12-30: Function build site qualification

**What changed:** The platform runner can issue the function executor's run-bound network receipt. Its reference inventory belongs to the process owner; the sandbox identity creates a one-shot gVisor health pod with no source, registry credentials or service-account token. Save and new-run boundaries invalidate previous proof.

**Why:** Policy presence and dry-run admission cannot establish that actual traffic from the build namespace is isolated. A failed connection to a nonexistent fixture proves nothing, so the runner checks each fixture positively before and after the sandbox observation.

**Diagrams updated:** none. See `docs/function-build-qualification.md` for the lifecycle and trust boundary.
