## 2026-12-30: Private runner release trust boundaries

**What changed:** Offline tooling packages sealed exports, binds private registry readback and independently verified build evidence to a proposed release record, and exposes one compiled full-digest gate to template updates and site admission. Public CI receives no disk or private attestations and cannot publish.

**Why:** A PVE marker, successful readback, or source input hash alone cannot establish a reviewed published image. The authority is an explicit reviewed source change; site smoke remains separate.

**Diagrams updated:** none. See `docs/private-runner-release.md`.
