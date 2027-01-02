# Holder operations: bounded observation and durable uncertainty

## Why a timeout cannot stand alone

Proxmox tasks continue after a request is cancelled or its task-status read fails.
An API worker can also lose its PostgreSQL connection while its Go callback keeps
running. PVE does not accept a fencing token. Therefore neither a session lock,
a renewed TTL nor a successful-looking empty VM config makes compensation safe.
Destroying an apparently empty carrier can delete a disk that lands a moment later.

The holder paths couple two mechanisms:

1. **Admission lease**: PostgreSQL `operationLease`, a fresh UUID owner, retained
   monotonic epoch, 90-second DB-clock lease renewed every20seconds. Renew, check,
   release and operation admission compare this exact acquisition. They lock a row
   in a short transaction and evaluate the DB clock *after* acquiring that lock.
   Each database call is bounded to5seconds; acquisition waits at most60seconds.
   Those who wait get the lease in the order they asked, also across API replicas: a try that finds it taken keeps a
   place in `operationLeaseQueue`, and nobody passes an earlier place. The wait is a row that the tries (four a second)
   keep alive, so it holds no database connection, and the place of a process that died ends after 5 seconds. When the
   60 seconds are over the answer is `409` "Other changes of this project's servers and volumes are still running. Try
   again in a minute", with `Retry-After: 60` for the customer. Nothing was changed then.
