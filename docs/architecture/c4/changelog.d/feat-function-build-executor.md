## 2026-12-30: Function build source staging

**What changed:** A dedicated non-root init helper consumes the short-lived codeload link. It accepts only regular files and directories and enforces compressed, expanded and entry-count limits. It neither holds registry credentials nor executes repository content.

**Why:** The template-build fetch step was designed for generated COPY contexts, not arbitrary repository archives.

**Diagrams updated:** none; builds remain disabled pending site and image evidence.
