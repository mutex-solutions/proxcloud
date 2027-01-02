# VM inventory safety and repair

## What changed and why

PVE filters both `/cluster/resources` and pool members by the configured token's
visibility. A nonempty partial page is no safer than `200 []`. Pool.Audit can
survive a VM purge while VM.Audit disappears;403 then means unknown, not absent.
The checks that list the VMs and then read each one (the addresses in use, the GPUs, the
users of a network or a security group) list again after a 403 or a 404
(`pve.Client.ReadListed`): Proxmox takes a VM out of its pool while it destroys it. A VM
that is no longer listed is left out; one that is still listed and answers 403 again stops
the check, and the portal's log names the VM and the missing right.
The delete of a security group (`Service.vmsNaming`) is stricter: after either answer it looks
at the whole cluster again, up to 5 times, and refuses when a VM stays in the list and cannot
be read, as that VM may be on its way to another node.
Full and sampled SERVER/VOLUME/IMAGE reconciliation now share a pre-write proof.
Ordinary positively listed members require current configuration, pending state,
SMBIOS UUID, matching pool/node/type and complete usable payloads. An empty type
with no cache is a no-op, not a reason to demand a global reader.

Unknown/partial/malformed/offline/migration/restore/permission results keep exact
cache rows, IDs, timestamps and history. One failure stops that scope before any
cache mutation and suppresses dependent destructive work. Protection projection
is read-only; automatic healing is deferred until project proof succeeds.
CSI-owned volume rows remain gateway-owned; moving/carrier and unresolved durable
holder/seed intent never become deletion authority. A malformed or missing guest-agent
result is unknown, not an empty address set: cached dynamic addresses remain exact,
including legacy rows that have not learned UUID yet. Template flags, when present,
must be numeric0 or1 before any SERVER/IMAGE classification decision. Legacy SERVER rows learn UUID
from a full strict mapping before sampled enrichment can be carried forward.

The proof is for reconciliation, which archives rows. After its own change the portal also adds and updates the volume
rows of the one VM it changed, from a read of that VM alone: the VM has to be in the project's pool, readable and not
locked by an operation that changes its disks. Such a write never archives a row, and the state of other VMs does not
matter to it.

## A VM that cannot be asked

"A malformed or missing guest-agent result is unknown" is about a VM that runs: its agent was asked and did not give
a usable answer, so the addresses only the agent knows stay in the row, and the project's SERVER scope waits. Two
cases are not unknown, and were treated as if they were until v0.11.0-rc.1:

- **A VM that Proxmox reports stopped or paused** has no agent to ask. Its addresses are the ones in its
  configuration, and its row holds those, as it does after a stop through the portal. Before, a VM stopped by its own
  guest, by an operator or by a node's restart, whose row held one address the agent had reported (a container
  bridge, a second address), kept its project unproved at every sync until someone started it.
  On a lab (v0.11.0-rc.2) this held for a stopped VM. A paused VM was still refused one step earlier in v0.11.0:
  Proxmox lists it with the status `paused`, which the inventory's VM page took for an unknown state, so its project
  stayed unproved for as long as the pause lasted, also for a project the operator suspended. From v0.11.1 the page
  takes `running`, `stopped` and `paused` (`inventoryVMPage`), and the row of a paused VM reads `PAUSED`; a Proxmox
  that lists a paused VM as `running` is told apart by the VM's own status, as before. Tests only: not run on a lab.
- **A load balancer's appliance** (tag `pc-lb-<id>`) is never asked for addresses: a pair's public addresses move
  between its two VMs and belong to the balancer. Its row is its configuration. A row that cached a balancer's address
  is rewritten by the next services sync, in whatever state the VM is.

## A VM that is locked

A lock in a VM's config says that a task is at work on it, and the proof used to refuse every one of them: during a
create, clone, restore, rollback, migration or disk move the config may be half written, or be replaced by one with
another SMBIOS UUID, other disks or another node. A backup and a snapshot (locks `backup`, `snapshot` and
`snapshot-delete`) only read the VM's current config, so its UUID, name, tags, node and size are proved as for an
unlocked VM: from the page, the pool and the config, which must carry the same lock, before and after.

