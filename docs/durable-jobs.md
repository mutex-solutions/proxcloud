# PostgreSQL durable native billing jobs and transactional enqueue

## Scope and choice

This runtime replaces RabbitMQ for **native billing dispatch and an isolated
selftest only**. Mail/invite delivery is still best-effort and is NOT a durable
outbox until a separate integration wires its business commits and SMTP handler.
SSE is pod-local and this queue is not a broadcast/event-stream substitute.
Deployment broker removal is a separate migration; this PR does not remove live
queues, charts, installer resources, containers or PVCs.

A small internal `durablejobs` module uses existing pgx v5 and pgdoc, with just two
fixed versioned job kinds. River v0.26.0 and v0.44.0 were inspected (the latter is
Go 1.25 compatible, MPL-2.0 core). Their `JobSetStateIfRunningMany` SQL and executor
completion/retry paths check id/running state, not an expected worker acquisition
and unexpired lease; a superseded worker can finalize a newer attempt. Fencing
only the business callback would not fence River's later completion/rescue. Rather
than fork/trigger another engine, this narrow DB-only financial path uses explicit
owner UUID + epoch + DB-clock CAS. No new Go toolchain, broker or dependency added.

## Safety contract

- All claims, renewals, retries, ACKs, replay authorization, receipts, pricing,
  profile locks, and current business data read/write use `PROXCLOUD_DB_URL` on
  **PRIMARY**. `pgdoc.Connect` validates recovery/read-only on every new connection
  and fails startup before DDL/workers on a standby or read-only session.
- Each API starts two workers by default (`PROXCLOUD_JOBS_WORKER_CONCURRENCY`,
  1..16). The scheduler remains OFF by default; workers process only accepted jobs.
  Poll defaults to 1s with empty/error jitter; lease defaults to 1m (10s..10m).
  SQL-only handler transactions have a 3/4-lease context deadline; final DB-clock
  expiry CAS rolls back even if a handler finishes after its lease. Claim recovery
  and bounded attempts cover a process crash. Renewal cannot resurrect an expired
  owner; row-lock waits are followed by a fresh database time check.
- A billing payload is `{version:1,profileId,timeUnit,cycleAt}`. Key = profile +
  cadence + ORIGINAL canonical UTC cutoff; it never uses processing time. Queue
  dedup does not replace payloads. Worker decoding rejects unknown fields/kinds,
  altered identity and malformed cadences. No arbitrary code/commands are jobs.
- The whole profile's **all service** mutations, receipt, and ordinary queue ACK
  are one primary transaction joining pgdoc `WithTx` under the existing profile
  money lock. Callback effects are database/pure math only. Transient config/read
  errors are propagated, not turned into an empty successful financial receipt.
- The independent `billingChargeReceipt` survives queue retention and protects a
  committed business write followed by a crash before ACK. Watermarks never rewind;
  deletion intervals and monthly engine clock honor the original cutoff.
- Current cache/price attributes are resolved at execution time. This is NOT a
  historical pricing/resource snapshot/replay system. Missing intervals require
  reconciliation. No external HTTP, SMTP, card or cloud exactly-once claim.
- SENT/PAID cycles never reopen and closing work cannot silently acknowledge a
  missing nonempty bill of a cycle that a pass inside it charged (it has a receipt).
  Such work returns reconciliation errors and eventually becomes visible dead
  letters with no receipt/ACK. A cycle no pass inside it charged never had a bill:
  its closing work has nothing to close, logs it and succeeds (the cycle is not
  billed, as if the scheduler started after it). Invoice issuance under the same
  primary profile lock defers on pending/running/dead jobs for that original cycle.
  A producer that arrives only after issuance is rejected by the issued-cycle guard;
  manual reconciliation, not implicit invoice mutation, is required.
- External billing keeps its previous HTTP behavior and does not silently fall
  back to native or get new automatic external retries. External workers claim only
  selftests; native backlog stays pending/unclaimed. Drain/reconcile before changing
  providers; never run mixed native/external producer configurations.

## Transactional outbox primitive

Prepare schema before serving. Inside a business transaction:

