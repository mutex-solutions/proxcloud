## 2026-12-27: registry tag dates in the portal

**What changed**
- After measuring usage, `registryUsage` collects the front's notes under its existing lock. It dates pushes in `registry_tags` and pulls in `registry_pulls` on the database clock. The next poll acknowledges only a committed batch.
- The portal matches dates to live tags by registry, repository and digest. A missing or expired report leaves the creation date on the page. Daily scans remove records at least a day old for missing tags and images. The project’s dates go with the project.

**Why**
- The image's creation date says nothing about when a tag was pushed. Existing tags get a first-seen date. A restart or lost notes start a new period of pull history.

**Diagrams updated:** none (c3-components.md, row “Container registry, repositories and usage”).
