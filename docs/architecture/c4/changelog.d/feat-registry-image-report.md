## 2026-12-30: read existing registry image reports by digest

**What changed**
- The console reads a project API route only when an image report is opened. The API requires cloud-resource read permission and uses the project's registry binding and an exact-repository pull pass.
- Registry-front accepts that pass only from the portal and reads the exact repository and digest from an optional, read-only export mount. It returns only a versioned summary timestamp and severity totals; the API labels those totals current or stale. Missing results have no counts; invalid or unavailable reports are errors.

**Why**
- A moving tag, a report for another repository, or an unavailable provider must not be mistaken for the requested image's results. The read does not access image layers, contact Zot, or generate a report.

**Diagrams updated:** none. No report producer, storage writer, or deployment default is added.