```go
err := db.WithTx(ctx, func(tc context.Context) error {
    if _, err := db.C("business").InsertOne(tc, business); err != nil { return err }
    _, err := jobs.EnqueueTx(tc, durablejobs.Selftest, key, payload, 3)
    return err
})
```

`EnqueueTx` REQUIRES the same DB's transaction context, never calls `Pool.Begin`
behind the business write. `db.Tx(tc)` is a controlled raw-pgx bridge and must not
be committed/rolled back by callers. Wrong-DB contexts are rejected at **every**
pgdoc SQL boundary (including reads and advisory locks), not silently redirected
or downgraded to another pool. Rollback gives no job and no business mutation;
commit makes both durable. The first phase proves this primitive, not mail wiring.

## External-effect kinds

These kinds do external I/O and are never registered on the DB-only `Worker`. Each
is claimed by a dedicated runner that renews its lease and commits every step through
`Store.Checkpoint`: `templateupdate.vm/v1` and `templateupdate.smoke/v1` (one runner,
docs/template-updates.md §3 and §4), `templateupdate.nvidia/v1` (its own runner,
docs/template-updates.md §4a), `templateupdate.sandbox/v1` (its own runner,
docs/template-updates.md §5) and `providerattach.run/v1`, the bulk attach of a provider
to existing projects (docs/cloud-integration.md "Attaching a provider to existing
projects"). Replay of any of them needs `admin:service:manage`. A dead bulk attach is
not replayed (`409`); its run's *Retry failed projects* starts a new run instead. A smoke
test is never replayed (`409`): a new one is started from Template updates, and so is an image
with the NVIDIA driver. A template
import or sandbox mirror is replayed only when its receipt shows it died mid-flight.
`Store.ClaimDead` re-acquires dead jobs for cleanup only for the kinds with a dead-job
pass (`ClaimDeadKinds`: import, smoke, driver image, sandbox, server create and rebuild — not the bulk attach).

`kamaji.release/v1` releases one deleted tenant Kubernetes cluster
(docs/managed-k8s.md, "Deletion and orphan finalization"). The cluster's delete queues
it, key `<provider id>/<cluster id>`. Its runner (`project.KamajiReleaseRunner`, always
on) looks whether the delete cascade is over and, when it is, revokes the cluster's
Proxmox token and releases its addresses, dataset and Secrets. A look that finds the
cascade running, or cannot ask, returns the job to `pending` through `Store.Defer`
(last result `cascade_running` or `release_failed`) without spending an attempt. It
keeps no receipts and does not renew its lease: one look is bounded to three quarters
of a 5-minute lease and every step may run twice. After 24 hours the job is `dead`
(`cascade_not_finished`) and is not replayed (`409`): the provider sync's sweep does
the same release.

`app.run/v1` is an external-effect job for one app run. Its key is `<app id>/<run id>` and its payload
is `{}`. The app instance names its job, sealed inputs and exact bundle. The create queues it in the same
transaction as the app row, instance, server builds and idempotency binding. Four `project.AppRunner`
workers per API process claim it, independent of the maintenance scheduler. The database-only worker does
not claim it. Each claim takes the app lock before reading state, checks the project status, and advances
one step. Waiting defers the job without consuming an attempt. Suspension and scheduled deletion pause the
phase deadline. The worker checkpoints the app row and instance together, and resumes an existing VM,
address or guest attempt rather than starting a duplicate. A periodic pass marks exhausted runs failed.

`pve.server.create/v1` builds one Proxmox server whose create answered `202`
([api.md](api.md#a-server-create-answers-202-proxmox), `cloud_server_job_pve.go`). The
request queues it in the transaction that writes the server's row in `BUILD` and the
job's record (collection `pveServerBuild`: the checked plan, user data encrypted, the
password only as its hash), key = the row's first `externalId`. Its runner
(`project.ServerJobRunner`, always on, 8 server and load balancer builds at a time per process) renews a lease of
`PROXCLOUD_JOBS_LEASE_DURATION` every third of it while the build runs, and stops the
build when the lease is lost. Before each run it records the clone's build name, then
the vmid once PVE accepted the clone, and the VM's SMBIOS uuid once the clone's task is
done (`Store.Checkpoint`): an accepted vmid can still be another create's, so a server
is taken only by its uuid. A run that finds what a
stopped run left removes a clone still under its build name, with its address and seed
(`pve.Service.RemoveBuild`), and builds again, or takes a server that already has its
name (`pve.Service.ResumedServer`). PVE goes on with a clone whatever became of the
process, and shows its VM to the token only once it is done. So the record also has the
clone's task: while that runs, or the VM is locked, the job returns to `pending` for 15 s
through `Store.Defer` (`clone_busy`), for up to an hour (`clone_left_busy`). A clone that was
cut off is not waited for: the build runs again, and the log names the unfinished VM
([a clone that was cut off](cloud-integration.md#a-clone-that-was-cut-off)). A run that loses the
VM once it had begun to give it its name does not fail the create either (`server_left`): the
next run takes the server when the node is back, or removes an unfinished clone and builds
again. Each such run spends an attempt. At the end the row
moves to the vmid; a failed build leaves the row in `ERROR` (`build_failed`; an image
whose template is gone or changed since the request, or while a clone waited to be made
again, `image_gone`; a project that no longer exists, `project_gone`; a server of that name
under the vmid of a build an earlier release ran, which recorded no uuid to know it by,
`build_unproven`). Both release the quota reservation, which the request
set to last as long as the row may stay pending (24 hours). A store or provider that
cannot be read, and a build that could not compare its address with those of the other VMs
(`addresses_unread`), retries after 30 s and spends an attempt (10): the last one fails the
create. Each retry builds again. For a server from an ISO that needs the proof that the VM of the
last run is gone: the job then takes that VM off its record. Without the proof the create ends as
`media_build_unsettled` and keeps its quota hold and its claim on the ISO. A run stops changing the cluster before another process may take its job: when
a renewal finds the lease lost, and two thirds of a lease after the last renewal that held,
even while a renewal hangs (each one gets a third of a lease). It leaves its clone and what
that holds (address, seed, egress record) to the next run. A process that stops
cancels its builds and waits, within the shutdown grace, for them to undo what they made;
their leases run out and another process resumes the jobs. A clone or a named server
on a node that is down is waited for like a locked clone (`clone_busy`), never built a
second time. A job that died without ending its create (`lease_expired` on its last
attempt) is ended by the runner's dead-job pass, once a lease: `Store.ClaimDead`, the
row in `ERROR`, the reservation, record and `Idempotency-Key` released, last result
`cleaned_up`. Never replayed (`409`): the tenant creates the server again.

#### Private images from servers

`pve.image.create/v1` runs on two workers of its own per process, beside the 8 for servers and load balancers. An image
holds its worker for a full copy of the server's disks, so more images than workers wait for each other and not in front of
new servers. Admission saves a `pveImageBuild` record, the pending image,
its disk reservation, job and optional create key in one transaction. The worker records each intended write and
returned task ID under its lease. It checks the pool, unique `pc-img-build-job-` name and clone UUID, removes
the inherited identity, seed, cloud-init password, SSH keys and addresses, verifies the cloud-init drive and converts
the clone before renaming it.
A replacement worker resumes from live state, including a completed rename. Publication, release of the reservation,
the outcome audit and job acknowledgement commit together. Only the active image is billed.

A rejected clone leaves no target. The worker retries a lock refusal for up to an hour from admission. Other
conclusive refusals fail the image immediately and release its disk reservation.

For a persistent `image_pending`, find `pve image create` in the worker log by job ID. It gives the project,
provider, source, target VMID, step and reason. Check provider access and the task in Proxmox. If a clone is
unrecoverable, first verify its pool, unique build name and UUID against `pveImageBuild` and confirm no task
is running. Remove only that verified unfinished clone, not unreferenced disks. Once the VMID is confirmed
free, or held by another guest (a container, or a VM with another name and, when the journal has the clone's
UUID, another UUID), the worker marks the image `error` and releases its reservation. It does not touch that
guest. The image ends the same way when the clone itself was cut off, for example by a crash of the node: Proxmox runs no clone
of the source any more, and the VM has the lock `clone` or is hidden from the provider's token. The log then names the VM for you to
remove ([a clone that was cut off](cloud-integration.md#a-clone-that-was-cut-off)), and a `pveCutClone` record takes the
journal's place: the project's security groups cannot be deleted until that VM is gone. Once the clone was whole, the worker
keeps waiting while the token cannot read it. Never remove a guest or clear a hold based on VMID or age alone.

#### Server rebuilds

`pve.server.rebuild/v1` uses the server worker with a separate rebuild journal. The action atomically queues
its job and records the source image and target VM identity. Before each Proxmox mutation, the worker checkpoints
its intent under the current job lease, then records the returned task ID when present. Replacement workers
observe live state before resuming the swap or restoring the old disk and boot order. The journal blocks conflicting
actions even between claims. The audit result and removal of the active journal commit with job acknowledgement.
Let active rebuilds finish before changing worker versions. Do not start rebuilds until the older API replicas have
drained. A journal with an unverifiable Proxmox task is not safe to clear by age alone.
A payload of a newer release waits 24 hours for a worker that reads it, as for every kind. After that a rebuild that has
changed nothing ends with a fault on the server and its audit event (`newer_worker_timeout`). One that has begun stays
pending with `rebuild_pending`, looked at every five minutes, and its server stays locked: only a worker of that release
can finish or undo it.
The seed CD of a rebuild is written under the provider's seed claim. The claim names the rebuild, so its next run takes
over the claim of a run that died, once Proxmox shows how that run's writes ended. A claim that is still there when the
seed is already in place, or when the rebuild ends, is dropped. An upload whose answer was lost stays
fenced for the operator, and the rebuild goes back to the old disk.

A start that has no effect does not keep a rebuild pending. A failed start task of the new disk brings the old disk
back. A failed start task of the old disk ends the rebuild: the new disk is removed, the server is unlocked, and its
fault says that it did not start. Where Proxmox refuses the start of the old disk, or takes the start of a protected
server without running it, the worker sends the start again for about five minutes first (`State.Starts`). It does the
same, up to 30 times, for either disk when a busy node began no task for the start (`State.StartRefused`), and looks
each time whether the server runs by now. One case still
waits for the operator: a server that Proxmox HA has put in its error state holds the way back (`rebuild_ha_stop`, below).

A clone of the image that was cut off, for example by a crash of the node, does not keep a rebuild pending either, also when the
node lost the log of the task. When Proxmox runs no clone of the image any more, the rebuild ends with the old disk and a
fault, and the log names the unfinished VM and a `pveCutClone` record keeps its number ([a clone that was cut off](cloud-integration.md#a-clone-that-was-cut-off)). A
rebuild that an earlier release left waiting for such a VM ends the same way after the upgrade.

**If a rebuild stays pending:**

- **Unproven disk move.** Proxmox can rename the volume on reassign. The worker marks the donor drive with a
  temporary serial and records all target disks, including parked ones, in `State.MoveDisks` before the move.
  It restores the original serial before boot. An older `pveServerRebuild` journal may lack this evidence even
  when `NewDisk` is set. The worker will not infer ownership from the slot, filename or a successful task alone.
  Keep the VM stopped (including its HA request) and preserve both disks and the donor. Save the journal and
  compare the VM UUID and creation stamp, donor name, move task log, storage records and both VMs' current and
  pending configurations against the pre-move inventory. Account for the old boot disk and every data disk.
  If the original evidence is missing, leave the job locked and escalate for manual recovery from a verified backup.
  Do not reconstruct `MoveDisks` from today's configuration, clear the job or force a start.
- **HA stop not verified (`rebuild_ha_stop`).** Admission requires HA read access (`Sys.Audit` on `/`), even for
  untagged VMs, and `VM.PowerMgmt` on the target. The default platform role grants both. A denied HA read,
  missing power privilege or unsuitable HA state refuses the request before queuing; the worker rechecks before
  cloning. For a listed resource, an omitted state or `enabled` means `started`, never stopped. A completed
  `hastart` can still boot a stopped VM with the wrong instance-id. Before switching disks, restoring the old disk
  or writing either seed, the worker checks active tasks, QEMU and the requested state of `vm:<id>` in
  `/cluster/ha/resources`. It asks only that VM to stop and waits for its controller state (`ha.state` in QEMU
  status) to be `stopped` as well. Once work has begun, a denied read or stop, an ambiguous state or a missing
  resource for a protected or previously HA-managed VM keeps the job pending. Restore the provider's grants and
  check the VM's HA resource and node status. Do not remove the resource or force a start. The worker retries automatically.
- **Old seed not restored.** An unrecognized seed CD does not prove the original instance-id; the job waits
  without booting or deleting either disk. If seed restoration fails, the worker verifies the stop through cleanup
  and again at `stop-done`. It does not disable HA or prevent a later out-of-band start.
  [Reconcile the seed](server-seed-safety.md#operator-status-and-recovery)
  before allowing any start.

`pve.server.power/v1` follows one Proxmox power task a server action answered at acceptance
([api.md](api.md), "Server power actions answer at acceptance", `cloud_server_power_job.go`). The request queues it
with key = the task's UPID, once Proxmox accepted the task; a refusal Proxmox answers at once never queues a job.
Its runner (`project.ServerPowerRunner`, always on, 4 workers per process) claims one job at a time with a 5-minute
lease (bounded to three quarters of it), waits for the task (`pve.Service.FollowPowerTask`, which for a Protected
server also waits for the VM to reach the state) and writes a failed task's reason on the server's row
(`data.server.fault.message`), while the row still carries that task's digest (`powerTask`, `pve.UPID.Digest`): a task an older action
left behind, or one a newer accepted action took over, does not put its failure on the row. A task that ended OK has
the row refreshed with the live state instead (unless a newer action's task took the row over). A look that cannot
read what it needs is returned to `pending` through `Store.Defer` (5 s), no attempt spent, for up to 20 minutes; its
`last_error` code is `task_unreadable` (the task's end could not be read), `provider_unreadable`/`provider_unavailable`
(the provider or its client) or `row_unreadable` (the row could not be written). Past the 20 minutes the job fails
with that code and the row says the outcome is not known (when it still carries this task), and the next sync shows
the real state. A provider that no longer exists fails the job at once (`provider_gone`). Never replayed (`409`): the
tenant runs the power action again. No dead-job pass: waiting spends none (`Defer`), a crash spends one of 10 attempts.

`certificate.issue/v1` is one try to get a certificate from an ACME authority such as Let's Encrypt (`internal/acme`).
Requests and the maintenance job `certificates` queue them, and the API runs them in a runner of its own (four at a time), unless
the [maintenance jobs](jobs-scheduling.md#maintenance-jobs) are off: an open order then waits. Key = the id of the try's row in
`certificateOrder` ([data-model.md](data-model.md)). `Engine.Start` writes row and job in the caller's transaction, `Engine.Run` works on
them with a lease that is renewed while the try runs.

`metal.machine/v1` takes one physical machine from enrolment or quarantine to stock, changes the BIOS of one in stock, installs and
delivers a rental, switches it on and off, takes it back, or gives the install engine its record of one again (`internal/platform/metal/job.go`),
key `<machine id>/<generation>`. The row in `metal_maintenance` holds the step and, before a request to the install engine
leaves, that it leaves. A run does one step and returns the job with `Store.Defer`; the lease is renewed while a port VM is
cloned. It runs with a `rental` section in the Metal site file. A job whose attempts were used up by stopped processes is
started over by the runner; an operator's replay is refused (`409`). After a restore of the portal's database or the
engine's every step waits until an operator [has compared the records](metal-delivery.md#when-the-engine-or-the-portal-lost-its-database).

What a try does outside is in its row before it is done: `startedAt`, each TXT value, and `finalizingAt` directly before the
order is finalized, the only step after which the authority makes a certificate. The step is refused when the lease is
lost. The new private key is in memory until the certificate is there; both are then handed to `Engine.Publish` in the
transaction that ends the try.

- A run that finds a try of a stopped run ends it (`STOPPED`), queues the next try with a row and a job of its own, and
  removes the TXT values the old one left. Before `finalizingAt` a stop costs nothing. After it the authority may have made
  one certificate whose key is lost; the row counts it.
- A process that stops cancels a try that has not finalized, and finishes one that has.
- Whatever has to wait (the next try after a failure, a limit, a CAA record the customer has to add) goes back through
  `Defer`, an hour at most each time; `nextTryAt` in the row says until when. Failures wait 1, 2, 4, 8, 16, then 24 hours.
  A time the authority names is waited for and is no failure.
- Before each try `Engine.Door` says whether the project can prove the names: today, whether a DNS token of it reaches each domain.
  When not, no order reaches the authority. The try waits for five minutes with the reason `dns_access`, and somebody who stores
  or checks a token sets it going at once (`Engine.Hurry`; not one that the authority asked to wait), and so does whoever reads
  that certificate once the access is there, for its own order alone. An order for a certificate that is
  gone, asks for something else or has newer content by then ends there (`SUPERSEDED`).
- Whoever deletes a certificate, or changes what it asks for, ends its order in the same transaction (`Engine.Locked`, `Cancel`): no
  record is written and no certificate made for it any more, and what a try had written is still removed.
- A replica that does not offer the order's authority, while a change of the setting rolls out, gives the job back for 15 seconds
  and notes nothing in the row.
- Writing a TXT value may take a minute. When a run stopped in the middle of it, or it failed, the value may still get into
  the DNS a moment later: it is removed at once, stays named in the row (`landsUntil`, two minutes) and is removed once more
  after that.
- An authority may answer a new order for the same names with the one that is still pending, as Let's Encrypt does. The next
  try then has the same TXT value as the one that was stopped. So a value that an open order has in its row is not removed
  for another row, which looks again a minute later. A removal is in the row before it is sent (`removingUntil`, one minute),
  and nobody writes the same value until it is done or that time is over. A run that has lost its lease removes nothing.
- A TXT value that cannot be removed is tried five times over about two hours and then stays named in the row.
- A row holds a fixed `reason` and sentence. The log adds the HTTP status of the authority. Neither has the words of the
  authority or of a DNS provider. A fault of the portal before there is a certificate has a reason of its own: `database` when
  the row could not be written, `panic` with the stack in the log.
- CAA records are read before a try starts. When they shut the authority out the order waits, and the row has the lines to
  add, at the name where the rules stand (for a name that is an alias, that can be the name it leads to). A name whose records
  cannot be read decides nothing: the authority looks itself.
- Codes in `last_error` are the row's `reason`, or `stopped`, `txt_left` and `authority_not_here`. An operator does not replay these jobs (`409`): the
  runner starts over with a dead one itself, once a lease (`Engine.Sweep`).

The limits are counted from the rows, over all projects and per authority, under a database lock for each registered domain
and owner (`internal/acme/limits.go`):

| Limit | Value | Why |
|---|---|---|
| Certificates for one registered domain in 7 days | 40 for projects, 50 for the site itself | The authority makes 50. The difference (`Site.Reserve`, 5 or more) is for certificates the owner of the domain makes elsewhere, which the portal does not see |
| The same, of one project, for names below the site's own zones | 5 | All projects share that domain's 50 |
| Certificates for exactly the same names in 7 days | 3 | The authority makes 5 |
| Orders one owner asks for in 24 hours | 20 | A bound for a loop. The engine's own next tries do not count |

An order that does not fit waits with the date at which a place is free. A free place of any of these limits goes to the
order that waits for it longest: a later one that looks first is held. The site does not stand behind projects, whose
orders cannot use the places kept for it.

The first try to renew a certificate in the window the authority gives for it (RFC 9773) is free of all but the last limit,
as it is at the authority. That is looked at again when the try starts: when the window is over by then, or the certificate
has ended or is gone, the order is counted and waits like any other.

`coding.turn/v1` is one turn of a [coding task](api.md#coding-tasks), key `<task>/<turn>`, 10 attempts. The request that starts a
task or sends a message writes the row in `coding_tasks`, the sealed message and the job in one transaction. The payload has the
ids of project and task and the number of the turn, never a text or a key. Operator replay is refused (`409`); send a new
message to start another turn.

When coding tasks are enabled, four workers per API process claim turns with a 60-second lease that renews during a step.
At most three of them start turns at once, because a start can wait long for its sandbox; the fourth stays free to poll and
save running turns. A turn that finds no free place to start stays `queued` and asks again after 10 seconds. Temporary
errors before dispatch are retried for up to five minutes, not counting that wait.
Before creating a sandbox, the worker records its server-assigned ID. If the worker stops before dispatch, the next worker
deletes that sandbox and starts with a fresh one. Once dispatch is recorded, it only polls for an outcome, even if the start
command did not answer. Polling normally defers the job for 10 seconds without spending an attempt. A final result is saved
before sandbox deletion, and a failed deletion is retried before the job completes. While the deletion of the project is
only scheduled, no agent is started: such a job waits with `project_scheduled` and goes on when the deletion is cancelled. The
dispatch is recorded under the lock of the project's row, so no start slips in after the deletion was scheduled. A
turn that was dispatched before is polled, saved and cleaned up as usual, because its sandbox does not outlive its timeout.
Once the teardown has begun, the job ends and the teardown removes the sandbox. A minute sweep marks abandoned turns
`interrupted` and removes their sandboxes when no job can still run them.

## Status, selftest and replay

- `GET /api/v1/admin/durable-jobs`: `admin:bill:read`; primary authorization first,
  then bounded lag-tolerant counts and 50 recent rows; payload/owner excluded.
- `POST /api/v1/admin/durable-jobs/{id}/replay`: `admin:bill:manage`, body only
  `{"reason":"confirmed repaired cause"}` (8..500 characters). UUID ID, known job,
  dead state and immutable payload validated on PRIMARY; reason/principal/previous
  attempts audit commits in `durable_job_replay` with dead→pending. No payload edit,
  arbitrary command, replay-success job, or hidden force operation. The standard
  admin audit middleware also records the authenticated HTTP mutation.
- With debug triggers on (`PROXCLOUD_JOBS_DEBUG_TRIGGERS=true`; the scheduler alone
  no longer mounts them): `POST :8081/debug/jobs-selftest` verifies
  enqueue→running worker→ACK without billing fixtures, and `jobs-status` reports
  history. They have no authentication, and the flag mounts every trigger at once
  (including `gen-hmac-key` and `send-test-mail`), so
  `jobs-selftest` is a development or lab check only; it has no admin equivalent.
  Keep the flag off on a production install, even for a short check: an Admin API
  key minted through `gen-hmac-key` meanwhile stays valid after the flag is off
  again. On a production install the supported view is the history from
  `GET /api/v1/admin/durable-jobs` above. Keep management port private as before.
  `run-charge` now means durable enqueue acceptance, not synchronous completion.
  Old rabbit-selftest/fanout debug endpoints are gone.
- To alert on jobs that wait too long and on dead charges, see [Monitoring](monitoring.md#jobs-charges-and-provider-metering).

`PROXCLOUD_DB_READ_URL` opens a separate max-two-connection read-only history pool.
Empty uses primary **for history only**. Configured-unavailable history returns
503 without affecting financial workers. Responses say `lagTolerant:true`, source,
observed DB time and optional WAL replay timestamp/seconds. This lag is not a bound
on data age (an idle primary may produce no WAL). No auth/security reads or replay
validation uses this handle. This setting does NOT deploy physical replicas.

## RabbitMQ migration — never drop an unknown backlog

1. Inventory the installed version, all replicas, producer schedule/debug callers,
   `PROXCLOUD_JOBS_RABBIT_FANOUT`, broker messages-ready/unacknowledged and consumers.
   Preserve broker volumes and export evidence. Do not uninstall the broker first.
2. Stop old timed/manual producers. Drain old consumers **before** upgrading them;
   retain exact ready/unacknowledged/consumer counts and billing watermarks/issued
   cycle evidence. Old payloads contain only profile/unit, no original timestamp;
   do NOT invent a timestamp or bulk-republish them as today's cycle.
3. Reconcile remaining legacy messages with authoritative schedule/log/bill evidence.
   If original cutoffs are unknown, hold the migration for operator review rather
   than promise an import. No automatic destructive drop or overlap backfill exists.
4. Stop old workers; confirm no mixed versions/engines remain. Upgrade all replicas
   with scheduler OFF, clear the retired fanout flag, keep correct primary DSN.
   `PROXCLOUD_JOBS_RABBIT_FANOUT=true` now fails startup with a drain/reconcile message;
   legacy Rabbit host/credentials alone are ignored with a secret-free warning.
5. Run isolated selftest/status, confirm primary-only claims and migration evidence;
   separately authorize enabling cron producers. Explicitly reconcile any old/new
   overlap or issued-month late work. Never run old Rabbit consumers alongside new
   PostgreSQL workers for a billing migration.
6. Remove default broker deployment dependencies in the deployment PR only after the
   drain/reconciliation attestation. Do not delete an existing queue/PVC just because
   the new application no longer connects to it. Rollback also requires stopping
   producers and reconciling accepted PostgreSQL jobs, not reverting to Rabbit blindly.

## Attempts, retention and vacuum

Attempts are 8 for billing, 3 for selftest, max20 at the store boundary; retries
use exponential backoff plus jitter, bounded below15m. Invalid payloads become dead
immediately; transient handler failure/crash exhausts to dead. Errors stored in the
queue are fixed safe classifications, not raw provider strings/credentials.

The [maintenance job](jobs-scheduling.md#maintenance-jobs) `jobCleanup` deletes **succeeded** charges and self-tests 24 hours
after they ended, every five minutes, with `Store.Prune` in batches of 500 until none is due. 1,000 billing profiles that
are charged each minute make 1.44 million rows a day, about 0.9 GB with their indexes; a busy 4-CPU PostgreSQL deleted 6,000
rows a second, against the 17 a second that arrive. Before v0.20.0 nothing called it, so the first runs after an upgrade delete
the whole history, more than a million rows each.

The same job deletes succeeded jobs of the other kinds 7 days after they ended, those of deleted projects too. What they did
stays in records of their own, and a missing row reads as an ended job. Updates of sandbox templates
(`templateupdate.sandbox/v1`) stay: the next update of an image looks at the finished job of the one before.
Dead letters, independent financial receipts and
replay audits are never automatically deleted. Deleting financial receipts while
allowing historical publication/replay loses dedupe protection; archive and reconcile
under a separate approved retention policy first. Unresolved dead billing jobs block
invoice issuance and must not be hidden by deleting evidence.

A claim takes an expired lease first, then the pending job that is due longest, each as the first free row of its
partial index (for `dbaas.image.rebuild/v1` a due rollout check comes before both).
Partial indexes cover pending schedule, running expiry, financial profile backlog
and succeeded/dead completion; unique `(kind,key)` covers publication. Monitor queue
age/counts, dead rows, `pg_stat_user_tables.n_dead_tup`, autovacuum/analyze times,
transaction duration and connection saturation. Keep autovacuum enabled; tune per
workload with the DBA. Bounded deletes generate WAL and do not shrink files immediately;
use normal VACUUM/ANALYZE scheduling. Do not use blocking VACUUM FULL on a live queue
without an outage plan. Job/receipt backup consistency is database consistency; queue
acceptance is not an off-site backup or synchronous-replication durability promise.

## Reproducible tests (only disposable local PostgreSQL)

Use a local Go toolchain that satisfies the `go.mod` minimum (1.27.3 or newer;
CI uses exactly 1.27.5). `GOTOOLCHAIN=local` makes an older toolchain fail
instead of silently downloading another one.

```sh
export GOTOOLCHAIN=local
export GOCACHE="$R/.claude/go-build"
go test ./internal/durablejobs ./internal/pgdoc ./internal/platform/billingjob ./internal/platform/chargefanout ./internal/platform/pricing ./internal/config ./cmd/api
go test -tags=integration ./test/integration -run 'TestDurable|TestPgdocOwned|TestPrimaryStartup' -count=1 -v
```

Real PostgreSQL tests exercise competing claimers, duplicate publishing, leases
and stale owner denial, expiry-mid-transaction rollback, crash recovery, poison
and audited replay, worker selftest/cancellation, transactional enqueue visibility,
whole-profile two-provider rollback, business-commit-before-ACK replay without
extra money/units, completed payload retention with retained receipt, provider-mode
backlog preservation, two actual DB transaction isolation, read-only startup,
monthly clocks/deletion delay across month boundaries and issued-cycle/invoice gates.
Physical streaming-replica topology is separate operator evidence, not simulated
by a read-only-session unit test or automatically deployed by this PR.
