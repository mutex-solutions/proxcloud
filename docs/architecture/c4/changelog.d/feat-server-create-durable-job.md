## 2026-12-03: a server create answers 202 and builds in a durable job (#591)

**What changed:** a new durable job kind `pve.server.create/v1` (`internal/durablejobs/store.go`, external, in
`ClaimDeadKinds` for its dead-job pass, never replayed) and its runner `project.ServerJobRunner`
(`internal/platform/project/ cloud_server_job_pve.go`), started by `cmd/api/main.go` always, 8 builds at a time per
process, lease renewed every third of `PROXCLOUD_JOBS_LEASE_DURATION`. `POST /project/{id}/cloud` type `SERVER` on
Proxmox splits in two: `pvePlanServer` (checks, placement, quota reservation, password hashed) in the request, which
writes the row in `BUILD` (external id = a build name), the job and its record (collection `pveServerBuild`) in one
transaction and answers `202`; `pveRunPlan` (`pve.Service.CreateServer`) in the job. `CreateServerReq` takes the run's
`BuildName` and a `Cloned` hook that records the vmid; `pve.Service.RemoveBuild` and `ResumedServer` let the next run
remove or take what a stopped run left. At the end the row moves to the vmid (`cloud.Repo.ChangeExternalID`), or shows
`ERROR` with a fault; the reservation and the record go. Before each clone the job resolves the image again and clones
only if it names the same vmid and node and that VM is a template (`pveCloneSourceErr`); otherwise the create fails
(`image_gone`). The request sets the reservation to last as long as the row may stay pending (`pve.PendingRowKeep`). A
job that died without ending its create is ended by the runner's dead-job pass (`ServerJobRunner.CleanupDead`, under
`durablejobs.Store.ClaimDead`, last result `cleaned_up`); a project gone fails the create at once.
`cloud.CloudResource.PendingCreate` marks such a row: the server sync keeps it (`KeepUnread`, 24 hours) and its
inventory proof and observation pass over it, the quota and billing skip it, writes on it answer `409` (a failed one may
be deleted). The idempotency record keeps the job's id and a failed build frees the key, in the transaction that writes
the row's `ERROR` by its id (`cloud.Repo.SetPendingData`). The job carries every step of a create in the request: the
egress record and filter, `StillWanted`, the member sets. The create's audit event is written when the job ends
(`SUCCESS` under the vmid, `FAILURE` with the reason). A run holds its lease (`withLease`): each renewal bounded by a
third of it, the build cancelled two thirds of a lease after the last renewal that held or at a lost lease, and what it
allocated given back with a context that is not cancelled. At a stop `cmd/api` cancels the runner and waits, within the
shutdown grace, for its builds to undo what they made (`Run` joins its workers); a seed write is not cancelled.
`ResumedServer` answers `ErrBuildBusy` for a vmid on a node that is down (the job defers) and starts a server only if
`StillWanted` passes. `pvePlanServer` counts the provider's queued creates on their node (`pveQueuedServers`). A row in
`BUILD` named as `serverId` answers `409` (`pveServerRef`). The shutdown grace stays 16 minutes: a rebuild, an image
made from a server and a load balancer create still run inside their request. The console's server list and page refresh
every 5 s while a server builds and show a failed create's reason. Load balancer appliances still build inside their
request (`pveBuildServer`).

**Why:** a server create was one HTTP request of up to 15 minutes, so proxies, browsers and rollouts all waited for it
(rollouts up to 16 minutes per pod).

**Diagrams:** `c4-code.md` sequence (a); `c3-components.md`: the Project cloud handlers row.

**Not verified:** on a lab. `TestServerCreateJobResumesAfterTheProcessStops`, `TestServerCreateJobFailures` and
`TestServerCreateJobLeaseAndStop` run the job against a fake cluster.
