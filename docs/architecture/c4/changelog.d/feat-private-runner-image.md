## 2026-12-30: Private runner image profile

**What changed:** The builder produces only an export candidate. Template updates require a reviewed artifact digest, staged full/linked smoke and cleanup before adding the private runner marker. The PVE worker and smoke executor share the detached-disk and linked-store checks.

**Why:** Ordinary OS publication grants tenant access; a full clone booting does not establish that a linked one-job guest is safe to launch.

**Diagrams updated:** none. See the image contract in `docs/github-runners.md`. No live qualification or production pin.