- **The per-minute sampler** accepts these three locks. It writes SERVER, IMAGE and FLOATING_IP rows only. A stopped VM
  that Proxmox starts for its backup without running the guest (`prelaunch`) stays `SHUTOFF`. A row that has not
  learned its VM's UUID yet still waits: it needs the full read. (That is a server in its first minute: the next
  sample or sync without a lock writes the UUID.)
- **The 15-minute sync** still waits for the lock to go. It also reads the VM's snapshots and disks, and a
  snapshot being taken or removed is in that list before it is there or after it is gone. The disks of a VM that is
  gone, or whose number another VM has, do not wait for it: the sampler proves that by the rule of a retired row
  (below) and archives their rows. It takes nothing from the locked VM's list of disks.
- **The release of an address** reads every VM of the cluster. A VM of another project under one of the three locks is read
  like an unlocked one. Any other lock refuses, and so does any lock on a VM of the project itself.
- **The removal of a start-up CD or of an installer ISO** reads every VM too, and treats the locks in the same way.

### A lock that nobody holds

Proxmox takes the lock away at the end of the task. A task that dies with its node or its worker leaves it, and the API gives
the portal no way to remove it. Every start, backup, snapshot, resize and delete of the server is then refused.

The sampler looks at each locked VM that its token sees, also one in no pool, such as a clone that was cut off. The lock
counts as left behind when for 5 minutes every sample has found that:

- the VM's node is online and lists no task at work that can hold the lock: none of the VM, no backup job of several VMs,
  and for the lock `clone` no clone on that node. An open console is listed as a task too and does not count. This needs
  `Sys.Audit` on the node, which the default grants have. Without it Proxmox hides the tasks of others, and no lock is ever
  called left behind;
- the VM still has the same lock after that.

