# Infrastructure as code: the project API contract

This guide is for CLI and provider authors. It describes the product API, **not a published Terraform,
OpenTofu or Pulumi provider**. The provider binary, its SDKs and their release checks are independent of
the portal release. Do not assume that a particular provider version, registry entry or command exists.

## Before planning

1. Use a dedicated [project principal](api.md#project-service-accounts). Use a `read` token to plan and a
   `manage` token for writes. Keep both credentials outside state. Avoid credential-returning actions in
   plans; a project token cannot use the account's SSH key library.
2. Read `GET /api/v1/project/{project}/resource-types`. Require the [API level](api.md#api-level) on
   **every replica** before using a numbered feature. Level 3 enables project-token public network reads,
   4 adds plan fields, 6 adds whole-set comparisons and 7 identifies the create-key lookup contract. Verify
   the job worker rollout separately. Level 7 does **not** attest to `converged`, `ifNoBackups`, volume UID
   qualification or registration of a specific database or cluster.
3. For a new order, match the resource kind and region to one entry. Require an explicit service if ambiguous.
   Use that entry's `serviceId` and `region` in `x-service-id` and `x-region-id`; `location` groups related services
   but is not the target of a write. The service decides the region: `x-region-id` does not choose another one, and
   only a database restore checks it. Compute and managed Kubernetes services can have different IDs. Do not
   reselect a service for a verified existing row when an offer closes or when discovery defaults change.
4. Bind state to project and resource row ID, retaining type, service and external ID for comparison.
   `GET /api/v1/project/{project}/cloud/{row}` reads one row. `POST /api/v1/project/{project}/resource?type=SERVER`
   lists project rows; check the service on each result and read all pages. A 404 can also mean the caller
   cannot see the project or that the cache row changed. Never discard a data-bearing resource solely on 404.

For an imported server read the **detail** row: `data.server.networkIds` maps NIC slots to network IDs,
and `data.server.securityGroupIds` contains external group IDs. `"unavailable"` is not empty. Read allowed
public networks from `GET /api/v1/project/{project}/public-networks` with the intended compute service.
For security groups require `data.securityGroup.rulesReadback: "live"` on the detail GET. Neither a cached
list nor a missing marker proves that a rule is absent. After a rule write, compare the returned `result.rules`
and read the group again. If either result is unavailable, stop and reconcile rather than repeating an add.
For buckets require `data.objectLockReadback: "live"` together with a boolean `data.objectLockEnabled` on
the detail GET. Neither a cached value nor a missing marker proves the bucket's current lock setting. For Kubernetes compare customer
`data.cluster.allowed_cidrs`, not the provider's maintenance ranges. Do not claim that an import verified
an original password or user data. Stop on ambiguous identity or missing required inputs.

## Recovering a lost create response

Save a new random UUID and the intended project, principal, service and request before the first
`POST /api/v1/project/{project}/cloud`. Use the UUID as `Idempotency-Key`. Disable automatic HTTP body
replay. A 2xx without a row, a 5xx or a dropped connection is **not** a reason to send a fresh create.

Use `GET /api/v1/project/{project}/cloud/creates/{key}` with the same issuer and subject. An example reply:

```json
{"data":{"state":"DONE","resourceId":"row-123","serviceId":"compute-a","type":"SERVER"}}
```

| Result | Next step |
|---|---|
| `DONE` | Save `resourceId`, verify type and service, then read the row until the operation finishes. |
| `IN_PROGRESS` | Delay by `Retry-After` and poll the key again. |
| `FREE` | Only within the original 24-hour retention window, with verified rollout and the same principal, retry the same key, bytes and service. |
| `UNCERTAIN`, unknown state or lookup failure | Keep the key and any identifiers. Stop and reconcile; never adopt a disk by slot or a database by name. |

The original `externalId`, when known, is a recovery hint. It does not prove which current object owns
the data. `422` means the key was reused for a different request. An uncertain key does not automatically
expire. See [creating once](api.md#creating-a-resource-once-idempotency-key) for the full retention contract.

## Updates and waits

- For `SET_NODE_GROUPS`, send the last read `data.cluster.node_groups` as `data.expected.nodeGroups`
  (read-side names such as `flavor_id`). Send the replacement as `data.nodeGroups` (write-side `flavorId`).
- For `UPDATE_CONFIG`, copy **both** `listeners` and `pools` from the row's `data.loadbalancer` into
  `data.expected`, including order, nulls and nested fields. The new complete lists go alongside `expected`.
  A stale baseline returns `409`: read and review a new plan, not a blind retry.
- A server `202` can mean `BUILD`. Poll the original row, check `data.server.status` and `fault.message`,
  and stop on `ERROR`. `SHUTOFF` with a fault after a create is a server that was made but did not start: start it, do
  not create it again. `data.createUncertain` requires reconciliation. A tenant load balancer must match
  the intended configuration **and** report `data.loadbalancer.converged: true`. `ACTIVE` alone is insufficient.
- Serialize network changes per site and disk/server changes per server. On a documented pre-write lock
  refusal, honor `Retry-After`; do not retry an arbitrary conflict. Use bounded polling and retain state
  on timeout. A cluster or database read can trigger reconciliation; share list reads where practical.

## Deletion and adoption

Default to protecting data-bearing resources, including after import. A server's backups normally die with
it. Have a recovery copy elsewhere. Save `data.pveUUID` only from a server detail response where both attachment
fields were verified. At API level 8 or higher, send the original `x-service-id` and
`DELETE /api/v1/project/{project}/cloud/{row}?type=SERVER&ifNoBackups=true&ifServerUUID={uuid}`.
Never refresh a mismatching UUID into the same plan, send `deleteVolumes=true` on behalf of another resource,
or retry without the guards. A lower level ignores the unknown parameter: do not send the delete there, and do not
run a plan while the portal is being updated.

[Registered databases](managed-dbaas.md#database-lifecycle-registration) and
[registered VM-worker clusters](managed-k8s.md#optional-cluster-lifecycle-registration) keep `DELETING` through Kubernetes
cleanup. Require API level 9 or higher on every replica before relying on the lifecycle read for import or teardown:
`GET /api/v1/project/{project}/cloud/{row}?lifecycle=true&serviceId={service}&type={kind}`. Verify the returned
`projectId`, `id`, `serviceId` and `type` before using `state`. A confirmed live Kubernetes row also returns
its recorded `computeServiceId`. Resolve the bridge from the ordinary cluster detail on that compute service,
not on the current default from discovery.

`REGISTERED` identifies a confirmed live row. Keep the binding on `CREATE_UNCONFIRMED`; `LEGACY` does not
support the registered cleanup contract. Keep dependencies while the row is `DELETING`, even if the ordinary
row has `releaseVerifiedAt`. Only a matching `RELEASED` proves final marker removal, even if no earlier poll
observed `DELETING`. Neither that nor the billing cutoff `deleteAcceptedAt` certifies physical storage erasure.
Keep state on an unknown response, timeout or `404`: a legacy row may disappear before teardown is complete.

For adoption, freeze competing writers, back up state, import only verified IDs, and require two consecutive
empty plans before enabling writes. To stop management, retain the resources, remove their declarations and
state bindings together and verify an empty plan before revoking the automation credential.

## Candidate acceptance

Before advertising compatibility, record the exact product candidate, provider binary and engine versions.
In a disposable project, verify read-only planning, create and public reachability, two no-change plans,
lost-response recovery with a new client process, import into empty state, stale-update conflicts, guarded
deletion and cleanup. Check backend inventories for duplicates and leftovers. Repeat on Terraform, OpenTofu
and Pulumi using the same provider binary. An unrun engine or resource is not a passing result.