2. **Nonexpiring dispatch intent**: `pveHolderOperation`, unique unsettled operation
   per provider/project pool. `DISPATCHING` commits **before** the mutation request;
   the actual UPID is appended only after receiving and saving the response.
   Lease expiry never expires this row. A successor may take the lease but can
   only observe existing work, not POST it again or execute a new request. The one
   write it can make takes the operation's own change back
   ([below](#a-change-that-the-running-server-did-not-take)).

No external call runs inside a database transaction. No long-lived connection or
ShedLock extension is used. A failed renewal cancels local work and prohibits every
subsequent guarded mutation, including cleanup with `WithoutCancel`. Pending work
prevents release; if the process disappears, its lease expires but its intent stays.
This deliberately trades availability for safety.

## Observation budgets and outcomes

The additive `WaitTaskBounded` API distinguishes stopped-OK, stopped-failed and
uncertain. Only adapted holder config/create/power/move operations use the5minute
observation budget; shared-storage carrier migration uses15minutes. Node identity
and effect settlement is bounded to60seconds. These are observation budgets, not
PVE task kill deadlines. The service's `HolderBudgets` allows explicit operator
configuration/embedding overrides; the admin poll endpoint cannot extend them.

Generic `WaitTask` and heavy create/clone/import/backup/retype copy budgets remain
unchanged. Retype has a durable intent and keeps the existing caller-context wait.
Cancellation, timeout,403,404, lost POST response, malformed/null UPID or failed
UPID persistence leaves the project held. A refusal does not: Proxmox checks a request
before it starts a task, and answers a failed check with one of a fixed set of texts
(`syncRefusal` in the code: a disk in a snapshot, protection mode, a changed digest, no
quorum and so on). Such an answer settles the row as `REFUSED` at once. **No task is killed; no carrier, new
holder or legacy blank VM is destructively compensated.**

The 15-minute sync observes a project's open operation at its start, as the administrator's poll does, once its task has
ended (without a UPID: once the row is 15 minutes old). An operation whose API process died so settles by itself, and
the volume rows are read again in that sync. One that a request still waits for is left alone. While an operation is
open the project's servers are metered and billed; only its volume rows and address releases wait
([vm-inventory-safety.md](vm-inventory-safety.md#a-volume-operation-that-is-open)).

Recovery of a known UPID polls the task and never sends the operation again. Even a retry that successfully settles previous
work returns409 requesting a refresh; it never falls through to allocate/move a
second disk. Settling requires a stopped task and fresh node-scoped SMBIOS UUID,
positive pool membership, and operation-specific disk/config/power readback.
Holder-only proof readers require an actual pool object with the exact `poolid`
and an explicit nonnull `members` array with valid member identities. Missing/null
payloads, wrong pools, malformed members and missing/null protection/pending
inventories are unknown, never evidence of absence. Generic client convenience
readers keep their existing normalization semantics; they are not proof readers.
New holders send an unguessable SMBIOS UUID in their first CREATE. VMID reuse and
blankness are not identity. The normal pool-scoped Config.Options authorization
must admit that parameter; a refusal stays safe, not an automatic permission grant.

Tags are compared without order and letter case. Proxmox sorts them, drops duplicates and stores them in lower case
(datacenter option `tag-style`, by default alphabetical), so they do not read back as the text that was sent. From v0.4.0
to v0.19 the portal compared the text. On a default Proxmox the tags of a carrier, the empty VM that takes a disk on shared
storage to another node, then never matched, and the row of its config change stayed open. The next sync, volume action
or administrator's poll settles such a row as `SUCCEEDED` and sends nothing. The volume is still detached on its old VM:
attach it again. That attach makes a carrier of its own.

The carrier of the earlier attempt stays until the project is torn down: a stopped VM `pc-holder-<node>` with the tag
`pc-carrier` and no disk. It costs a VM ID and no money. An operator can delete it in Proxmox once the project has no open
operation and the VM has no disk.

Proxmox removes the logs of old tasks once a day and then answers `no such task` for them. A config change whose row is
at least 15 minutes old settles all the same when the node lists no running task for the VM: the VM's config, read back as
above, decides between `SUCCEEDED` and `FAILED`. Every other kind of operation stays held without its task.

A task that ends `WARNINGS: N` did its work, as Proxmox itself counts it. A delete that
could not free one disk settles as `SUCCEEDED`; the API log has `a task ended with
warnings` with the UPID, and the task's log in Proxmox names the disk that is left.

Delete settlement also accepts a precisely bound stopped-OK `qmdestroy` task
(node/type/exact VMID), previously read UUID and a positively authorized fresh
pool read omitting that VMID. Destroy removes pool-derived VM.Audit, so a subsequent
node-config403 alone is **not** deletion proof. Exact canonical node/VMID missing
config plus positive VM.Audit remains supported; a broad substring/cluster census
is never proof. External administrator races remain an operator trust boundary:
PVE has no external fencing token, and these guards do not serialize root actions.

Synchronous HA/rule/replication DELETEs used by retirement also commit intent before
dispatch; an acknowledged synchronous success plus fresh identity/effect readback
can settle in that original worker. A lost response has no UPID and stays held until
the proof below. Neither age nor an absent task history settles anything alone.

## A change that the running server did not take

Proxmox can end the task of a config change while the change itself waits for the VM's next stop. A guest that still
boots does not release a disk: the unplug waits about 15 seconds and the task fails. On a VM without disk hotplug the
task ends well. In both cases `/pending` lists the slot, and no read back proves anything while it does.

The outcome is known, because the task has ended. So the portal takes the change back, once per observation, with
`revert=<slot>` on the VM's config (what **Revert** does in the Proxmox console):

- only for a slot of this operation, and only when the pending change is its own: the deletion of the disk that the row
  recorded, the disk that the attach named, or a new disk of that VM on the storage that was asked for;
- only while the VM has the recorded SMBIOS UUID, and with the config's digest, so Proxmox refuses it after any other change.

Then the VM is read back. With every attached disk in its slot and every detached disk still there, the row settles as
`FAILED`, the lease is released and the customer gets a `409` that says to wait until the server has booted or to stop it.
Two cases leave a detached volume behind, never a lost one: a new disk stays on the server as an unused disk, and a disk
that was moved to another server is an unused disk of that server (the move settles as `SUCCEEDED`; the row of a volume with a stored identity follows).

A request does this, and so do the sync, the next volume action and the administrator's poll, so a row that an older
version left open ends by itself. If the revert cannot be proved, the row stays open, and the answer says what ends it:
stop the server, then try again. The API log has `a running server did not take a volume change` with the operation ID.

After a failed unplug the guest may have lost the disk already although the config has it. A second detach, or a
restart of the server, puts both in line. A server's public network card is taken back in the same way
(`SetLiveConfig`), without a journal row.

Tests only: not run on a lab.

## A server that is on another node now

The node of a protected server can die during a volume change. HA then starts the server on another node, and it stays
there when the first node returns. An operation can also outlive its API process while somebody moves the server in
Proxmox.

Recovery (the sync, the next volume action, the administrator's poll) therefore reads the server on the node where the
project's pool lists it, once the recorded task has ended, or, without a UPID, once the recorded node lists no running task
for the VM. The same holds for the target server of a move. What has to match stays the same: the recorded SMBIOS UUID and
the recorded disks. A type change whose node died before the new disk was in the config settles as `FAILED`, and the volume
is where it was. If the config has the new disk already, it settles as `SUCCEEDED` for a volume with a stored identity, and
the volume's row follows. The request that started an operation still accepts only the node that it wrote to.

Three cases stay held:

- **The recorded node is still off.** Nobody can say that its task has ended. Start the node and let it join the cluster
  again; the next sync then settles the operation. If the node never comes back, only the journal review by an operator
  ends it ([below](#administrator-status-and-poll-only-recovery)).
- **The operation is a delete or a migration.** Its proof is about the recorded nodes. After a look at the task in Proxmox,
  migrate the VM back to the node in the operation's `source` (`qm migrate <vmid> <node>`, for a VM under HA
  `ha-manager migrate vm:<vmid> <node>`), then poll the operation.
- **The disks are not the recorded ones.** Compare the VM's config with the operation's `source.disks`.

Tests only: not run on a lab.

## Operations without a UPID

A row without a UPID is a lost answer, or a refusal that an older version did not
recognize. The 15-minute sync, the next volume action of the project or the administrator's poll settles
it as `REFUSED` when all of this is true:

- the row is at least 15 minutes old, so no request can still be on its way;
- the node lists no running task for the VM (an unreadable list is not an empty one);
- the VM, and the target VM of a move, read back on the nodes where the project's
  pool lists them, unlocked, with the same SMBIOS UUID and exactly the disks the row recorded. For a
  create, the pool has no VM of that number, or another VM has it.

The action that finds the row still answers 409 and asks for a refresh; nothing is sent
again. If a disk did change, the row stays held for an operator.

## Covered entrypoints and boundaries

- Detached create; holder/carrier create/config; volume add, extend, detach,
  attach/reassign, keep, delete and retype; empty-holder cleanup.
- `KeepServerVolumes` admits **before** reading disks, even an initially empty VM.
- `RetireServer` admits before protection removal, stop or backup deletion; nested
  helpers retain the same session. Its protection mutations use the intent adapters.
- `DeleteServer` admits before destructive work; direct holder deletion through a
  server action is refused. Teardown explicitly permits holders under the same fence.
- `DeleteProjectBackups` admits before the project's backup-delete precursor;
  `TeardownProjectPool` independently admits before any pool-member stop/delete.
- The sync's blank cleanup admits but never auto-destroys legacy blank VMs. Their
  age/config is insufficient to exclude an unknown CREATE. Inspect them manually.
- Production project, admin and sync factories all receive the durable store.
  Standalone tools and old unit-test fixtures may omit it and retain legacy behavior;
  do not construct an unfenced factory in an HTTP deployment.

This is not a generic PVE operation engine. Seed/NoCloud journals, import/backup
workers, scheduler locks, inventory/DNS behavior and ordinary heavy task waits are
not migrated. Out-of-band low-level client calls and external administrators are
not fenced by this holder protocol. Concurrent portal operations on a server outside
these holder/delete entrypoints are not a generalized per-server operation lock.

## Administrator status and poll-only recovery

A volume copy holds the volume inventory on its provider. Network sync and isolation repair can continue when the SDN
inventory can be verified. The project's other locations reconcile independently. The services sync logs
`alert=pve_holder_operation_stale` for an operation that is still open after three hours. Use the project, provider, and
operation ID in that alert to inspect it; age alone does not settle it.

Read status first (requires `admin:service:read`):

```text
GET /api/v1/admin/service/{provider}/holder-operations/{project}
```

The response is payload-free journal evidence (`pending`, `operatorHold`), including
operation ID, UUID owner/epoch, expected nodes/VM identities, disk/config fingerprints,
state and UPID when known. It contains no seed content, credentials or task logs.

To observe **that exact operation**, requires `admin:service:manage`:

```text
POST /api/v1/admin/service/{provider}/holder-operations/{project}/poll?operationId={id}
```

This never sends the operation again. It can take back a change of the operation that is still pending
([above](#a-change-that-the-running-server-did-not-take)). A stale operation ID requires another status
read. Known task still running/unreadable or insufficient readback remains held (a config change whose task log Proxmox
has removed is read back, see [above](#observation-budgets-and-outcomes)).
A row without a UPID settles only by the proof in
[Operations without a UPID](#operations-without-a-upid). There is **no force-clear API**.

For a hold without a UPID that this proof does not settle, or one whose node never comes back, retire the original API worker (all replicas that could
still dispatch that acquisition), inspect PVE task history on the exact nodes and
verify UUIDs/disk ownership/effects. Preserve the journal and database backup. An
operator with direct database authority may resolve only after documenting positive
proof and independently reviewing the exact operation; absence/elapsed TTL/blank VM
is not proof. When proof cannot be obtained, keep the project held and escalate.
Do not delete the journal row or invent a UPID to make a retry succeed. A future
proof-bearing administrative resolution workflow is deliberately not part of R1.

## Regression evidence

Scoped Go1.25 tests include fake PVE running/failed403404, lost/empty/malformed
responses, failed UPID save, VMID/UUID mismatch, recovery without resubmission,
normal disk effects and cleanup no-destroy assertions; deterministic logical time
passes10minutes while renewal continues and verifies cancellation/goroutine exit.
Real PostgreSQL tests use two concurrent owners, retained epoch/UUID CAS,
crash-after-intent across TTL, exactly-once **settlement** (not external dispatch),
observed row-lock waits past expiry and termination of the actual blocked reply-save
backend. Database partition is modeled by a cancelled save and backend termination;
no claim is made that a live cloud/PG network partition was injected.

Lab destructive/node-failure drills are not part of these tests. The main operator
runs one small non-GPU VM lifecycle only after existing seed fixtures are gone and
after independent review/full gates; never kill a shared lab node to test this code.
