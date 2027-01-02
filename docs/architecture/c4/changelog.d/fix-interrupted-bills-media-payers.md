## 2026-12-31: Bills, media and payers after an interrupted step

**What changed:**

- `finishBuild` (`internal/platform/project/e2b_templates.go`) takes a write that commits with the build's result. `finishSnapshot` saves the `SANDBOX_SNAPSHOT` row with it. `SyncSandboxBuilds` adds the row of a ready snapshot that has none and raises a size that is too small.
- `ServerJobRunner` runs `pve.image.create/v1` on two workers of its own (`imageWorkers`). Its other workers claim only server and load balancer creates.
- `pve.Service.ReleaseRetiredServers` frees the media claims of servers whose row is archived, disc by disc. The last claim of a project's disc goes once no guest refers to it; a disc that others claim, or one of the catalog, only loses this server's claim. The sweep of unfinished builds and the project teardown call it.
- A held minute pass (`internal/platform/billingjob/stopped.go`) moves the watermark of a function build that still runs to the pass, not to the end of what was seen of it, also in the month after it was last seen. A suspension no longer ends the row of a function build: its worker does.
- `billingCloudSuspender.FinishResumes` also walks `DISABLED` projects without a marked VM whose `billingStoppedPayer` is the profile that pays for them now. The walk asks again for that payer under the lock that keeps it. An operator's disable stays.

No stored field and no API changes.
