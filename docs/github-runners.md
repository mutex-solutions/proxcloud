# GitHub runner pools: capacity preview

Open **Platform → GitHub runners** on a Proxmox project where you can manage
cloud resources. Select an active, non-GPU size with a root disk. **Preview
quota** checks the project's current quota, not GitHub access or node availability.
It does not reserve anything. A proposed `runs-on` line does not mean a runner
is online. Linking an organization does not enable a VM worker or charging.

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
IDs, project network overrides and VM identities.

| Request | Result |
|---|---|
| `GET` or `GET /{pool}` | Project's pools or one pool; another project's ID gives 404. |
| `POST` | With a verified private group and site admission, reserve the maximum and create a paused pool. Otherwise 503. |
| `PUT /{pool}` | Replace sizing while paused and fully cleaned up. Name, group, organization and provider cannot change. |
| `POST /{pool}/resume` | In a qualified runtime, returns 202 and queues resume for a paused, empty pool. The controller records a new set or revalidates the owned one before activating. |
| `POST /{pool}/drain` | Stop new reservations; a busy VM keeps its slot until removal is proven. |
| `DELETE /{pool}` | Requires paused, no live VMs and no outstanding acknowledgement. If a set remains, returns 202; quota is released only after confirmed set removal. |
| `GET /{pool}/vms` or `GET /{pool}/jobs` | Live slots or the latest 50 job records by VM reservation date. `job.start` is the queue assignment time. `provenMinutes` is zero without verified execution evidence; it is not an invoice. |

