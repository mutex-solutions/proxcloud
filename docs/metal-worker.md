# Metal worker preflight (operator only)

This check answers one question: **do the portal and providers currently agree that a delivered machine and a managed cluster share a private subnet, with room for one more worker under the 15-worker limit?** It does not bind the machine, reserve capacity or authorize a join. The answer can become stale immediately.

Enable `PROXCLOUD_METAL_WORKER_CHECK_ENABLED=true` only with the [operator delivery workflow](metal-delivery.md) enabled. Deploy the GPU inventory schema first: a recorded inventory with zero cards is required. No inventory, including a lease made before the machine was classified, is not proof of a CPU-only machine.

`POST /admin-api/v1/metal/leases/{id}/worker-check` accepts the enabled `project_id`, current lease `generation` and `revision`, and portal `cluster_row_id` (not the cluster name, URL or Node UID). A `200` returns the Application UID, maximum VM worker count and `join_authorized: false`. No receipt or cluster credential is created. A different project, site, compute registration, pool, VNet, subnet, gateway, IP owner or incomplete read prevents a successful answer. A disabled check is not mounted.

The VM ceiling includes the larger of the chart and live MachineDeployment maxima per placement. All expected deployments must be present and settled, none may be retiring, and at least one VM replica must be ready. Fourteen VM slots can pass; fifteen cannot. The check compares the cluster's worker pool with the existing `k8s:` IPAM reservations; the separate `metal:` address must not be in that pool. It does not count a physical machine as a VM, spend VM quota or change CAPMOX addresses.

**Do not enroll a worker from this result.** Preflight alone does not change cluster deletion, upgrades, return or VM scaling. There is no physical binding, join, drain, detach, token, peer rule or hardware action. Wire qualification, VM-only workload/storage/announcement policy and independent bootstrap approval and revocation are still required before a join can be supported.

### Planning holds and rollout safety

The primary database has a separate ledger for **never-joined** planning holds. Each records a request ID, lease generation and revision, machine, exact network binding, cluster provider, row, external ID, Application UID, worker ceiling and operator. Only one hold can be open for either a lease or a cluster. Existing holds fence VM group and chart changes, worker replacement/pruning and physical return even when the operator routes are off. A reused cluster name or uncertain ledger read does not free the name.

Deploy this version, including the cluster generation, cascade and cleanup fences, on **every API replica and release/sweep worker** before enabling `PROXCLOUD_METAL_WORKER_INTENT_ENABLED=true` alongside worker preflight. Do not downgrade any writer while a hold exists. A new hold is accepted only for a confirmed, nondeleting registered cluster on the attested management target; legacy/unconfirmed clusters cannot be adopted by name. A hold protects the existing VM capacity ceiling; it does not allocate a host to Kubernetes or stop an autoscaler operating within that ceiling.

1. `POST /admin-api/v1/metal/leases/{id}/worker-intents` with the same preflight fields plus `application_uid` from the check and a unique opaque `request_id`. Current observations are checked again; a previous check result is not authority. `201` records a hold; an exact retry returns the existing record. A changed generation, UID, occupied slot or uncertain read refuses the write.
2. `GET /admin-api/v1/metal/leases/{id}/worker-intents/{request_id}` returns the stored record, including cancellation if any. Disabling the routes does not remove guards or holds.
3. To cancel **only a never-joined intent**, `POST` the original fields plus `never_joined_ref` and `no_cluster_access_ref` to `/admin-api/v1/metal/leases/{id}/worker-intents/{request_id}/cancel`. These are independent operator evidence references, not credentials. Keep the hold if either fact is unknown. Cancellation is not detachment: no timeout, missing VM, missing Node, or permission to delete proves access is gone. An exact cancellation retry only returns the prior decision; it cannot reopen or cancel a newer intent.

Create and cancellation each advance the lease revision and append a receipt in the same transaction. Get a fresh revision before starting another intent; delayed requests for the prior revision cannot take the slot again.
