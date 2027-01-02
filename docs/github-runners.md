# GitHub runner pools

Open **Platform → GitHub runners** on a Proxmox project where you can manage
cloud resources. Select an active, non-GPU size with a root disk. **Preview
quota** checks the project's current quota, not GitHub access or node availability.
It does not reserve anything. A proposed `runs-on` line does not mean a runner
is online. Linking an organization does not enable a VM worker or charging.
What a pool costs is under [Standby and job prices](#standby-and-job-prices).

## From nothing to the first job

Everything is off by default. An operator does steps 1 to 5 once per site, a project
manager steps 6 to 9 per project.

1. **Check what the site needs.**
   - A Proxmox provider whose TLS certificate the portal verifies (the CA certificate or fingerprint is
     saved, verification is on) and whose SDN apply guard is on.
   - `Sys.Audit` on `/access` for the provider's token ([command](#prepare-a-runner-site)).
   - The datacenter firewall on, and `nftables: 1` on every node (Node > Firewall > Options).
   - On every runner node a local LVM-thin or ZFS store for disk images, and all nodes online.
   - VM template updates on (`PROXCLOUD_TEMPLATE_UPDATES_VM_ENABLED=true`).
2. **Give every API replica the settings and files** ([Compose and Helm](#settings-and-files)): the projects that may
   connect GitHub, the approvals file and the path of the site file. The controller stays off. Register the
   [`runners` GitHub App](github-app-registration.md), which is separate from the one for builds. A site that already has a
   price plan adds the [two runner price rules](#standby-and-job-prices): without them standby and jobs are free.
3. **[Prepare the network](#prepare-a-runner-site)** with all runner nodes.
4. **Bring in the image.** [Approve its digest](#approve-the-image-and-the-site) and restart the API. Then on
   **System > Template updates** import it on each runner node, run its smoke test and publish it
   ([details](template-updates.md)). Access to the image package has nothing to do with the
   `runners` App: that App never reads a package.
5. **Admit the site.** Collect the [cases](#what-each-case-asks), [draft the site record](#draft-the-site-record), review it,
   save it, approve its commitment, switch the controller on and restart the API. `GET /api/v1/admin/runners/fleet` now names
   the provider under `sites`.
6. **[Connect the organization](#connect-an-organization)** in **Platform > GitHub runners**. On GitHub, make a runner
   group that is restricted to private repositories.
7. **Reserve a pool** with that group's exact name. The new pool is `PAUSED`. **Request resume** and wait for
   `ACTIVE`; with an idle target of one, the first VM starts now.
8. **Run a small workflow** in a private repository of the group. `runs-on` is the pool's name:

   ```yaml
   name: runner-check
   on: workflow_dispatch
   jobs:
     hello:
       runs-on: linux-build
       timeout-minutes: 10
       steps:
         - run: uname -a && docker version
   ```

   **View slots and jobs** shows the VM and the job. The VM is deleted after its one job and, up to the idle target, replaced.
9. **Leave cleanly.** **Drain pool**, wait for `PAUSED`, then **Delete pool** and wait until it is gone. The
   quota is free only then.

**Renew before a case expires.** `trialUntil` in the fleet view, or the earliest `ValidUntil` in the record, is when the site stops taking
new jobs. Draft the record again with the new results, replace the record in the site file and its
commitment in the approvals file, and restart the API. Pools stay as they are. A saved change of the provider's
connection, an upgrade of Proxmox and a new image on a node also need a new record.
After a change of the connection (its token, CA certificate or address) the portal still stops and deletes the runner
VMs that exist, as long as the connection leads to the same Proxmox cluster. A VM that was not registered yet is removed, not finished.

**Take runners off a site in this order:** drain and delete every pool; set the controller to `false`; empty
`commitments` and remove the site file; restart the API; withdraw the image under **Template updates**; delete the
`pcrunnet` subnet and vnet, the zone `pcrunzon` and the empty pool `proxcloud-runners` in Proxmox and apply the SDN change. Switching the
controller off first leaves VMs and registrations that nothing cleans up until it is on again.

## Example

`POST /api/v1/project/{id}/runner-pools/preview` takes the same JSON as creation:

```json
{
  "serviceId": "compute", "flavorId": "medium", "name": "linux-build",
  "organization": "example-org", "group": "Default", "minIdle": 1,
  "max": 4, "longestMinutes": 360
}
```

With 2 vCPUs, 8192 MiB and 40 GiB per VM, this asks for **4 server slots,
8 vCPUs, 32768 MiB and 160 GiB**. The proposed line is `runs-on: linux-build`.
`minIdle` defaults to one; zero means cold starts. It is a target, not a guarantee.
All starting, idle, busy and removing machines count. Five assignments cannot
create a fifth VM. Assigned minus running counts work waiting in this pool;
the rest of GitHub's queue is invisible.

## Guarded API

All paths below are relative to `/api/v1/project/{id}/runner-pools` and require
`project:cloud_resource:manage`, including reads. Only a group's **name** is
accepted. The API refuses unknown fields such as installation IDs, raw group
IDs, network settings other than `networkId`, and VM identities.

| Request | Result |
|---|---|
| `GET` or `GET /{pool}` | Project's pools or one pool; another project's ID gives 404. |
| `POST` | With a verified private group and site admission, reserve the maximum and create a paused pool. Otherwise 503. |
| `PUT /{pool}` | Replace sizing while paused, fully cleaned up and with no pending operation. The pool keeps its scale set, and its quota changes by the difference. Name, group, organization and provider cannot change. |
| `POST /{pool}/resume` | In a qualified runtime, returns 202 and queues resume for a paused, empty pool. The controller records a new set or revalidates the owned one before activating. |
| `POST /{pool}/drain` | Stop new reservations; a busy VM keeps its slot until removal is proven. |
| `DELETE /{pool}` | Requires paused, no live VMs and no outstanding acknowledgement. If a set remains, returns 202; quota is released only after confirmed set removal. |
| `GET /{pool}/vms` or `GET /{pool}/jobs` | Live slots or the latest 50 job records by VM reservation date. `job.start` is the time GitHub assigned the job to the runner. `provenMinutes` is the billable time of the job in whole minutes; zero does not mean that the job did not run. It is not an invoice. |

A pool answer carries `vms`, its live VMs by state (`starting`, `idle`, `busy`, `removing`). While
the pool is `ACTIVE`, `capacityReason` says why it gets no more VMs:

| Value | Meaning |
|---|---|
| `max` | All slots of the pool are in use. |
| `node` | No approved host has the free CPU or memory for this size. |
| `storage` | The runner storage has no free space for one more disk. |
| `address` | The subnet has too few free static addresses for the pool. Free an address or ask the operator for more space. The pool checks again automatically. |
| `site` | The site's runner limit is reached, or the site takes no new runner work. |

It is absent when the last pass found room. Failed boots are counted in `bootFailures`.

A job record also has these fields. **A missing one is unknown, not zero.**

- `repository` (`owner/name`). The run is at `https://github.com/{repository}/actions/runs/{runId}`.
- `result`: what GitHub reported at the end, such as `succeeded`, `failed` or `canceled`.
- `waitSeconds`: from GitHub's queue to the runner.
- `io`: the logical bytes that the VM read and wrote between the first and the last check of the
  job (`readBytes`, `writtenBytes`). The host's counters are read, never the guest. The checks come
  with the controller's passes, so the last seconds of a job can be missing. The value stays unknown for a job
  that ended before its first check, whose first check came more than two minutes after its start, or
  whose counters were missing or started again. It has no effect on the bill.

`GET /api/v1/admin/runners/fleet` requires both `admin:service:read` and
`admin:cloud_resource:read`. Counts are observations, never admission decisions.
`bootFailures` counts the boot timeouts in a row and `drainReason` says why a pool was drained.
`unproven` lists the slots whose VM was never seen ([what to do](#a-slot-whose-vm-was-never-seen)).
`sites` names every provider admitted at startup: `{"evidence": "pass"}` when all
cases are measured, `{"evidence": "trial", "trialUntil": "..."}` while some are
[on trial](#approve-the-image-and-the-site).

### The operator page

**System > GitHub runners** in the admin console shows this view for all projects, and the next step of a site
that is not admitted. It registers the `runners` App, [prepares the network](#prepare-a-runner-site), checks a site and drafts
its record. The check lists everything that is missing, in the order in which to fix it, and works before any case is
measured. A complete answer has the site file and its commitment to copy. The page admits nothing: every change of a value
needs a new draft, and only the approvals file on the API replicas approves it.

### Pools on a project network

By default a pool runs on the isolated runner network of the site, and its jobs reach
no project. For jobs that need the servers of the project, name one of the
project's networks on the same provider when you create the pool, or when you replace a
paused one that has no VM left:

```json
{"networkId": "pcn1a2b3"}
```

The value is the network's `externalId` or its resource ID. Another project's network,
one on another provider, or a bridge name is refused with `400`. The answer shows
`networkMode`: `project-static` when the platform assigns the addresses, `project-dhcp` when
the network's DHCP server does. A `PUT` without `networkId` moves the pool to the isolated
network, so send it again to keep the project network. The console does that when you resize.

In the console, choose the network under **Network** in the pool form. The form lists only
networks of a kind that the location offers and has no such field when it offers none. The
isolated network is always the default.

- **What the jobs reach:** all subnets of the project on that provider, on every port,
  and the internet on every port except TCP 25, as from the isolated network. Other private ranges stay closed, and
  nothing connects to a runner VM. The servers' own security groups still apply.
- **Who gets that access:** everybody who can start a workflow in the runner group's
  repositories, pull requests from forks included if your GitHub settings let them run.
- **Addresses:** without DHCP each VM holds one address of the network, from the same range as
  servers, until its removal is proven. With DHCP it takes none from the platform, but a job
  can send with the address of another machine on that network, as every server there can.
- **DNS:** without DHCP the jobs use the resolver of the runner site; with DHCP the network's gateway.
- **Outbound access:** the network must let its machines reach GitHub. Keep outbound NAT on
  unless the site's own router does it.
- **Removal:** the network and its subnets cannot be deleted while a pool names it, even one that is
  paused or has no VM (`409`, with the pool's ID). Delete the pool first.

A network that changes from fixed addresses to DHCP, or the other way round, gets no
new VMs. Create the pool again. The operator must have
[measured each address mode](#approve-the-image-and-the-site); until then such a pool is refused.

## Connect an organization

Register a [separate GitHub App](github-app-registration.md) with purpose
`runners`. Its only requested right is organization **Self-hosted runners:
write** (`organization_self_hosted_runners`); automatic Metadata read is fine.
Set the user authorization callback to `https://<client-console>/github/callback`
and request user authorization during installation. Keep callback query strings
out of ingress logs. On every API replica, set `PROXCLOUD_GITHUB_RUNNERS_LINK_PROJECTS`
to the comma-separated exact project IDs allowed to connect; empty disables it.
Neither registration nor this allowlist enables VM execution.

In **Platform → GitHub runners**, a signed-in project manager enters the
organization login and starts installation or authorization. The API uses the
same three session endpoints as Builds with purpose `runners`: the connect
body adds `organization`, the callback needs only `code` and `state`, and GET
returns the saved organization name and, as `networkModes`, the
[kinds of project network](#pools-on-a-project-network) that each provider offers its pools now. Even this GET requires manage permission.
An installation in the [user's list](https://docs.github.com/en/rest/apps/installations#list-app-installations-accessible-to-the-user-access-token)
is not enough. The portal also calls [list organization runners](https://docs.github.com/en/rest/actions/self-hosted-runners#list-self-hosted-runners-for-an-organization)
with the **user's** App token. If GitHub does not confirm admin access, linking
fails without requesting more scopes or changing the old grant. This protocol
has been checked against local fakes, not a live organization.

The one-use state expires in 30 minutes and is bound to the project, session
subject, App purpose, and registration generation. A new connect supersedes
unfinished attempts. Success replaces that project's one runner organization;
another project must prove its own grant. The project stores the portal linker,
time, method, and sealed GitHub user, organization and installation IDs. It
does not persist or return an access token. The link records GitHub admin
authority at connection time, not continuing membership. Uninstall or suspend
the App on GitHub to stop further admissions. Replacing the local registration
(also a rotated key or client secret) invalidates old grants and flows: the
project's pools stop until a project manager connects the organization again. A
linker who left the project, or has no manage permission on it any more, cannot
authorize admission: another project manager must connect the organization.

What happens to a project's pools after a new connection:

- **Same installation of the App:** the pools move to the new grant and continue.
- **Another organization:** the pools of the old one keep their quota and wait. Connect the old organization again to
  resume, drain or delete them.
- **App uninstalled, or installed anew:** the old pools cannot resume. Drain and delete them, then create new ones. When
  GitHub confirms that the installation is gone and no VM slot is left, the drain or delete finishes without GitHub. The
  scale set stays at GitHub under the pool's name, and an organization administrator can remove it there. Its ID
  (`scaleSetId`) is in the operator's audit log and in the API log. A suspended App, a refused key or an unreachable GitHub is not such a confirmation: the
  pool then waits. If the whole App was deleted at GitHub, register a new one first.

## Prepare a runner site

Before qualification, an operator with `admin:service:manage` and
`admin:cloud_resource:manage` can send `POST /api/v1/admin/runners/prepare`:

```json
{"serviceId":"compute","nodes":["pve1"],"cidr":"10.35.2.0/24","gateway":"10.35.2.1"}
```

Use the complete list of runner nodes and a free private IPv4 range (/16–/30)
outside the provider's tenant pool, blocked, public, sandbox and management
networks, all existing SDN subnets and the network of every interface of every
node, storage and other VLANs included. ProxCloud reads the saved network
configuration of the nodes, not routes added by hand. Select a usable gateway in
that range.

The provider's token needs one right that the default grants leave out: `Sys.Audit`
on `/access` ([details](proxmox-permissions.md#sites-that-run-github-runners)). Without it Proxmox hides ACL rows, and ProxCloud
cannot prove that it sees every network before it applies one. Grant it once, as root
on one cluster node, to the user and token of the provider:

```sh
pveum acl modify /access --users 'proxcloud@pve' --tokens 'proxcloud@pve!platform' --roles PVEAuditor --propagate 0
```

Keep the grant while the site runs runners: admission checks the same visibility.

Keep TLS verification and the SDN apply guard on. An SDN apply reloads networking
cluster-wide. Preparation takes the Proxmox SDN lock and checks for unrelated
pending edits, including controllers, fabrics and their nodes, prefix lists and
route maps. Resolve those edits in Proxmox first.

The Proxmox SDN lock has no end of its own. If the API stops during a preparation,
or the answer to the lock request is lost, the lock stays, and Proxmox then refuses
every network change of the site, customers' included: they read that network
changes are paused. The next refused change, or a repeated preparation, writes an
error with `alert=network_changes_paused` to the API log and names the lock. Confirm
that the preparation has ended and that no other tool is changing SDN, then run
as root on one cluster node:

```sh
pvesh delete /cluster/sdn/lock --force 1
```

ProxCloud does not force the lock itself, because it cannot tell who holds it.
Then repeat the preparation: it resumes the interrupted work.

The portal creates `proxcloud-runners`, a simple zone `pcrunzon` scoped to those
nodes without IPAM, DHCP or a dedicated VRF, and an untagged `pcrunnet` with
one SNAT subnet. The pool
comment and vnet alias are `proxcloud: managed runner VMs`. Repeating the same
request resumes interrupted work without rewriting existing objects. A conflict
returns 409; check the names, ranges and pending edits rather than changing
ownership. Success does not approve S4, create a project runner pool or start VMs.

A refused or failed preparation is also in the API log (`backend request failed`). A
`503` names the step that failed and what Proxmox answered. Three answers need work on a node:

- **Runners need another grant in Proxmox.** The answer lists each missing right and
  the `pveum` commands for this provider's token. Run them as root on one cluster
  node, then retry.
- **No SDN configuration directory.** A cluster that never had an SDN object lacks
  `/etc/pve/sdn`, and Proxmox cannot take its SDN lock without it. Run
  `mkdir /etc/pve/sdn` once on one cluster node, then retry.
- **The runner network is not available on a node.** Proxmox ends the apply also
  when the network reload of a node failed. Preparation waits up to a minute for
  `pcrunnet` on every listed node, and a retry checks it again without another
  apply. Read the log of the network reload task on the named node and fix its
  error. Check that the node has no other saved network edit, because the next
  step activates it, then run `pvesh set /nodes/<node>/network` there and retry.

## Before enabling execution

A release approves no image and no site: until you [approve both](#approve-the-image-and-the-site),
every request for a VM is refused. After the portal checks the runner grant,
the site gate checks the approved site record and image digest.
For pool creation, edits, resume and each slot reservation the portal rechecks
the bound installation owner, requests only a runner-read installation token,
looks up the group by exact name and reads its [current policy](https://docs.github.com/en/rest/actions/self-hosted-runner-groups#get-a-self-hosted-runner-group-for-an-organization).
Public, ambiguous, incomplete or unverifiable inherited policies are denied.
Bindings older than five minutes cannot authorize a new slot. The controller
also rechecks before each credential and at least every five minutes, even
without new reservations. GitHub enforces the
group; a policy change could allow a public job in that interval. Fork approval
settings are not checked. Only run trusted workflows: jobs have guest root.

The internal listener uses the pinned GitHub Actions scale-set SDK. It stores
events before acknowledging their message. Opening a session refreshes demand
without moving the cursor; an empty poll changes neither. While a pool needs
slots or has VMs starting or removing, the listener waits at most five seconds
for a message before continuing VM work. Reservations still go through the
project quota and slot checks. Pools of one organization poll side by side, three
quiet ones at a time in each API replica; with more of them each poll gets shorter,
so that every pool has its turn within about a minute. A fourth place is kept for
pools with a VM on its way in or out.

All pools of an organization share the hourly request limit of its App
installation (5,000 at least). Each step of a VM reads the runner group once, and
again right before the registration: about 30 requests from reservation to removal,
and three for each poll of a pool.
Each pass rechecks the private group and uses the fresh proof only if it
matches the stored binding. Quiet pools do not need a new VM reservation to
keep polling, resuming, or draining. The bridge never adopts an unrecorded
scale set. After an interrupted create it checks the bound group: if the name
is unused, the controller clears the pending create so it can retry with fresh
admission. If the name is taken, the controller logs the pool and GitHub scale
set ID and keeps the reservation. A GitHub administrator should verify that
the set is an unused remnant of this pool before removing it in GitHub. Drain
normally requires confirmed deregistration before the VM can be removed. A
runner that GitHub still lists as idle is asked for again on every visit, also after a restart or
a lost answer. If GitHub keeps refusing, the VM ends at its deadline and the slot waits for the
registration: an organization administrator can remove the runner `pc-runner-<slot>` there. A
set-backed pool stays `DRAINING` until its last slot is gone and GitHub returns
an empty poll, so queued terminal events are processed before it pauses. A
stopped guest is not by itself proof of site loss. Matching delayed events can
settle its job without reviving the VM or reversing a confirmed site loss.

The controller limits new slots to the static addresses available. Even a slow clone gets to
request a lease. If the request fails five minutes or more after slot reservation, the controller
retires the clone and counts a boot failure.
A VM that has not come online five minutes after boot intent begins retirement;
its slot is held until both registration and VM cleanup are verified. An already
busy runner is not a failed boot. After three consecutive boot timeouts, the
pool card shows degraded capacity and the controller backs off new reservations,
up to five minutes. A successful boot clears the streak. When idle capacity
has exceeded current demand and the idle target for five minutes, the listener
checks fresh GitHub statistics before retiring one spare at GitHub first.

A public-group policy, GitHub App suspension or removal, project disable, or
billing suspension drains the pool and shows the reason on its card. Temporary
GitHub errors and rate limits refuse new work during the failed check but do
not change pool state. Drain checks the original installation and group IDs;
the group does not have to be private to remove its runners. After GitHub has
confirmed twice that the App was uninstalled, owned idle VMs are removed without
GitHub confirmation. Busy jobs are left to finish or reach their existing deadline.
Each slot is free as soon as Proxmox proves that its VM is gone, and the pool pauses
after the last one. Check GitHub for leftover registrations. A suspended App is
not a removed one: lift the suspension to let the listener finish the drain, and
request resume only after the pool is paused and the group is private again.

A pool whose scale set was deleted at GitHub (an organization administrator can do that)
drains too, with the reason `github_scale_set_removed`, and pauses in the same way. Standby
ends with the drain. Resume makes a new scale set, and delete needs no set. The
portal takes a set as deleted only when GitHub neither finds its ID nor lists it in
the runner group. A set that was changed or moved to another group is not deleted: the
pool then waits.

The controller scans bounded pool pages, lets other organizations proceed when
one installation rate limits (for the time that GitHub names, or one minute when
it names none), and cancels its passes on shutdown. Pending
resume and delete appear as `operation` on a pool read; ordinary drain does not
automatically resume. `PROXCLOUD_GITHUB_RUNNER_CONTROLLER=true` requests the
controller but does not qualify a site. Startup attaches the gate, runner
address allocator and SDK registrar only when an approved site record and an
approved image exist. Setting the flag alone leaves VM execution unavailable.

A project manager only reads that runner admission is unavailable. The API log
names the check that failed, for example `runner request refused` with
`err="… admission: node pve1: Proxmox version differs from the review: installed 9.2.4, the site record names 9.3.1"`. The same
text comes with `runner pool refused` and `runner VM held` from the controller, and
with the warning at startup when the controller was requested but not started.
`runner VM held` comes once per slot and reason: as a warning for a refusal such as a
missing address lease, as an info line while a started VM is not proven yet (its
firewall, its guest). Apart from that installed version, the log never repeats what
Proxmox or GitHub answered, only the HTTP status.

When the site record is missing, refused or expired at a restart, the flag still
starts the controller if runner pools exist. It creates, boots and registers
nothing. It stops VMs that reach their host deadline and finishes drains,
deletions and project removals. A pool that keeps failing its site check is
visited about every five minutes: a stop can come that long after the deadline,
and removing the VM takes several visits. The log says
`GitHub runner controller starts no runner VMs`. Keep the flag set until
every pool is deleted: without it nothing enforces the host deadline.

Removing a registration needs the project's GitHub connection to the same App
installation, but neither an approved site nor an enabled project. Without that
connection an overdue VM is still stopped and deleted; its slot and address stay
held until GitHub confirms that the registration is gone.

A VM that cannot be checked, for example because its node is off, holds only its own slot. The
pool keeps taking jobs on the other nodes, and the VM is removed when its node is back.

### A slot whose VM was never seen

A slot takes its VM number under the lock that server creates use, and stores it before it asks
Proxmox for the clone. When Proxmox refuses the clone, or another guest took the number, the slot
takes a new number on the next visit. When the answer was lost, the slot waits ten minutes. It is
then free if the node runs no clone of the template, nobody has the number and the runner storage has no
volume of it.

What cannot be proven stays held, for example when another guest has the number by now. The log says
why with `runner VM held`, and `unproven` in `GET /api/v1/admin/runners/fleet` lists the slot with its
`node`, `vmid` and the `name` that its VM would have. To release it:

1. The node has to be reachable, and no clone of the runner template may run on it. Wait for both: a slot that is
   released too early leaves a VM behind that nobody counts.
2. Look in Proxmox for a VM with that **name**, not only that number. If there is one, delete it. Leave a guest
   with the number and another name alone.
3. Remove a disk that a failed clone left under the number, if no guest uses it.
4. Choose **Release** under **Held slots** on **System > GitHub runners**, or send
   `DELETE /api/v1/admin/runners/slots/{id}` with the `id` of the list. It needs
   `admin:service:manage` and `admin:cloud_resource:manage`, changes nothing in Proxmox and is audited.

A slot whose VM is known is refused with `409`: the portal releases it after it has seen the VM go. The number of a
deleted VM is free at once, and the next server, cluster node or runner can have it before the portal looks again. That is
no obstacle: when the guest under the number has another name **and** another SMBIOS UUID, or is a container, the slot's VM
is gone and the slot is free. The slot waits while that guest is locked by its clone, or shares the name or the UUID. The
log then says `runner VM held`.

The portal's Proxmox token cannot see every guest, for example a platform VM in `proxcloud-system` or a VM outside the
`pc-*` pools. When such a guest has the number, the finished task that deleted the runner VM is the proof, and the slot is
free. Without that task, or after Proxmox deleted its log, the slot stays held and the log says `its number belongs to a
guest that the portal's token cannot see`. Look at the guest in Proxmox. If its name and UUID are not those of the runner
VM, let the token read it until the slot is free. For a guest outside all pools, grant `PVEAuditor` on `/vms/<number>` to
the portal's user and token, and take the grant back afterwards. For a guest in `proxcloud-system`, where the token has
`NoAccess`, do not weaken that rule: the slot is free once the guest is gone, for example after the next replacement of
that platform node.

### Approve the image and the site

Two files of yours decide, on every API replica. Both are read once at startup,
so restart the API after a change.

| Variable | File |
|---|---|
| `PROXCLOUD_GITHUB_RUNNER_APPROVALS_FILE` | What you approve: the image digest and the site records. |
| `PROXCLOUD_GITHUB_RUNNER_SITE_FILE` | The private site records themselves. |

```json
{
  "schema": 1,
  "imageDigest": "sha256:<64 hex digits of the image's OCI manifest>",
  "commitments": ["sha256:<64 hex digits of an approved site record>"]
}
```

1. Write the approvals file with `imageDigest` alone and restart. The runner
   image with exactly this digest is now offered on **System > Template updates**,
   where it can be imported, tested and published ([Template updates](template-updates.md),
   `PROXCLOUD_TEMPLATE_UPDATES_VM_ENABLED=true`). The [package](runner-image.md) is public:
   no GitHub token is needed while the VM catalog is on. No site record is needed either.
   After a restart without the digest, imports, smoke tests and publication of
   the image are refused. A smoke test that was already queued fails with
   `runner_image_not_approved`; the VM of an interrupted test is still removed.
2. [Draft the site record](#draft-the-site-record) and check it. Save it as the site file, add its
   commitment to `commitments`, set `PROXCLOUD_GITHUB_RUNNER_CONTROLLER=true` and
   restart. A record that is not approved is refused, and the log line names its
   commitment. Any later change of the record has another commitment
   and needs a new approval.

`ManagerVersion` of a node is its **installed** `pve-manager` version, as
`pveversion` prints it between the slashes, not the one of a Proxmox update that
waits there. Installing the update changes that version, and the node then takes
no runner VM: record it again after the update. Repeat the review, write the new
version into the record and approve the new commitment. Do the same when the log
says that the Proxmox version differs from the review.

An unknown field, a short digest, a tag instead of a digest or a duplicate
refuses the approvals file: the portal starts, the log says why, and nothing in
the file is approved. The digest and commitments in force go to the log and to
the audit trail at every start (`GITHUB_RUNNER_APPROVALS`). No API request,
image tag or project setting can approve anything.

Each path is absolute and leads to a regular file of at most 512 KiB that only
its owner may write; read permission and symbolic links do not matter.

### Settings and files

**Compose.** Make a directory for the two files that only the API's user (UID 10001) can read,
and write `approvals.json` there. `site.json` follows in step 5.

```sh
install -d -o 10001 -g 10001 -m 0700 /etc/proxcloud-runners
install -o 10001 -g 10001 -m 0400 approvals.json /etc/proxcloud-runners/approvals.json
```

Then append `:compose.runners.yaml` to `COMPOSE_FILE` in `deploy/compose/.env`, add these lines and run
`./proxcloud-up.sh install --template-updates`:

```ini
GITHUB_RUNNER_DIR=/etc/proxcloud-runners
GITHUB_RUNNERS_LINK_PROJECTS=<project ID>,<project ID>
GITHUB_RUNNER_CONTROLLER=false
```

After a change of a file alone, run `docker compose restart api`.

**Helm.** A mounted Secret fits as it is. Make it before the upgrade, and restart the API deployment after each change:
`kubectl create secret generic proxcloud-runners --from-file=approvals.json --dry-run=client -o yaml | kubectl apply -f -`
in the portal's namespace. Run it again with `--from-file=site.json` added, and at each renewal.

```yaml
api:
  extraEnv:
    - {name: PROXCLOUD_TEMPLATE_UPDATES_VM_ENABLED, value: "true"}
    - {name: PROXCLOUD_GITHUB_RUNNERS_LINK_PROJECTS, value: "<project ID>"}
    - {name: PROXCLOUD_GITHUB_RUNNER_CONTROLLER, value: "false"} # "true" once the site record is approved
    - {name: PROXCLOUD_GITHUB_RUNNER_APPROVALS_FILE, value: /etc/proxcloud/runners/approvals.json}
    - {name: PROXCLOUD_GITHUB_RUNNER_SITE_FILE, value: /etc/proxcloud/runners/site.json}
  extraVolumes:
    - name: runners
      secret: {secretName: proxcloud-runners}
  extraVolumeMounts:
    - {name: runners, mountPath: /etc/proxcloud/runners, readOnly: true}
```

On a site that the installer made, the same values go under [`proxcloud.portal_values`](install.md#more-portal-settings).

### Draft the site record

An operator with `admin:service:manage` and `admin:cloud_resource:manage` sends
`POST /api/v1/admin/runners/site-draft`. It works while the controller is off, only reads, and
approves nothing. `cidr`, `gateway` and `nodes` are those of the preparation:

```json
{
  "serviceId": "compute",
  "nodes": ["pve1"],
  "cidr": "10.35.2.0/24",
  "gateway": "10.35.2.1",
  "resolver": "9.9.9.9",
  "deny": ["198.51.100.0/24"],
  "poolLimit": 4,
  "siteLimit": 8,
  "maxCreating": 2,
  "organizations": ["example-org"],
  "cases": [
    {"id": "S0", "result": "pass", "reviewRef": "qualification/2027-01/s0", "measuredAt": "2027-01-04T09:00:00Z", "validUntil": "2027-04-04T09:00:00Z"},
    {"id": "S4", "result": "trial", "reviewRef": "qualification/2027-01/s4", "measuredAt": "2027-01-05T09:00:00Z", "validUntil": "2027-01-19T09:00:00Z"}
  ]
}
```

- `resolver` is the public DNS server that the runner VMs use.
- `deny` names every public range of your own that a job must not reach: node addresses, customer
  networks, sites behind a VPN. Private, shared and reserved IPv4 ranges and all of IPv6 are always denied. At least one entry is needed.
- `poolLimit` caps one pool, `siteLimit` all of them, `maxCreating` (1 or 2) the VMs that start on one node at the same time.
- `cases` has one entry for [each case](#what-each-case-asks). They count for every named node. `reviewRef` says where you keep the result.

The answer has either problems or a record. Each problem names the failed check and what to do, and all of
them come at once:

```json
{"data": {"problems": [
  {"check": "network", "message": "Node pve1 runs the legacy iptables firewall: set nftables to 1 (Node > Firewall > Options)"},
  {"check": "case", "message": "S1(a): it is missing. Add its result, or trial for at most 14 days while it is not measured yet"}
]}}
```

| `check` | Look at |
|---|---|
| `tls`, `sdn-guard`, `provider` | The provider: TLS verification, the SDN apply guard, its saved connection, names or ranges that it shares with runners. |
| `nodes`, `node` | Node names, offline members, quorum; a node that changed while the draft was made. |
| `pool`, `network` | The [preparation](#prepare-a-runner-site), SDN changes that are not applied, the grant on `/access`, the firewall. |
| `deny` | A provider network that is missing from `deny`. |
| `image`, `store` | The approved digest, then import, smoke test and publication on that node; a local LVM-thin or ZFS store. |
| `limits`, `organizations`, `case`, `record` | The request itself. |

Without problems, `siteFile` is the complete content of the site file and `commitment` goes into the approvals file:

```sh
curl -fsS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' --data @request.json \
  https://<api>/api/v1/admin/runners/site-draft > draft.json
jq .data.siteFile draft.json > site.json
jq -r .data.commitment draft.json
```

Let someone other than the person who measured compare the record with the results before the commitment is added. Every
draft has a new random nonce, so a second one has another commitment. The record holds no credentials, but it does describe your
site: keep the answer as private as the site file. For a second provider, append its record to `Sites`.
A record that is expired, not approved or incomplete closes only its own provider at the next start. The log names it by its
position (`GitHub runner site record refused`), and the other providers keep working. Two valid records for one provider or cluster refuse the whole file.

### What each case asks

| Case | Shown on this site |
|---|---|
| S0 | With the portal's token, a linked runner VM can be made, configured, started, written to and deleted on each store. It gets its address, 50 rounds leave nothing behind, and the guest powers itself off at its deadline without help from outside. |
| S1(a) | With more jobs than the maximum, every job runs once and there are never more VMs than the maximum. |
| S1(b) | A listener killed before and after it acknowledged a message loses no job and runs none twice. |
| S1(c) | Removing an idle runner while a job is queued for it loses no job (50 times); a busy runner cannot be removed. |
| S1(d) | A VM killed in a job, and one that reaches its deadline: GitHub ends the job, and it is noted when. |
| S1(e) | An event from a fork executes no step. |
| S1(f) | An idle hour uses less than 5 % of the App's GitHub rate limit. |
| S1(g) | A runner that was idle for 24 hours still takes a job. |
| S1(h) | The states never started, idle, busy and stopped can be told apart for each runner. |
| S1(i) | What happens to an idle and a busy runner when the group is opened to public repositories and when the App is suspended or removed. |
| S1(j) | An organization owner can connect the organization; a plain member and an outside collaborator cannot. |
| S1(k) | With long jobs and more of them than the maximum, all run in the end, also one that waited two hours. |
| S1(l) | After 20 minutes without the portal, jobs that started or ended meanwhile are recorded and none runs twice. |
| S2 | Start time from request to online with 1, 2 and more VMs at once on each store. It sets `maxCreating`. |
| S3 | The bytes that clones, jobs and idle pools write to each store. |
| S4 | From a job, none of these answers: nodes, gateway, portal, other projects and runner VMs, your public ranges, link-local addresses, IPv6, mail (port 25). DNS and HTTPS work. The same probes get through without the rules. |
| S4(project-static), S4(project-dhcp) | Optional, for [pools on a project network](#pools-on-a-project-network): S4 from such a network of each kind. The project's own servers may answer. |

**Trial.** Some cases can only be measured with runner VMs that the portal itself
makes: S1(k), S1(l), S2 and S4. Give a case that you have not measured yet the
result `trial` instead of `pass`, with the day the trial starts as `MeasuredAt` and an end at most 14 days
later. Only your own approvals file admits a site on trial. All other checks stay
as they are, and the site closes by itself when the first trial on any of its
nodes ends: no new runner VM starts on any node and the pools ask GitHub for no
more jobs, while running jobs finish and their VMs are removed. The fleet view shows that time. Run only your own
test workflows meanwhile: with S4 on trial nobody has shown yet that a job cannot
reach your network. Afterwards replace each `trial` with the measured `pass` and
approve the new record.

**A record from a v0.20.0 release candidate.** If you drafted a record for more than one node on a release candidate of
v0.20.0, draft and approve it again on v0.20.0: the digest of such a record is calculated differently.

**Project networks.** The cases above cover the isolated runner network only. To offer
[pools on a project network](#pools-on-a-project-network), measure S4 again from a runner VM on such
a network and add the result to `cases` when you [draft the record](#draft-the-site-record), with the ID `S4(project-static)` or
`S4(project-dhcp)`. Each address mode is a case of its own, and the draft writes them as `NetworkGates` to every node of the record:

```json
"NetworkGates": [
  {"ID": "S4(project-static)", "Result": "pass", "ReviewRef": "review/2027-01-04", "MeasuredAt": "2027-01-04T10:00:00Z", "ValidUntil": "2027-04-01T10:00:00Z"},
  {"ID": "S4(project-dhcp)", "Result": "trial", "ReviewRef": "review/2027-01-04", "MeasuredAt": "2027-01-04T10:00:00Z", "ValidUntil": "2027-01-18T10:00:00Z"}
]
```

A mode that is missing on one node is refused on the whole site. The times are the same as for the other
cases: 90 days for `pass`, 14 for `trial`. A mode whose time ends takes no new VMs and closes nothing else.
The network must exist on every runner node, and the isolation rules between projects must be in
the cluster firewall. A record without `NetworkGates` keeps its commitment.

### How a record is checked

Keep the site file out of Git and deployment logs. Each site record needs an
independent 256-bit random nonce. Its content cannot authorize itself: the
runtime compares the versioned canonical record commitment against the approved
list before using any of its fields. The list that ships with a release,
`internal/platform/project/runner-site-evidence-v1.json`, is empty. Dates are
rechecked even in a process started before expiry: one expired case on any node
ends new work on the whole site, as it would after a restart. Deadlines and
removals go on in both cases.
Each record binds the provider revision and cluster, the
exact node and installed Proxmox manager, local store type, full OCI manifest
digest, pre-publication smoke and published config digests, and dedicated
`pcrunzon`/`pcrunnet` topology fingerprint. It needs dated, expiring evidence
for S0, all S1 cases (a)–(l), S2, S3 and S4, each valid for at most 90 days. An old partial S1 result, fake
test, public image tag or unverified digest is not approval. Qualification only
reads the prepared pool and network. The topology digest covers the runner zone, vnet and
subnet, not other tenants' ACLs, firewall rules or networks. Visibility, subnet
separation, deny coverage and firewall enforcement are checked live. Review a
changed runner network, provider or published template digest before new work.
The template version is the 12-digit PVE `pc-v-` timestamp, while the managed import retains the full
14-digit build timestamp and full manifest digest. Live readback is not a packet test.

The stopped, detached linked clone in `proxcloud-runners` is not a job-ready
guest. Execution still requires an approved site record with every case S0–S4
and an approved image. None are enabled by registration or by default.

For a qualified site, `ReconcileRunnerVM` reserves a runner-only IPv4 lease
for the exact slot, provider generation, cluster, VMID and SMBIOS UUID. The
site must qualify the prepared `pcrunnet` in `pcrunzon` (simple, SNAT, no DHCP).
A pool that names a project network gets its lease there instead: an
address of the project's table, owned by the slot and not by the VMID, or with DHCP no address at all. Before boot and handoff the
reconciler checks the current image, store, VM config, firewall state and the
lease. Only one firewall-enabled NIC and its pinned /32 are accepted (with DHCP, the
subnets of the network). Rules must match the fixed order: a drop for IPv6, the project's own subnets
if the pool names a network, then drops for non-public and site addresses and
for TCP port 25 (mail), then everything else on public IPv4 is open: SSH, NTP and
an outside database work from a job. Both policies are DROP, so nothing comes in.
Configuration readback is **not** evidence that packets are filtered on a
real host. The operator must qualify this network and provide all sensitive
site ranges, including externally routed addresses.

The remaining lifetime is rounded down and written into SMBIOS without
changing the UUID. After the guest check, the reservation records a mint
intent, then the returned runner ID and a handoff intent **before** the only
permitted handoff to the guest: the file is written beside its place and then
renamed, so that the guest never reads one that Proxmox has not filled yet. No
restart, retry of mint, or replay of that handoff is allowed. One request to
GitHub is repeated, up to three times: the exchange of a new registration token,
which GitHub can refuse for a moment. The blob is neither returned nor stored
in project documents. GitHub registration alone does not mean online; an
exact runner ID and verified status (or an ID-matched job-start event) are
needed. If a mint was interrupted before handoff, the controller removes the
unused VM first, then looks up the exact reserved runner name in the recorded
scale set. An empty lookup releases the slot and address. If the registration
exists, the controller records its matching ID before attempting to remove it;
only a verified offline, non-busy registration is eligible. Lookups that fail
or disagree keep the reservation. A removal without a clear answer is asked for again only
while GitHub lists the same runner ID as not busy: an ID never names another runner. At the
hard cutoff a GitHub outage does not extend VM life, but the slot and address
stay held until registration and VM/disk absence are proven. A GitHub-requested retry delay
holds the controller's GitHub calls for that installation across API replicas and restarts. During the wait,
the controller still checks local job and VM deadlines without contacting GitHub. These paths have
only fake-provider evidence; no live runner is offered.

### The runner image

`ubuntu-2404-runner` is built weekly, exported and published like the other VM images
([how, and which image to use](runner-image.md)), but the VM catalog does not list it:
it is not an OS for a server. The build checks the SHA-256 of the runner, Go and the
Ubuntu cloud image, preloads public Docker images by digest, and installs Git, Docker,
buildx and Compose. The Docker and container-builder configs use `mirror.gcr.io`.

An **OCI manifest digest** must be [approved](#approve-the-image-and-the-site) before any
runner import or publication. Import is staged. On the exact staged template
and local LVM-thin or ZFS store, the normal full-clone boot/cloud-init/growth
smoke must pass and clean up before a second, linked clone (no target store).
The second check uses only Proxmox's cloud-init drive, no injected key or
password. It checks the guest contract, hands over one non-secret launcher canary,
waits for the launcher's sign that it was read (`/run/pc-runner/canary-read`)
and observes power-off from the host. A VM that powers off without that sign fails
with `runner_canary_unread`: an image built before this check never gives it. A changed template digest, unfinished
cleanup, warnings or a missing linked verdict cannot publish. Publication
uses the private marker only; withdrawal removes it. A withdrawn runner template
can be [deleted](template-updates.md#delete-a-withdrawn-template) once every slot
that was reserved from it is gone; a slot still starting or being removed refuses it,
and so does a database without the table of the slots (`runner_vm`).

A live controller must preserve the clone UUID when setting SMBIOS serial
`pc-runner-life-<minutes>` from the **remaining** reservation lifetime before
boot. The cloud-init step arms a boot-relative systemd power-off timer before
watching `/run/pc-runner/jit`. Without a valid timer, tmpfs and no active swap,
no job starts. One file handoff is allowed per boot. The file is removed before
launch, but the runner writes its own configuration on the disposable root
disk; this is **not** a RAM-only credential guarantee. No delayed write-back
tuning or scratch-disk reuse is enabled. Guest-root jobs can disarm this timer;
the host deadline is still required. No real image, boot, credential or store
qualification has been demonstrated by these source and fake-provider tests.

A new or resized pool accepts a `longestMinutes` of at most 1440 (24 hours). A pool
stored with more keeps its value until it is resized. Keep `timeout-minutes` within
`longestMinutes`. The ledger allows 30 minutes
after that limit and has a separate lifetime from slot reservation of four
hours idle + one hour contingency + the job limit + 30 minutes. An early site
cutoff means LOST. LOST jobs and jobs without a proven interval yield zero
billable minutes. On a site whose record carries a measured S1(l) `pass`, the
billable interval runs from the `runnerAssignTime` of the job's start event to
the `finishTime` of its completion event. Both come from GitHub over the pool's
authenticated connection, in one message or in two, and must name the same
scale set, runner, repository, run and job. A job without one of these two
times bills zero, and so does a job whose result is not `succeeded` or
`failed`. The `pass` must be on every node of the site: while one node is on
trial for S1(l), every job of the site stays at zero, also a job that began in
the trial and ends after you approved the measured record. The end of the review
stops new work, not the bill of a job that started before it: that job is billed
to its end, and a job that started after the review ended is not billed.

The clock of the portal may differ from GitHub's by up to two minutes; the bill
still uses GitHub's two times. A job whose times are further ahead of the portal's
clock, or whose start is further before the handoff to its VM, bills zero for
good, so keep NTP running on the API hosts.

Disk deltas represent logical VM bytes, not physical
wear; missing counters are unknown. Until your site is admitted, use separately
managed runners, for example Actions Runner Controller in your own cluster.

## Measure the disk bytes

[`test/runner-io/runner_io.py`](../test/runner-io/runner_io.py) measures what runner
VMs cost a store: a Python 3 script without packages that only reads counters. It
starts no VM, qualifies no site and changes no setting. Copy it to the Proxmox node
and record each repetition under a run name of its own. Measure the clone and the whole
job in repetitions of their own: the waits of the clone's marks would count as job time.

```bash
io() { python3 runner_io.py mark s3.jsonl --run "$run" --workload go-build/linked --store fast --dev nvme0n1 "$@"; }
baseline() { io --phase baseline --point start; sleep 300; io --phase baseline --point end; }

run=clone-1; baseline
io --phase clone --point start            # when it returns, clone the VM
io --phase clone --point end              # when the clone task has ended

run=job-1; baseline
io --phase job --point start              # when it returns, queue the job
io --phase job --point online
pvesh get /nodes/pve1/qemu/105/status/current --output-format json |
  io --phase job --point first-step --vm-status -
pvesh get /nodes/pve1/qemu/105/status/current --output-format json |
  io --phase job --point job-done --vm-status -      # while the VM still runs
io --phase job --point end                # when the VM is gone; add --failed for a failed run
python3 runner_io.py report s3.jsonl
```

- **Devices.** `--dev` names a device of the store: a disk, a partition or a mapped
  device such as the thin pool's `dm-3`. The script follows it down to the whole disks
  and counts each once. Name every disk of a ZFS pool with its own `--dev`.
- **Waiting.** `start` and `end` wait 60 seconds (`--settle`) before they read, so that
  caches are written back. Do not start the next step before the command returns.
- **Times.** Time zero is when the `start` command returns. The time of any other step,
  `end` included, is when its command began, so neither wait is in a figure of seconds;
  `--at 2027-01-05T10:00:00Z` sets the time of a step that you mark later.
- **Workloads.** Put the variant in the name, for example `go-build/full` and
  `go-build/linked`. For four jobs at once, record one run with `--count 4`: bytes
  are divided by it. Mark `first-step` and `job-done` once for each of the four VMs; the
  first mark sets the time of the step. For quiet pools use `--phase idle-pool` with the number of
  pools; its bytes are per pool and day.
- **Report.** Median and p95 (nearest rank) per phase, workload and store. `host.*` are
  the bytes at the disks, `guest.*` the bytes the VMs asked for; do not add them.
  `minus-baseline` takes off what the store did in the same run's baseline. Failed and
  unfinished runs are counted and left out of the figures.
- **Unknown.** A counter that is missing or went back, a node or guest that restarted,
  or a run without a baseline counts as `unknown`, never as zero.

Note the fill of the thin pool (`lvs`) or `zpool iostat`, and the drive's own "data
units written", beside each run: the script does not read them.

## Standby and job prices

A pool has two prices. Neither runner VMs nor their disks appear as servers or
volumes on the bill, and the reserved maximum (the project quota) costs nothing.

- **Standby** (`runner_standby`): the idle target times the pool's size, priced
  like that many servers. It runs while the pool is `ACTIVE`, also while its
  VMs boot or run jobs. An idle target of 0 has no standby.
- **Job minutes** (`runner`): one line for each finished job with verified
  times, in vCPU-minutes and GiB-minutes. Lost and unverified jobs cost nothing.

Standby stops when the pool drains, for any reason, and

- when the site has had no room for the pool for five minutes and the pool has
  no VM: it ends at the start of those five minutes. A pool that is full of
  busy VMs keeps its standby;
- after three failed boots in a row;
- when the portal starts without a runner controller.

It starts again with the next resume, reservation or good boot. Each such window
is one `RUNNER_STANDBY` row of the project with the idle target and size it had.
An edit needs a paused pool, so it changes no window that ended before. An hourly
rule bills each hour that a window started, like a server that is deleted and
created again: two windows in one clock hour are two hours.

The default price plan has one rule for each:

| Rule | Unit, method | Prices |
|---|---|---|
| `runner_standby` | `hour`, `ADD_TO_TOTAL` | `vcpus` 0.008, `ram_gb` 0.004 (the server's rates) |
| `runner` | `minute`, `OVERWRITE_TOTAL` | `vcpu_minutes` 0.00142, `gib_minutes` 0.00018 (the sandbox's rates) |

A new plan gets them from `seed-operator.py`, and from **Apply defaults** once a
site is approved for runners. **A site that already has a price plan gets neither
by itself.** Without a rule, standby and jobs are free. Add them before you open
the feature, because a new rule also bills the windows and jobs of the running
month:

```json
{"name": "GitHub runner standby: CPU + RAM components", "pricePlanId": "<plan id>",
 "resourceType": "runner_standby", "timeUnit": "hour", "applyMethod": "ADD_TO_TOTAL",
 "prices": [{"attributeName": "vcpus", "tiers": [{"value": "0.008"}]},
            {"attributeName": "ram_gb", "tiers": [{"value": "0.004"}]}],
 "filters": [], "modifiers": []}
```

```json
{"name": "GitHub runner jobs: CPU + RAM per minute", "pricePlanId": "<plan id>",
 "resourceType": "runner", "timeUnit": "minute", "applyMethod": "OVERWRITE_TOTAL",
 "prices": [{"attributeName": "vcpu_minutes", "tiers": [{"value": "0.00142"}]},
            {"attributeName": "gib_minutes", "tiers": [{"value": "0.00018"}]}],
 "filters": [], "modifiers": []}
```

Send each to `POST /api/v1/admin/price-plan/rule`, with your own server rates in
the first. The job rule needs both prices in one rule. The console's **Add rule**
takes one price for each rule, and with such rules no job is billed. To offer
standby or jobs for free, set the prices to 0. The size's root disk is not in the
default price; `root_disk_gb` is there if you want to charge for it.
