# Metal workers: check, hold, bind and detach (operator only)

This check answers one question: **do the portal and providers currently agree that a delivered machine and a managed cluster share a private subnet, with room for one more worker under the 15-worker limit?** It does not bind the machine, reserve capacity or authorize a join. The answer can become stale immediately.

Enable `PROXCLOUD_METAL_WORKER_CHECK_ENABLED=true` only with the [operator delivery workflow](metal-delivery.md) enabled. Deploy the GPU inventory schema first: a recorded inventory with zero cards is required. No inventory, including a lease made before the machine was classified, is not proof of a CPU-only machine.

`POST /admin-api/v1/metal/leases/{id}/worker-check` accepts the enabled `project_id`, current lease `generation` and `revision`, and portal `cluster_row_id` (not the cluster name, URL or Node UID). A `200` returns the Application UID, maximum VM worker count and `join_authorized: false`. No receipt or cluster credential is created. A different project, site, compute registration, pool, VNet, subnet, gateway, IP owner or incomplete read prevents a successful answer. A disabled check is not mounted.

The VM ceiling includes the larger of the chart and live MachineDeployment maxima per placement. All expected deployments must be present and settled, none may be retiring, and at least one VM replica must be ready. Fourteen VM slots can pass; fifteen cannot. The check compares the cluster's worker pool with the existing `k8s:` IPAM reservations; the separate `metal:` address must not be in that pool. It does not count a physical machine as a VM, spend VM quota or change CAPMOX addresses.

