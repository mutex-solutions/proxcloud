# Projects

Manage cloud projects. Base path: `/admin-api/v1/projects`.

## The project object

| Field | Type | Description |
|---|---|---|
| `id` | string | Project id. |
| `name` | string | Display name. |
| `status` | string | Project status. Newly created projects are `DISABLED`; provisioning sets `ENABLED`, and so does a member opening one under an `ACTIVE` billing profile or with billing unconfigured. |
| `organization_id` | string | Owning organization. |
| `billing_profile_id` | string | The **effective** billing profile: the project's own, or the owning organization's when the project has none. |
| `provisioned_services` | array | Always present. One entry per provider binding: `service_id`, `provider` (`PROXMOX`, `CEPH_S3`, `RUSTFS`, `TRUENAS`, `POWERDNS`, `DNS_HOSTED`, `KAMAJI`, `DBAAS` or `SANDBOX`), `region`, and `pool` (the project's PVE pool; Proxmox bindings only). Empty fields are omitted. |
| `deletion_wait` | object | Only while the deletion waits for images that may still be being uploaded to the container registry: `reason` (`REGISTRY_UPLOADS`), `message` and `until`, at most half an hour ahead. Nothing is charged meanwhile. |
| `members` | array | Always present. Each entry has `sub`. |

## GET /admin-api/v1/projects

Lists projects, paginated.

| Parameter | Type | Required | Description |
|---|---|---|---|
| `organization_id` | string | no | Filter by owning organization. |
| `billing_profile_id` | string | no | Filter by the project's own billing profile id. |
| `member_sub` | string | no | Only projects the given `sub` belongs to. |
| `status` | string | no | Exact status match (e.g. `ENABLED`, `DISABLED`). |
| `limit` | integer | no | Page size (default 50, max 500). |
| `marker` | string | no | Keyset cursor. |

```bash
curl --aws-sigv4 "aws:amz:us-east-1:execute-api" \
  --user "pk<access-key-id>:sk<secret-key>" \
  "https://<host>/admin-api/v1/projects?organization_id=665f2a1bb8d34a0012340001"
```

Response `200`:

```json
{
  "data": [
    {
      "id": "665f3b0cb8d34a0012340010",
      "name": "production",
      "status": "ENABLED",
      "organization_id": "665f2a1bb8d34a0012340001",
      "billing_profile_id": "665f2a1bb8d34a0012340002",
      "provisioned_services": [
        {
          "service_id": "665f0000b8d34a0012340099",
          "provider": "PROXMOX",
          "region": "default",
          "pool": "pc-665f3b0cb8d34a0012340010"
        }
      ],
      "members": [
        { "sub": "user-9c4d1a2b3e4f5a6b7c8d9e0f1a2b3c4d" }
      ]
    }
  ]
}
```

## GET /admin-api/v1/projects/{id}

Fetches one project. Response `200`: `{ "data": { ...project } }`.

Errors: `404 NOT_FOUND`.

## DELETE /admin-api/v1/projects/{id}

Deletes a project with everything in it: servers and their disks and backups, buckets with their objects, databases, Kubernetes clusters, functions, sandboxes, file shares, DNS zones, networks and public addresses. It is the console's **Delete now**: there is no grace period and no cancel, and it cannot be undone.

The request only hands the project to the deletion job, which runs every minute. It closes the project's final billing interval, then removes its cloud resources and the project. Poll `GET /admin-api/v1/projects/{id}` until it answers `404`. If resources remain after teardown with a retryable deletion path, the job retries after 10 minutes, then 30 minutes, then hourly. The `project_deletion_incomplete` log shows the next attempt or asks for operator action. While the teardown only waits for work that is under way, such as a cluster release, the job looks again every minute and logs no alert. If it still waits four hours after the deletion was scheduled, each look logs `project_deletion_incomplete` as an error with what it waits for. Bills, usage, the billing profile and audit events are kept.

Response `202`: `{ "data": { ...project } }`.

| Status before | Answer |
|---|---|
| `ENABLED`, `DISABLED`, `SCHEDULED_FOR_DELETION` | `202` with the project `DELETE_IN_PROGRESS`. |
| `DELETE_IN_PROGRESS` | `202` with the project as it stands. If a retry is delayed, this request makes it due on the next sweep and is audited. If it is already due, nothing is written and there is no new audit event. |
| `DELETED` | `202` with the project as it stands if only its document is left. If resources remain, this request queues another teardown and answers `DELETE_IN_PROGRESS`. Resolve any reported ownership or provider issue first. |

A retry does not override a deletion hold, repeat the final charge, or send another customer notice.

Errors:

| Status | Condition |
|---|---|
| `400 BAD_REQUEST` | `The project could not be deleted. Send the request again.`: the database part failed. |
| `404 NOT_FOUND` | Project doesn't exist, or its deletion is complete. |
| `409 CONFLICT` | `The project changed meanwhile. Try again`: its status changed while the request ran. |
| `409 PROJECT_DELETION_UNAVAILABLE` | The deletion job does not run on this installation (the job scheduler is off). Nothing was changed. |

## POST /admin-api/v1/projects

Creates a project. Without a `provision` block the project is stored as `DISABLED`, with no members and no provisioned services; with one, provisioning runs right after the save and the fully provisioned project is returned.

| Field | Type | Required | Description |
|---|---|---|---|
| `name` | string | yes | Display name. Not empty and not only spaces; leading and trailing spaces are removed. |
| `organization_id` | string | yes | Owning organization id. Must reference an existing organization. |
| `billing_profile_id` | string | no | Must reference an existing billing profile. |
| `provision` | array | no | Non-empty ⇒ provision onto the platform cloud immediately after creation: bootstrap onto the Proxmox provider (project pool, default security group, default quota), then set the project `ENABLED`. |

Response `200`: `{ "data": { ...project } }`.

Errors:

| Status | Condition |
|---|---|
| `400 BAD_REQUEST` | Malformed body; `name is required`: `name` is missing, empty or only spaces; `organization_id is required`: `organization_id` is missing or empty; `The project could not be created. Send the request again.`: the database part failed; or provisioning failed: the project is already stored, so provision it again with `POST /admin-api/v1/projects/{id}/provision`. |
| `404 NOT_FOUND` | `Organization not found`, or `Billing profile not found`. |
| `501 NOT_IMPLEMENTED` | `provision` was supplied but no platform cloud is configured on this deployment. |

The checks run in this order, and each refusal before provisioning stores nothing: the body, `name`, `organization_id`, the `501`, the organization, the billing profile.

## POST /admin-api/v1/projects/{id}/provision

Provisions an existing project onto the platform cloud. It bootstraps the project onto the Proxmox provider (project pool, default security group, default quota) and sets the project `ENABLED`, ending an operator's disable. Returns the refreshed project, including its new `provisioned_services` entry. A `DISABLED` project that is already provisioned stays `DISABLED`: enable it from the console, which also resumes its VMs.

One provider failing does not fail the call: the answer is 200 when the project got onto another provider, with what failed under `provision_failures` (`service_id`, `message`, `at`), retried when the project is next opened. It is 400 when the project is on no provider.

No request body.

Response `200`: `{ "data": { ...project } }`.

Errors:

| Status | Condition |
|---|---|
| `400 BAD_REQUEST` | Provisioning failed. |
| `404 NOT_FOUND` | Project doesn't exist. |
| `501 NOT_IMPLEMENTED` | No platform cloud is configured on this deployment. |

> Note: no per-user credentials are created on the cluster. Members reach the project's resources through ProxCloud, which scopes every call to the project's pool.
