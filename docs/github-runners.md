# GitHub runner pools: capacity preview

Open **Platform → GitHub runners** on a Proxmox project where you can manage
cloud resources. Select an active, non-GPU size with a root disk. **Preview
quota** checks the project's current quota, not GitHub access or node availability.
It does not reserve anything. A proposed `runs-on` line does not mean a runner
is online. There is no live GitHub App, VM worker or charging in this slice.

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
| `POST /{pool}/resume` | Requires renewed admission and a verified scale set. |
| `POST /{pool}/drain` | Stop new reservations; a busy VM keeps its slot until removal is proven. |
| `DELETE /{pool}` | Require paused, no live VMs, no outstanding acknowledgement and confirmed scale-set removal. Release quota. |
| `GET /{pool}/vms` or `GET /{pool}/jobs` | Live slots or the latest 50 job records by VM reservation date. Proven minutes are not an invoice. |

`GET /api/v1/admin/runners/fleet` requires both `admin:service:read` and
`admin:cloud_resource:read`. Counts are observations, never admission decisions.

## Before enabling execution

There is deliberately no operator switch to bypass the unresolved gates.
The site must supply `project.RunnerGate` backed by the **runners** App, not
repository access from Builds. Require an organization administrator's proof,
the stored project binding and an effective private-only group policy. Recheck
before each creation and at least every five minutes. GitHub enforces the
group; a policy change could allow a public job in that interval. Fork approval
settings are not checked. Only run trusted workflows: jobs have guest root.

Remaining release work includes the image build and linked smoke test, S0–S4
validation, pinned scale-set adapter and reconciliation, the isolated runner
network and firewall checks, one-time guest handoff, guest shutdown timer,
VM and address cleanup, operator setup and actual invoice rating. Do not
publish the runner image to the tenant catalog or use a project server in its
place. The planned VM pool is `proxcloud-runners`, separate from project pools.

Keep `timeout-minutes` within `longestMinutes`. The ledger allows 30 minutes
after that limit and has a separate lifetime from slot reservation of four
hours idle + one hour contingency + the job limit + 30 minutes. An early site
cutoff means LOST. Missing GitHub start or finish times and LOST jobs yield
zero proven minutes. Disk deltas represent logical VM bytes, not physical
wear; missing counters are unknown. For live execution today, use separately
managed runners, for example Actions Runner Controller in your own cluster.