`GET /api/v1/admin/runners/fleet` requires both `admin:service:read` and
`admin:cloud_resource:read`. Counts are observations, never admission decisions.
`sites` names every provider admitted at startup: `{"evidence": "pass"}` when all
cases are measured, `{"evidence": "trial", "trialUntil": "..."}` while some are
[on trial](#approve-the-image-and-the-site).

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
returns the saved organization name. Even this GET requires manage permission.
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
invalidates old grants and flows. A linker without current project manage
permission cannot authorize admission.

## Before enabling execution

A release approves no image and no site: until you [approve both](#approve-the-image-and-the-site),
every request for a VM is refused. After the portal checks the runner grant,
the site gate checks the approved site record and image digest.
For pool creation, edits, resume and each slot reservation the portal rechecks
the bound installation owner, requests only a runner-read installation token,
looks up the group by exact name and reads its [current policy](https://docs.github.com/en/rest/actions/self-hosted-runner-groups#get-a-self-hosted-runner-group-for-an-organization).
Public, ambiguous, incomplete or unverifiable inherited policies are denied.
Bindings older than five minutes cannot authorize a new slot. A live worker
must also recheck before each credential and at least every five minutes, even
without new reservations; no such worker is enabled here. GitHub enforces the
group; a policy change could allow a public job in that interval. Fork approval
settings are not checked. Only run trusted workflows: jobs have guest root.

The internal listener uses the pinned GitHub Actions scale-set SDK. It stores
events before acknowledging their message. Opening a session refreshes demand
without moving the cursor; an empty poll changes neither. While a pool needs
slots or has VMs starting or removing, the listener waits at most five seconds
for a message before continuing VM work. Reservations still go through the
project quota and slot checks.
Each pass rechecks the private group and uses the fresh proof only if it
matches the stored binding. Quiet pools do not need a new VM reservation to
keep polling, resuming, or draining. The bridge never adopts an unrecorded
scale set. After an interrupted create it checks the bound group: if the name
is unused, the controller clears the pending create so it can retry with fresh
admission. If the name is taken, the controller logs the pool and GitHub scale
set ID and keeps the reservation. A GitHub administrator should verify that
the set is an unused remnant of this pool before removing it in GitHub. Drain
normally requires confirmed deregistration before the VM can be removed. A
set-backed pool stays `DRAINING` until its last slot is gone and GitHub returns
an empty poll, so queued terminal events are processed before it pauses. A
stopped guest is not by itself proof of site loss. Matching delayed events can
settle its job without reviving the VM or reversing a confirmed site loss.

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
the group does not have to be private to remove its runners. After two confirmed
installation losses, owned idle VMs may be removed without GitHub confirmation.
Busy jobs are left to finish or reach their existing deadline. If registration
cleanup was unavailable, check GitHub for leftovers. Restore access to the
bound installation to let the listener finish the drain, and request resume
only after the pool is paused and the group is private again.

The controller scans bounded pool pages, lets other organizations proceed when
one installation rate limits, and cancels its passes on shutdown. Pending
resume and delete appear as `operation` on a pool read; ordinary drain does not
automatically resume. `PROXCLOUD_GITHUB_RUNNER_CONTROLLER=true` requests the
controller but does not qualify a site. Startup attaches the gate, runner
address allocator and SDK registrar only when an approved site record and an
approved image exist. Setting the flag alone leaves VM execution unavailable.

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
   image with exactly this digest can now be imported, tested and published
   through [Template updates](template-updates.md) (`PROXCLOUD_TEMPLATE_UPDATES_VM_ENABLED=true`
   and the GitHub token of the package). No site record is needed for that.
   After a restart without the digest, imports, smoke tests and publication of
   the image are refused. A smoke test that was already queued fails with
   `runner_image_not_approved`; the VM of an interrupted test is still removed.
2. Write the site file, set `PROXCLOUD_GITHUB_RUNNER_CONTROLLER=true` and restart.
   A record that is not approved is refused, and the log line names its
   commitment. Check the record, add that commitment to `commitments` and
   restart once more. Any later change of the record has another commitment
   and needs a new approval.

An unknown field, a short digest, a tag instead of a digest or a duplicate
refuses the approvals file: the portal starts, the log says why, and nothing in
the file is approved. The digest and commitments in force go to the log and to
the audit trail at every start (`GITHUB_RUNNER_APPROVALS`). No API request,
image tag or project setting can approve anything.

Each path is absolute and leads to a regular file of at most 512 KiB that only
its owner may write; read permission and symbolic links do not matter. A mounted
Kubernetes Secret fits as it is:

```yaml
api:
  extraEnv:
    - {name: PROXCLOUD_GITHUB_RUNNER_APPROVALS_FILE, value: /etc/proxcloud/runners/approvals.json}
    - {name: PROXCLOUD_GITHUB_RUNNER_SITE_FILE, value: /etc/proxcloud/runners/site.json}
  extraVolumes:
    - name: runners
      secret: {secretName: proxcloud-runners}
  extraVolumeMounts:
    - {name: runners, mountPath: /etc/proxcloud/runners, readOnly: true}
```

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

Keep the site file out of Git and deployment logs. Each site record needs an
independent 256-bit random nonce. Its content cannot authorize itself: the
runtime compares the versioned canonical record commitment against the approved
list before using any of its fields. The list that ships with a release,
`internal/platform/project/runner-site-evidence-v1.json`, is empty. Dates are
rechecked even in a process started before expiry: one expired case on any node
ends new work on the whole site, as it would after a restart.
Each record binds the provider revision and cluster, the
exact node and installed Proxmox manager, local store type, full OCI manifest
digest, pre-publication smoke and published config digests, and dedicated
`pcrunzon`/`pcrunnet` topology fingerprint. It needs dated, expiring evidence
for S0, all S1 cases (a)–(l), S2, S3 and S4, each valid for at most 90 days. An old partial S1 result, fake
test, public image tag or unverified digest is not approval. The site supplies
the pre-existing `proxcloud-runners` pool (comment `proxcloud: managed runner VMs`)
and dedicated SDN objects; qualification never creates or changes them. Provider
updates, firewall/topology drift and changes to the published template digest
require review before new work can use them. The template version is the
12-digit PVE `pc-v-` timestamp, while the managed import retains the full
14-digit build timestamp and full manifest digest. Live readback is not a packet test.

The stopped, detached linked clone in `proxcloud-runners` is not a job-ready
guest. Execution still requires an approved site record with every case S0–S4
and an approved image. None are enabled by registration or by default.

For a qualified site, `ReconcileRunnerVM` reserves a runner-only IPv4 lease
for the exact slot, provider generation, cluster, VMID and SMBIOS UUID. The
site must separately provision and qualify `pcrunnet` in `pcrunzon` (simple,
SNAT, no DHCP). This is not a project network. Before boot and handoff the
reconciler checks the current image, store, VM config, firewall state and the
lease. Only one firewall-enabled NIC and its pinned /32 are accepted. Rules
must match the fixed ordered drops for IPv6, non-public and site addresses,
then DNS to the approved resolver and IPv4 TCP 80/443; both policies are DROP.
Configuration readback is **not** evidence that packets are filtered on a
real host. The operator must qualify this network and provide all sensitive
site ranges, including externally routed addresses.

The remaining lifetime is rounded down and written into SMBIOS without
changing the UUID. After the guest check, the reservation records a mint
intent, then the returned runner ID and a handoff intent **before** the only
permitted guest write. No further guest-agent call, restart, retry of mint,
or replay of that handoff is allowed. The blob is neither returned nor stored
in project documents. GitHub registration alone does not mean online; an
exact runner ID and verified status (or an ID-matched job-start event) are
needed. If a mint was interrupted before handoff, the controller removes the
unused VM first, then looks up the exact reserved runner name in the recorded
scale set. An empty lookup releases the slot and address. If the registration
exists, the controller records its matching ID before attempting to remove it;
only a verified offline, non-busy registration is eligible. Lookups that fail
or disagree keep the reservation. An ambiguous removal is not replayed. At the
hard cutoff a GitHub outage does not extend VM life, but the slot and address
stay held until registration and VM/disk absence are proven. These paths have
only fake-provider evidence; no live runner is offered.

### Private runner image (not released)

`ubuntu-2404-runner` is an explicit private assembly target, not a public OS.
The [versioned build inputs](private-runner-release.md) pin the runner, Go, the
Ubuntu cloud image and the preloaded Docker images. Packer checks SHA-256 before
unpacking the runner and Go, preloads public Docker images by digest, and
installs Git, Docker, buildx and Compose. The Docker and container-builder
configs use `mirror.gcr.io`. A completed build is only a detached export
candidate: it cannot set `pc-public` or `pc-runner-image`, or prune old templates.
No weekly workflow or artifact was published by this change.

The template-update contract recognizes exactly this Ubuntu derivative. An
**OCI manifest digest** must be [approved](#approve-the-image-and-the-site) before any
runner import or publication. Import is staged. On the exact staged template
and local LVM-thin or ZFS store, the normal full-clone boot/cloud-init/growth
smoke must pass and clean up before a second, linked clone (no target store).
The second check uses only Proxmox's cloud-init drive, no injected key or
password. It checks the guest contract, writes one non-secret launcher canary
and observes power-off from the host. A changed template digest, unfinished
cleanup, warnings or a missing linked verdict cannot publish. Publication
uses the private marker only; withdrawal removes it. Destructive retirement
is refused pending an authoritative check of outstanding runner reservations.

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

Keep `timeout-minutes` within `longestMinutes`. The ledger allows 30 minutes
after that limit and has a separate lifetime from slot reservation of four
hours idle + one hour contingency + the job limit + 30 minutes. An early site
cutoff means LOST. Missing verified execution clocks and LOST jobs yield
zero billable minutes. The pinned listener SDK gives `runnerAssignTime`, not
an independent job start, even in an authenticated `JobStarted` delivery.
That clock remains for lifecycle only, regardless of site approval. Billing
would require an independently authenticated terminal job record joined to
the exact scale set, delivery, runner, repository, run and job. The runner
App does not have Actions read access, and no such source is configured. Before
wiring one, review the identity join and validate it in S1(l) on the exact
approved pin; do not add token permissions or a webhook as a fallback without
review. No site, image pin, or standby rate was enabled. Disk deltas represent logical VM bytes, not physical
wear; missing counters are unknown. For live execution today, use separately
managed runners, for example Actions Runner Controller in your own cluster.