A VM that was suspended to disk (`suspended`) is not meant. The operator then sees the VM, its project, node and lock on the
provider's page (`leftLocks` of `GET /api/v1/admin/service/{id}`), one error line with `alert=pve_lock_left`, the audit
event `VM_LOCK_LEFT` and the alert [ProxCloudServerLocked](monitoring.md#proxcloudserverlocked). The customer's next action
answers 409, says what was cut off and to contact support, and no longer asks to try again.
The VM stays named until a sample sees it without that lock (`VM_LOCK_GONE`); a task that starts later does not end it.

The portal unlocks nothing. Look at the VM in Proxmox first, then run `qm unlock <vmid>` on its node:

| Lock | What may be left |
|---|---|
| `backup` | Nothing in the VM. An unfinished archive on the backup storage. |
| `snapshot`, `snapshot-delete` | A snapshot that is not complete. The customer sees it as incomplete, is not billed for it and can delete it. |
| `rollback` | Disks of which some are the snapshot's and some are not. Repeat the rollback or restore a backup before the server starts. |
| `clone`, `create` | A VM that was never finished, often without a disk. Remove it if nothing uses it. |
| `migrate` | A VM whose disks may be on two nodes. Check where they are first. |

Which locks Proxmox removes by itself when a node starts or when HA moves a VM was not measured.

Tests only: not run on a lab. How a project that waits is billed: [billing.md](billing.md#metering-staleness).

## A start-up CD write without a known end

A write of a server's start-up CD, or its removal, that has no recorded end holds the SERVER, VOLUME and IMAGE rows of that
VM, and with them its project on that provider. The warning reads `unresolved seed mutation` and names the seed journal. The
sync ends it once Proxmox shows how the task ended. A lost answer needs an operator:
[server-seed-safety.md](server-seed-safety.md#operator-status-and-recovery).

Only the VM with the SMBIOS UUID in the journal waits. Before v0.20.0 the entry of a deleted server also held the next
server that got its number, often another customer's. An entry without a UUID still does.

## A volume operation that is open

A type change, attach, detach, extend, delete or create of a volume, a server resize that grows the disk and a server's
delete are journaled ([holder-operation-fencing.md](holder-operation-fencing.md)). While one is open it is not known
where a disk is, so the project's VOLUME rows wait, and no address is released. Its servers and images do not wait: they
are read as always, and the project is billed. The per-minute sampler goes on through a copy that takes hours.

The 15-minute sync observes an open operation at its start and settles it once its task has ended, so one that an API
process left behind when it died does not wait for somebody's next action. It never sends the operation again; a change
that a running server did not take is taken back
([holder-operation-fencing.md](holder-operation-fencing.md#a-change-that-the-running-server-did-not-take)). While the
operation is open, the sync stops at the project's volumes, with what the table below names.

A holder VM that the API created and did not get to name before it died (`VM <vmid>`, no tag, no disk) does not hold the
project either. It stays in the pool; remove it by hand after a look at its configuration.

Tests only: not run on a lab.

## What an unproved inventory holds back

One project's failed proof holds back what is decided from an absence in that project's inventory, and nothing else:

| Held back in that run | Why |
|---|---|
| The project's own SERVER, VOLUME, IMAGE, NETWORK, SECURITY_GROUP and FLOATING_IP rows after the type that failed | each write is decided against the proved list |
| The project's isolation ACCEPTs, the repair of its servers' address filters, protection healing, blank-VM removal and address release | they are written from those rows, or from the servers that were proved, and some of them delete |
| The provider's seed sweep | it removes the seed of a server whose row is gone |
| The sandbox pass's sweep of old firewall generations | it deletes the generations no worker it lists refers to |

Everything else the services sync does for the provider runs: **every other project's sync** (each proves its own pool
before it writes), the load balancer pass, the provider's isolation DROPs, the worker firewalls of Kubernetes
clusters, start at boot, and the fencing of sandbox workers. None of them reads the rows a failed proof kept: each
asks Proxmox itself and acts on the portal's own records, and none removes anything because a VM is missing from a
list. The load balancer pass starts a stopped appliance and loads a config again, and a tenant's change or a cluster's
controller runs the same apply at any time without asking the sync. Until v0.11.0-rc.1 the first failed project
stopped the sync of every project after it and all of these passes, at every run: one stopped appliance froze the
isolation rules and worker firewalls of every tenant of the provider.

The load balancer pass acts on one absence, an appliance missing from the VM list, and proves it itself the way a
row's retirement is proved below: the appliance is gone only when its VMID is free in the whole cluster. One the
token merely cannot see reads `down`, "the platform cannot see its VM" (a single appliance: `DOWN`, "The platform
cannot see the load balancer's VM, and changes nothing until it can"), nothing is pushed to it, and the row never
says to delete or replace a balancer for it. A delete of such a balancer, or a replace of its appliances, answers 409 and changes nothing. A member's
server the pass cannot see is marked `missing` and left out of the config until it is seen again, as on a tenant's own change in that state; the row keeps the member.

## Proving real retirement

A would-disappear decision (a cached row whose VM is not in the project pool any
more) requires that **no guest in the whole cluster holds the row's VMID**:
`GET /cluster/nextid?vmid=<id>` with the same configured provider credential.
Only the answer Proxmox gives for a free id counts, a 2xx whose `data` is that
id; null, an empty body or another value keeps the row, like any refusal other
than the held-id answer: `VM <id> already exists`, or `guest ID <id> is already in use` from pve-manager
9.2.30.
Proxmox answers it from the cluster's guest list for any authenticated user,
whatever the token may audit. It needs no grant and a filtered page cannot fool
it: a VM that was moved out of the project pool, is hidden by an ACL, or sits in
a pool the token has `NoAccess` on still holds its VMID, and its row stays. One
held VMID also counts as gone: the token reads the VM that holds it, in another
pool, and its SMBIOS UUID is not the row's. Proxmox hands out the lowest free
VMID, so a VM of another project takes the number of a deleted one. A
changed-identity decision (the same VMID in the project pool under another SMBIOS
UUID, a server that became a template, a disk gone from a current config) rests
on the VM the token read itself. Both also need Sys.Audit on `/` (independent
cluster membership), every member online and the cluster quorate, and stable
bracketed pool, VM and configuration reads; the VMID is asked again after them.
The bracket is the project's own pool and every VMID the decision rests on, in
whatever pool: a VM of another project that holds the number must be on both
pages alike, and its configuration is read again, not taken from what the pass
has read. The release of an address brackets every VM of the cluster, on every
page it reads. A disk whose row names another SMBIOS UUID than the VM that has
the number now is the old VM's: its row is retired, though the new VM has a disk
of the same name.

Until v0.8.0 both decisions asked for a view of every guest instead: Sys.Audit
on `/access` (the full ACL tree), propagated VM.Audit on `/vms`, `/pool` and
every ACL path below them. The documented grants
([proxmox-permissions.md](proxmox-permissions.md)) have no ACL on `/vms` or
`/access` and `NoAccess` on the fenced pools, so the proof failed at every sync
and no SERVER or VOLUME row was ever retired: a deleted cluster's worker stayed
ACTIVE in the project and counted against its quota (lab finding F60). That
proof is kept for the address release below only, where another guest's NIC
matters, and there it still never passes on the documented grants.

A project pool that does not exist counts as a pool without members, if Proxmox names that very pool as missing. This is the
case after a [restore of an older database](portal-database-backup.md#what-was-deleted-after-the-backup) for a project that was
deleted since. The missing pool proves nothing by itself: each row still needs the free VMID or the other UUID. Any
other failed read of the pool, such as a `403` or a bare `404`, keeps the rows. The same goes for a cluster that was built anew: its
VMIDs are free and its pools are missing, so keep the portal's job scheduler off until the VMs are back.

A held VMID keeps the row, and the warning says which:

- `VM exists outside the expected pool`: the token sees the guest in another
  pool, and it has the row's SMBIOS UUID (the VM itself, moved), or the UUID of
  one of the two is unknown (a row from before UUIDs were stored, a locked
  config). Move the VM back, or reconcile its owner by hand. A `VOLUME`
  row with this warning whose VM nobody moved is a row written before v0.14.1
  onto a reused VM number: see [billing.md](billing.md#volume-rows-that-hold-another-projects-disk-from-older-releases).
- `a guest this token cannot see holds the VMID`, with the path: `/pool/<pool>`
  when the token cannot show propagated VM.Audit on the project pool (repair
  that grant), else `/vms/<id>`: the VM was moved out of the token's pools or
  hidden by an ACL, or a guest outside them took the number (on a
  managed-services install, a machine of the platform).

In the last case the token cannot tell its own VM from a foreign one, so the row
stays, and one such row stops that project's SERVER sync and what follows it
(volumes, networks, isolation rules) on that provider, until the token sees the guest
that holds the number or that guest is gone. Other locations prove their own inventory.
During an open holder operation, the sync can still refresh network rows and isolation
if it proves the SDN inventory independently. It does not resume VM-dependent cleanup.
[A VM the portal cannot see](#a-vm-the-portal-cannot-see) has what to do.

A pool that names a VM which the VM list lacks stops the project in the same way.
The warning, and the reason in `meteringWaits`, name the pool and the numbers:
`pool pc-p1 contains a VM missing from the page: 101, 102`.

No new grants are installed. A root/seed-reader result cannot substitute for the
configured credential. Native explicit DELETE continues its existing positive
owned-task retirement path for a VM that the token sees.

## A delete needs the same proof

From v0.20.0 no delete takes a VM that the token does not list for one that is gone.
Before anything is changed or given back, the VM must be proved gone by the rule
above: its number is free in the whole cluster, or another guest has it. Until then
the row, its bill, addresses, volumes, firewall groups and quota stay:

| Action | While the VM is hidden from the token |
|---|---|
| Delete of a server, also repeated or with `ifNoBackups` | `409`: the platform cannot see the VM, with its number |
| Any other action that needs the VM: volumes, images, power, rebuild | `409`, nothing is changed |
| Delete of a network or a security group | `409`, also if the VM does not use it: the token cannot tell |
| Delete of a load balancer | `409`, also if only one VM of a pair is hidden |
| **Replace appliances** of a load balancer | `409`, also if only one VM of the pair is hidden. If a VM gets hidden while the replace runs, the replace stops with the reason in `replaceFault` |
| Deletion of a project | the project stays `DELETE_IN_PROGRESS` and the job tries again; nothing of that provider is removed. The reason, with the VM number, is in the project's `provisionFailures` ([api.md](api.md)) |

A VM that somebody destroyed in Proxmox leaves a free number, so its server can be
deleted at once, with the documented grants. If the number cannot be asked because
Proxmox does not answer, the delete fails as for any other outage and can be
repeated.

If the number went to another VM that the token sees in another pool, the delete of the
old server answers `404`. The next sync retires that row by the UUID.

## Orphan allocation safety and limits

A failed server create can leave a private address even if the VM was destroyed. The create job checks
on retry, and the full sync checks allocations older than the build grace period (25 minutes). They release
only the `net0` allocation tied to that create's row and VM number, after proving the original VM gone.
The sync can use the archived error row if the customer deleted it. A missing VM in the list alone is not proof.

For other orphan allocations, cleanup runs **after** successful SERVER and IMAGE reconciliation. A fresh complete
VM absence proof also scans every visible global VM/template current+pending
configuration for allocation references. LXC, offline/locked/unreadable config,
unknown durable operations, or **any other guest NIC** veto automatic release:
static in-guest addressing cannot be disproved from an IP configuration page.
UUID reuse, BeforeRow allocations and allocations without an original cached
server snapshot remain held for manual reconciliation.
An address that an app has on record is never released here: a DNS record can still point at it. It goes with the
app's delete.

A short primary PostgreSQL transaction then takes the same allocation lock as
allocation, checks that no new cache generation appeared, checks the exact full-row
archive receipt and row-locks/compares **all** allocation JSON before deleting its
exact ID. No provider I/O runs inside this transaction. Native/legacy histories
without the optional receipt never authorize automatic release. An allocation or
server mutation with an unchanged updatedAt also invalidates old evidence.

This conservative automatic branch still asks for the view of every guest
(Sys.Audit on `/access`, propagated VM.Audit on `/vms`, `/pool` and every ACL
path below them), which the documented grants do not have: on them the address
of a retired server is kept until an operator releases it. It converges only when full authority, no other
potential NIC user and exact archive/allocation evidence exist. On a populated
cluster operators should expect retained addresses, not assume global absence of
one VM is IP non-use. Finite read proofs do not fence external PVE administrators;
there is no distributed PVE CAS claim.

The addresses of a server that the portal itself deletes need none of this proof. They are marked (`vmGone`) right after
the destroy and then go back to the pool. When that fails, for example because Proxmox does not answer, the minute
sample tries the marked ones again, and so does the next gateway server of the network. The log then has a line
`trying again with the next sample`, and nothing has to be done by hand. A marked address is given to nobody, is not
billed, and does not belong to a new server that gets the same number.

If the database refuses the mark and the address cannot go either, the delete answers an error and the server stays in the
list. The portal goes on trying to write the mark for an hour. Only when its process ends before that does the server
have to be deleted again. A new server that gets the same number before the mark is written gets a public address of its
own, because an allocation names the server it was made for. One of an older version names none: the new server goes on
with it when a public network is attached. The allocation then starts anew, and the late mark leaves it alone.

An address that an app has on record is never marked. It stays the app's, and the delete of the app frees it.

An ISO file that cannot be taken off the deleted server's record also makes the delete answer an error. The addresses go
all the same.

## Addresses that the sync claims

The table of addresses (`pvePublicIp`) can be older than the VMs, after a [restore of an older
database](portal-database-backup.md#after-a-restore-of-an-older-database). So a full sync, once a project's server
inventory is proved, writes an allocation for every address that a server's configuration shows and the table does not
have: the private address in a network without DHCP, the public one if the provider's public network offers it, and
for a load balancer pair the address in the ip filter of its public NIC. The reserved addresses of a Kubernetes
cluster come from its Argo CD Application. The VM is read once more after the write, and an address that has left it
meanwhile is given back. So is a public address that the ip filter of its card does not allow: an attach writes both, so
such a configuration is that of an old snapshot, and the server keeps the allocation it has. Nothing is claimed for a
server whose restore is not settled: the backup brought its address and its filter, and the settlement checks them against
the allocations. An allocation of the same
server and NIC that names another address and is older than an hour goes. The quota is not asked.

An allocation also asks Proxmox first: an address on a VM is skipped, whoever the VM belongs to. When the list of VMs
or the configuration of a VM on an online node cannot be read, the request is refused and nothing is allocated.
A node that does not answer within 10 seconds is the exception, also when the cluster still lists it as online: its VMs
are left out with a warning in the log.

### An address that two servers claim

If the table gives the address to somebody else, the sync changes nothing, on either server or in the table. It
writes one `ERROR` line with `alert=pve_address_conflict` and one audit event `ADDRESS_CONFLICT` on the provider,
with both servers and projects. They come once for each API replica while the conflict lasts, and again after a restart.
An address that is held for its [old reverse name](cloud-integration.md#reverse-names-of-released-addresses) is no conflict: the
sync claims it once the hold has ended.

1. Look at both VMs in Proxmox. If only the one named in `server` has the address, the allocation is a leftover: the
   holder gave the address back after the backup. If the holder is a server, detach its public network in the portal,
   which frees the address, and run the sync again. If the holder does not exist any more, nothing has to be
   done: the address stays held, and nobody else gets it.
2. If both have it, one of them has to change. Agree with its customer, detach its public network and attach it
   again: it gets another address. Then run the sync again.

## Operator repair

1. Inspect the warning's provider/project/type and preserve its cache/history/IP
   allocation; do not purge rows, backdate grace or clear encrypted user data.
   One exception: a `VOLUME` row that the list query of
   [billing.md](billing.md#volume-rows-that-hold-another-projects-disk-from-older-releases)
   returns is removed with the delete query given there, and what that query
   returns is kept, since no history record is written.
2. Read effective rights **as that exact token**, including user/token intersections
   and more-specific NoAccess ACLs. Pool membership omissions alone are not proof.
3. Restore only the permissions the owner explicitly intended, or keep the narrow
   token and reconcile the exact deleted object/address manually using positive
   owned-task and global current/pending configuration evidence. Do not silently
   assign a global auditor or use a second root token.
4. Resolve durable holder/seed/migration intent before retries. Re-run sync with a
   fresh invocation; failure state is invocation-local. A recovered known refresh
   preserves existing row IDs rather than resurrecting guessed deletions.

### A VM the portal cannot see

A `409` that says the platform cannot see the VM, a `provisionFailures` entry or a sync warning names a VM number. Look
at that VMID in Proxmox as an administrator:

- **It is the customer's VM, in the project's pool.** An ACL hides it, for example `NoAccess` for the portal's token on
  `/vms/<id>`. Remove that ACL. The next sync and the delete then work as usual.
- **It is the customer's VM, in another pool or in none.** Move it back to the project's pool.
- **It is another guest that got the number of a deleted VM.** Give the portal's token `VM.Audit` on `/vms/<id>` for that
  one guest and run a sync. It sees another SMBIOS UUID and retires the old row. Remove the ACL afterwards. If
  the row has no `data.pveUUID`, there is nothing to compare: the row waits until the number is free. Do not give the token
  `VM.Audit` on `/vms` itself, and do not remove a fence ACL of a pool.

Tested against a fake Proxmox API with PostgreSQL. Not run on a lab.

### A volume row left marked as moving

A VOLUME warning that contains `resource move is unresolved` names a row, by its volid, that carries a move mark
(`movingSince`). A retype, an attach to another server and a server's delete that keeps its volumes set it while the
disk changes volid, and clear it when they end ([cloud-integration.md](cloud-integration.md), Move marks). While it
is set the project is unproved at every sync, with everything the table under "What an unproved inventory holds
back" names. The mark of a move that runs goes with the move. A mark can also be left behind: by an API process that
died, or by a server's delete that could not clear it, after its follow and again when it returned (the database
refused or could not be reached; the API log has `pve delete: clear the move mark`, with the volume and the error, once
for each try that failed).

**The sync ends a mark that was left behind**, never by its age alone. All of this must be true:

- the mark is 3 hours old (`MoveKeepFor`; until then a retype or an attach of that volume answers 409);
- the project has no open volume operation, and no request holds its volumes at that moment;
- every node of the cluster is online, and none runs a task on the volume's VM or on a holder of the project;
- the project's disks can be listed.

The row then follows its disk, with its id, name and dates, if the operation journal proves where the disk went. If it
does not, or the disk has a row there already, only the mark goes, and the same sync decides as for every other row: it
keeps the row of a disk that is where the row says, and archives the row of one that is gone. The API log has `ended the
move mark of a volume that nothing moves any more`. When something is missing, the log says at every sync
`a volume's move mark is not ended`, with the reason: bring the node back, or wait for the task. The steps below are for
a mark that stays all the same, for example because a node is gone for good.

A row with a `uid` ([pve-volume-identity.md](pve-volume-identity.md)) is not part of this: its mark ends with its operation.

Check first, and change nothing before both are answered:

1. **Is a move of that volume running?** A retype copies for as long as the disk needs, and a server's delete can
   wait minutes for a replica to go. Look in Proxmox for a running task on the VM the row names
   (`data.volume.vmid`) and on the project's holder VM (tag `pc-holder`), and for an unsettled holder operation of
   the project (`pveHolderOperation`, [holder-operation-fencing.md](holder-operation-fencing.md)). The platform
   takes a mark younger than 3 hours for a running move's; do the same.
2. **Where is the disk?** Under the row's volid on the VM the row names (the move never started, or failed); in the
   same slot on another storage (a retype that ended); on another server (an attach) or as `unusedN` on the holder
   (a server's delete), under a new volid; or nowhere.

Then, in this order:

- **The volume's server exists.** Repeat the action through the API once the mark is 3 hours old. An attach of that
  volume to another server marks it anew and clears the mark when it ends, whether or not the disk moves. A retype
  does the same only if it starts: one that is refused before it marks (an unknown volume type or one not offered on
  the volume's node, a boot disk on a type that takes none, a server that cannot be read or that has a snapshot)
  leaves the mark where it is. The server's delete takes the mark over just before it retires the server, and
  clears it when it ends, failed or not: the row follows the disk, or is archived with the server's rows when the
  disk had moved before. A delete repeated earlier leaves the mark alone and ends it only by succeeding, which
  archives the row with the server's.
- **The server is gone and its row with it** (a delete that died after the destroy; the next sync archived the
  server's row, so nothing is left to delete). Once the mark is 3 hours old, an attach of the marked volume row to
  another server of the project answers an error and clears the mark. A retype (404, there is no server) and the
  row's own delete (the disk is not found) leave it.
- **Neither is possible.** Remove the mark from that one row, on the condition that it is still the mark that was
  read, and change nothing else: the row, its id, its dates and its data stay (item 1 of Operator repair).

  ```sql
  UPDATE "cloudResource" SET doc = doc - 'movingSince'
  WHERE id = '<row id>' AND doc->>'movingSince' = '<the value read>';
  ```

After any of these the next sync decides from a proved inventory, as for every other row (Proving real retirement):
a row whose volid is gone is archived, and the disk under its new volid has or gets a row of its own, with a new id.
A row whose disk is where it says stays.

Run against a fake Proxmox API with PostgreSQL. Not verified on a lab.

### Volumes held after a restore

A VOLUME warning with `resource move is unresolved` can also name a row with `restoringSince`. A restore of a backup sets it
on the server's volumes, because Proxmox can give the restored disks each other's names. The API log has
a line with `a restore is not settled`, the project and the server. The sync and the next action on the server or its
volumes settle it by themselves as soon as Proxmox shows how the restore ended. The server's record can stay after its volume
rows are settled if its security groups, outbound policy or protection tags still need repair. Sync retries that repair before any automatic
restart. An accepted stop cancels the restart, not the repair. Volume rows can stay held when the end cannot be established
or the rows cannot be matched safely:

- The server had disks but no `vmgenid` before the restore, or the backup has none, and nobody saw the task end.
- The disks of the server were changed in Proxmox after the restore.
- A restored disk's name belongs to a row of another project.
- The server's row is gone. The log line above is then missing.

Do not remove the mark alone: the next sync would match the rows by name, and a volume's name could then stand on another
volume's data. Read the record first. `rows` says for each volume row the slot that its data has in the backup, and `disks`
the names from before:

```sql
SELECT id, doc->>'externalId', doc->'volumeRestore' FROM "cloudResource" WHERE doc->'volumeRestore' IS NOT NULL;
```

If the record has `end` and no `rows`, disk settlement already ran: do not remove the record to bypass the settings repair.
`end` 1 with `rows` is a restore that succeeded and whose disks the portal has not read yet, which the next sync does. `end` 3 is
a restore that failed after it freed the disks. The record then keeps the security groups for the next restore, which the
customer has to start, and a start of the server is refused until then.
For an unresolved disk outcome, look at the server's last `qmrestore` task and its config in Proxmox:

- **The restore never changed the server** (the task failed at its start, the config has the old disks). Remove `restoringSince`
  from the rows named in `rows`.
- **The restore succeeded.** For each row set `externalId` to the volume that the config has in the row's slot, and
  `data.volume.slot` to that slot. Remove `restoringSince`. If another row of the project, not named in `rows`, already has that
  `externalId`, delete it: a sync made it for the restored disk. A row with an empty slot has no data any more.
- **Anything else.** Leave the rows held. No data is at risk: changes of these volumes are refused, and the project's volumes
  are not synced.

Change all rows of the server and remove `volumeRestore` from the server's row in one transaction, while no sync runs.

### Volumes held after a move

Proxmox renames local disks when a server moves to another node. The portal then finds each volume by its slot and size. If that
is not certain, changes of the server's volumes answer `409`, their rows stay as they were and are billed, and the other servers
of the project are not affected. The API log has `the volumes of a moved server are held` with the reason, for each volume its
row id, slot, size and former node (`volumes`), and what the server has now (`disks`). The reasons:

- Disks were put in other slots, detached or replaced in Proxmox shortly before the move, before a sync saw it.
- The server was moved away and back between two syncs, and disks of the same size have changed names.
- A volume was being moved by the portal when the server was moved in Proxmox. This ends by itself.
- The storage did not tell the size of a detached disk, or the task list of the node could not be read. This ends by itself.

Find in the server which data each disk holds. In Proxmox, detach and reattach the disks so that each is in the slot that the
log names for its volume (`qm set <vmid> --<slot> <volume>`), then run a sync. After a move away and back whose disks are
already in the right slots, move the server to another node once more in Proxmox: on another node the slot decides. If a
volume's disk was deleted on purpose, and other disks of the server have no volume in the portal, remove those from the server
or move them to a free slot of the missing volume.

A backup taken after the move and before the volumes were matched can name the disks either way. If a disk got another name, the
portal refuses to restore that backup (`409`), also later. Backups from before the move and from after the match can be
restored. So settle held volumes soon, and then take a new backup of the server.

### Names swapped by a move

Before v0.20.0 a move between nodes with local storage could leave two volumes of a server with each other's names. The portal
cannot see this afterwards. Servers with two or more data volumes that were moved can be affected, also by Proxmox's own moves.
The portal's audit log and the `qmigrate` tasks in Proxmox name the moves. For each such server compare the size and the content
of the disk in each slot (`data.volume.slot`) with the volume's name, before anyone extends, detaches or deletes a volume.
Correct swapped names as described for a restore below.

### Names swapped by a restore

A restore by a version before v0.20.0 could leave two volumes of a server with each other's names. The portal cannot rename
a volume. Until the names are corrected, go by the slot (`data.volume.slot`) and not by the name when you detach or delete.

An operator can correct them in the database. Find in the server which data each slot holds, then set on each of the two
`VOLUME` rows both `data.volume.label` and `data.volume.name` to the right name. Change both rows in one transaction, while
no sync runs. The row id is the volume's `id` in the API:

```sql
BEGIN;
UPDATE "cloudResource"
  SET doc = jsonb_set(jsonb_set(doc, '{data,volume,label}', to_jsonb('<name A>'::text)), '{data,volume,name}', to_jsonb('<name A>'::text))
  WHERE id = '<id of the volume that holds the data of A>';
UPDATE "cloudResource"
  SET doc = jsonb_set(jsonb_set(doc, '{data,volume,label}', to_jsonb('<name B>'::text)), '{data,volume,name}', to_jsonb('<name B>'::text))
  WHERE id = '<id of the volume that holds the data of B>';
COMMIT;
```

## Local evidence

Go1.25 focused tests use a disposable Docker PostgreSQL17 and loopback PVE wire
server enforcing one exact token, GET-only and no `userid`. They cover two unknown
rounds, empty/partial pages,403/masked400/NoAccess/pool schema, the documented
grant set with the pool fence (a free VMID retires, a held one does not), offline/migration,
templates/holders/reuse, malformed config/pending/NIC/disk/page fields, complete
canonical absence, ordinary refresh and empty IMAGE without global ACL reads,
whole-row same-updatedAt CAS, CSI/moving/carrier preservation, snapshot/protection/
detached-size failures, pure-list mutation counters, legacy UUID learning,
foreign-NIC IP retention, BeforeRow regression, exact allocation generation and
archive Info/updatedAt receipt races. These are hermetic evidence, not an actual
PVE ACL/node-failure drill. No live ACL, node, network, VM, email or timer changes
are part of this PR.
