# Metal worker preflight (operator only)

This check answers one question: **do the portal and providers currently agree that a delivered machine and a managed cluster share a private subnet, with room for one more worker under the 15-worker limit?** It does not bind the machine, reserve capacity or authorize a join. The answer can become stale immediately.

Enable `PROXCLOUD_METAL_WORKER_CHECK_ENABLED=true` only with the [operator delivery workflow](metal-delivery.md) enabled. Deploy the GPU inventory schema first: a recorded inventory with zero cards is required. No inventory, including a lease made before the machine was classified, is not proof of a CPU-only machine.

`POST /admin-api/v1/metal/leases/{id}/worker-check` accepts the enabled `project_id`, current lease `generation` and `revision`, and portal `cluster_row_id` (not the cluster name, URL or Node UID). A `200` returns the Application UID, maximum VM worker count and `join_authorized: false`. No receipt or cluster credential is created. A different project, site, compute registration, pool, VNet, subnet, gateway, IP owner or incomplete read prevents a successful answer. A disabled check is not mounted.

The VM ceiling includes the larger of the chart and live MachineDeployment maxima per placement. All expected deployments must be present and settled, none may be retiring, and at least one VM replica must be ready. Fourteen VM slots can pass; fifteen cannot. The check compares the cluster's worker pool with the existing `k8s:` IPAM reservations; the separate `metal:` address must not be in that pool. It does not count a physical machine as a VM, spend VM quota or change CAPMOX addresses.

**Do not enroll a worker from this result.** There is no pending or active worker binding in this version. Cluster deletion, upgrades, return and ordinary VM scaling retain their existing behavior. A later binding milestone must serialize those writers, queued release and periodic cleanup with bind/detach; enforce capacity for the life of the binding; qualify the wire and VM-only workload/storage/announcement controls; and verify independent bootstrap approval and revocation before enabling join. No join, drain, detach, token, peer rule or hardware action is performed by this endpoint.

### Planning holds and rollout safety

The primary database has a separate ledger for **never-joined** planning holds. Each records a request ID, lease generation and revision, machine, exact network binding, cluster provider, row, external ID, Application UID, worker ceiling and operator. Only one hold can be open for either a lease or a cluster. Existing holds fence VM group and chart changes, worker replacement/pruning and physical return even when the operator routes are off. A reused cluster name or uncertain ledger read does not free the name.

The intent writer is not mounted until every replica has the cluster generation/delete receipt, cascade and cleanup fences. Preflight alone never creates a hold. Cancellation is not detachment: it needs the exact original request and independent references showing the machine **never** joined and has no cluster access. Keep the hold if either fact is unknown. No timer, missing VM, missing Node, or permission to delete is evidence of safe detach.
