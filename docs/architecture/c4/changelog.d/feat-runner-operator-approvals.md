## 2026-12-31: Operator approvals for the GitHub runner image and site

**What changed:** At startup the API reads one optional operator file with the approved runner image digest and site record commitments, and joins the commitments with the list embedded in the release. The same image check serves the import, its worker, publication and the site gate. The file alone may admit a site whose cases are partly on trial, for at most 14 days.

**Why:** The embedded list is empty, and only a new build could fill it, so no installation could ever switch the feature on. Whoever can mount a file into the API already controls the site, so a second signature would protect nothing. Requests, tags and project settings still approve nothing.

**Diagrams updated:** none. See `docs/github-runners.md`.