**Do not enroll a worker from this result.** Preflight alone does not change cluster deletion, upgrades, return or VM scaling. The check itself makes no token, peer rule or hardware action. [Binding](#bind-the-machine) prepares the cluster and the network for the machine; it still makes no credential and joins nothing. [Detaching](#detach-the-machine) takes both back.

### Planning holds and rollout safety

The primary database has a separate ledger for **never-joined** planning holds. Each records a request ID, lease generation and revision, machine, exact network binding, cluster provider, row, external ID, Application UID, worker ceiling and operator. Only one hold can be open for either a lease or a cluster. Existing holds fence VM group and chart changes, worker replacement/pruning and the isolation of a returned machine even when the operator routes are off. One change passes a planning hold: the platform update that moves a cluster from an older chart onto the provider's pinned chart, 0.3.5 or later, because binding needs that chart. The return itself can be recorded while a hold is open. A reused cluster name or uncertain ledger read does not free the name.

Deploy this version, including the cluster generation, cascade and cleanup fences, on **every API replica and release/sweep worker** before enabling `PROXCLOUD_METAL_WORKER_INTENT_ENABLED=true` alongside worker preflight. Do not downgrade any writer while a hold exists. A new hold is accepted only for a confirmed, nondeleting registered cluster on the attested management target; legacy/unconfirmed clusters cannot be adopted by name. A hold protects the existing VM capacity ceiling; it does not allocate a host to Kubernetes or stop an autoscaler operating within that ceiling.

1. `POST /admin-api/v1/metal/leases/{id}/worker-intents` with the same preflight fields plus `application_uid` from the check and a unique opaque `request_id`. Current observations are checked again; a previous check result is not authority. `201` records a hold; an exact retry returns the existing record. A changed generation, UID, occupied slot or uncertain read refuses the write.
2. `GET /admin-api/v1/metal/leases/{id}/worker-intents/{request_id}` returns the stored record, including cancellation if any. Disabling the routes does not remove guards or holds.
3. To cancel **only a never-joined intent**, `POST` the original fields plus `never_joined_ref` and `no_cluster_access_ref` to `/admin-api/v1/metal/leases/{id}/worker-intents/{request_id}/cancel`. These are independent operator evidence references, not credentials. Keep the hold if either fact is unknown. Cancellation is not [detachment](#detach-the-machine): no timeout, missing VM, missing Node, or permission to delete proves access is gone. An exact cancellation retry only returns the prior decision; it cannot reopen or cancel a newer intent. A hold can also be cancelled after the return of its machine was authorized: the isolation waits for that.

Create, cancellation and the first bind each advance the lease revision and append a receipt in the same transaction. Get a fresh revision before starting another intent; delayed requests for the prior revision cannot take the slot again.

### Bind the machine

`POST /admin-api/v1/metal/leases/{id}/worker-intents/{request_id}/bind` (no body) turns a planning hold into a binding. It needs:

- cluster chart 0.3.5 or later. Apply the cluster's platform update first; an update of the portal alone does not change an installed cluster;
- the [worker firewall](managed-k8s.md#worker-firewall) on, with every VM worker behind it;
- a verified port of the lease, open to the project's network, and an IPv4 address of the cluster API.

The call repeats the preflight checks, records the state `joining` with the machine's future node name, and then does this in order:

1. **Placement.** The cluster's Application gets the value `metalWorker`, and nothing else changes in it. VM workers get the label `node-restriction.kubernetes.io/proxcloud-vm=true`, in place, without a replacement. The storage drivers' node pods, the MetalLB speaker and the address announcement run on VM workers only. If the cluster API accepts only some addresses, the machine's address is added.
2. **Admission.** Policies in the tenant cluster refuse the machine's node without the taint `proxcloud.io/metal=true:NoSchedule` and the label `node.kubernetes.io/exclude-from-external-load-balancers=true`; the ProxCloud load balancer leaves out a node with that label. A pod that tolerates the taint may use only `emptyDir`, `secret`, `configMap`, `projected` and `downwardAPI` volumes, without host network, host PID or host IPC. DaemonSet pods for other nodes and pods that select the VM label are not affected.
3. **Network.** Once the cluster shows all of this, its security group gets the six rules workers have for each other, from the machine's address alone. The machine's port gets the same six from the VM workers, and TCP 6443 and 8132 to the cluster API. All of these rules carry the comment `pc-metal-worker:<lease id>`. The project cannot add, edit or delete one, and no VM's address filter changes.

The first call answers `409` with "Metal worker placement is syncing". Send it again until it answers `200` with `"state": "joining"`, which takes as long as the cluster needs to apply the change. Every repeat continues where the last one stopped, and the message names the step it waits for. After a restore of a database it answers `409` until [Metal is open again](metal-delivery.md#when-the-engine-or-the-portal-lost-its-database).

| State | Meaning |
| --- | --- |
| `planned` | The hold of above. It can be cancelled. |
| `joining` | Bound. Policy and network rules are being made or are complete. |
| `active` | The machine is a node. |
| `leaving` | It is being [detached](#detach-the-machine). |
| `released` | Detached. The lease and the cluster are free for another hold. |

In `joining`, `active` and `leaving` the cluster cannot be upgraded, scaled or deleted (`409`), the worker firewall cannot be removed, the hold cannot be cancelled and a returned machine is not isolated. In `active` a return is not even recorded (`409`): it would close the port, and the machine could not be drained any more. Bind only a cluster that can stay as it is until the machine is detached.

Joining the node is not part of this version. The limit stays 14 VM workers and one machine.

### Detach the machine

`POST /admin-api/v1/metal/leases/{id}/worker-intents/{request_id}/detach` with `evidence_ref` (a new reference of yours) and `force` (normally `false`) takes the machine out of the cluster. It is also the way out of a binding whose machine never joined. The machine is not erased or returned: the lease goes on, and the customer's files stay.

The answer is `202`. The work runs in the background, goes on after a restart of the portal, and cannot be stopped. Read it with the `GET` of the hold: `state` is `leaving`, and `detach` has the `step` and what it is `waiting_for`.

| `step` | What happens |
| --- | --- |
| `drain` | The node is cordoned and its pods are evicted. Pods of DaemonSets stay. A pod without a controller is not made again elsewhere. When a pod disruption budget refuses, the detach waits and names the pods. It also waits while a volume is attached or mounted on the machine, or while the kubelet does not answer. |
| `reset` | The answer has `reset_script`. Run it on the machine as root. It stops the kubelet, runs `kubeadm reset` and removes the state of the pod network. Then restart the machine. The detach goes on when the node is no longer ready. |
| `fence` | The firewall rules between the machine and the VM workers are removed on both sides. The machine's port VM drops everything to the cluster API address, also on open connections. Then the node is deleted, if it still is the one that joined, and the cluster gets its own placement and address announcement back. |

The state becomes `released` only after the node and the rules are read back as gone and ArgoCD has applied the cluster without the machine. From then on the cluster can be upgraded, scaled and deleted, and the machine can be returned or bound again. A binding whose machine never joined goes through these steps without a wait for you.

**The machine is dead or cut off.** Send `force: true`, also during a detach that waits, then with another `evidence_ref`. It skips `drain` and `reset`, never `fence`. Nobody has then checked that the pods ended and the volumes were unmounted, so make sure that the machine is off, or stays behind its port. If it starts again, run `reset_script` on it.

**The API address stays blocked.** Deleting a node does not make its certificate invalid. The port VM therefore keeps the block after the release, until the certificate has expired (`access_until`), or until the lease ends when that time is not known. Only a new binding to the same cluster lifts it earlier. The block does not cover a copy of the certificate that is used from another machine.

**A node of that name that did not join.** The detach never deletes a node with another UID. It waits until you have looked at that node and deleted it in the cluster.

**Upgrade a cluster that has a machine:** detach the machine, upgrade the cluster, then hold and bind the machine again.

Every API replica must run this version before the first bind or detach. An older one takes the new rules and the block on the port VM for a change by hand, closes the port and quarantines the lease.
