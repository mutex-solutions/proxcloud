## 2026-12-31: GPU holds of failed server creates are released

**What changed:** A server create job that fails drops its GPU hold in the same transaction, unless a VM of it may be left. `pveRunPlan` keeps the `VMLeftError` as the cause of its answer, so that the job can tell. The maintenance job `gpuQuotaHolds` (`SweepGPUClaims`) also settles the holds that stay: `pve.Service.BuildGone` proves that the build is older than any create, that no VM has its name, and that its number is free or another VM's. A server row with the recorded UUID takes the count over. The job goes by the holds and not by projects, so it also ends those of a deleted project.

**Why:** Such a hold had no end. Its cards stayed out of every placement and in the project's GPU quota until someone edited the database.

**Diagrams updated:** None. Updated `c3-components.md`, GPU quota creation claims.
