# Metal workers: check, hold, bind, join and detach (operator only)

This check answers one question: **do the portal and providers currently agree that a delivered machine and a managed cluster share a private subnet, with room for one more worker under the 15-worker limit?** It does not bind the machine, reserve capacity or authorize a join. The answer can become stale immediately.

Enable `PROXCLOUD_METAL_WORKER_CHECK_ENABLED=true` only with the [operator delivery workflow](metal-delivery.md) enabled. The machine also needs a [recorded inventory](metal-gpu-profiles.md#records) with zero cards, from before its lease:

- A preparation for stock records it by itself when the install agent finds no card.
- For a machine that the portal never prepared, set `PROXCLOUD_METAL_PROFILES_ENABLED=true` and send `POST /admin-api/v1/metal/machines/{id}/gpu-inventory` with `cards: []` before you reserve the machine. The route refuses a first inventory while the machine is assigned.

Without an inventory the check answers `404`: the portal does not take a missing record as proof of a machine without cards.

`POST /admin-api/v1/metal/leases/{id}/worker-check` accepts the enabled `project_id`, current lease `generation` and `revision`, and portal `cluster_row_id` (not the cluster name, URL or Node UID). A `200` returns the Application UID, maximum VM worker count and `join_authorized: false`. No receipt or cluster credential is created. A different project, site, compute registration, pool, VNet, subnet, gateway, IP owner or incomplete read prevents a successful answer. A disabled check is not mounted.

The VM ceiling includes the larger of the chart and live MachineDeployment maxima per placement. All expected deployments must be present and settled, none may be retiring, and at least one VM replica must be ready. Fourteen VM slots can pass; fifteen cannot. The check compares the cluster's worker pool with the existing `k8s:` IPAM reservations; the separate `metal:` address must not be in that pool. It does not count a physical machine as a VM, spend VM quota or change CAPMOX addresses.

**Do not enroll a worker from this result.** Preflight alone does not change cluster deletion, upgrades, return or VM scaling. The check itself makes no token, peer rule or hardware action. [Binding](#bind-the-machine) prepares the cluster and the network for the machine; [joining](#join-the-machine) is a call of its own and the only one that makes a credential. [Detaching](#detach-the-machine) takes all of it back.

### Planning holds and rollout safety

The primary database has a separate ledger for **never-joined** planning holds. Each records a request ID, lease generation and revision, machine, exact network binding, cluster provider, row, external ID, Application UID, worker ceiling and operator. Only one hold can be open for either a lease or a cluster. Existing holds fence VM group and chart changes, worker replacement/pruning and the isolation of a returned machine even when the operator routes are off. One change passes a planning hold: the platform update that moves a cluster from an older chart onto the provider's pinned chart, 0.3.5 or later, because binding needs that chart. The return itself can be recorded while a hold is open. A reused cluster name or uncertain ledger read does not free the name.

Deploy this version, including the cluster generation, cascade and cleanup fences, on **every API replica and release/sweep worker** before enabling `PROXCLOUD_METAL_WORKER_INTENT_ENABLED=true` alongside worker preflight. Do not downgrade any writer while a hold exists. A new hold is accepted only for a confirmed, nondeleting registered cluster on the attested management target; legacy/unconfirmed clusters cannot be adopted by name. A hold protects the existing VM capacity ceiling; it does not allocate a host to Kubernetes or stop an autoscaler operating within that ceiling. A [suspension](managed-k8s.md#autoscaling-a-node-group) still pauses the cluster's autoscaler under every state of the hold, and it starts again after the resume.

1. `POST /admin-api/v1/metal/leases/{id}/worker-intents` with the same preflight fields plus `application_uid` from the check and a unique opaque `request_id`. Current observations are checked again; a previous check result is not authority. `201` records a hold; an exact retry returns the existing record. A changed generation, UID, occupied slot or uncertain read refuses the write.
2. `GET /admin-api/v1/metal/leases/{id}/worker-intents/{request_id}` returns the stored record, including cancellation if any. Disabling the routes does not remove guards or holds.
3. To cancel **only a never-joined intent**, `POST` the original fields plus `never_joined_ref` and `no_cluster_access_ref` to `/admin-api/v1/metal/leases/{id}/worker-intents/{request_id}/cancel`. These are independent operator evidence references, not credentials. Keep the hold if either fact is unknown. Cancellation is not [detachment](#detach-the-machine): no timeout, missing VM, missing Node, or permission to delete proves access is gone. An exact cancellation retry only returns the prior decision; it cannot reopen or cancel a newer intent. A hold can also be cancelled after the return of its machine was authorized: the isolation waits for that.

Create, cancellation, the first bind and each join script advance the lease revision and append a receipt in the same transaction. Get a fresh revision before starting another intent; delayed requests for the prior revision cannot take the slot again.

### Bind the machine

`POST /admin-api/v1/metal/leases/{id}/worker-intents/{request_id}/bind` (no body) turns a planning hold into a binding. It needs:

- cluster chart 0.3.5 or later. Apply the cluster's platform update first; an update of the portal alone does not change an installed cluster;
- the [worker firewall](managed-k8s.md#worker-firewall) on, with every VM worker behind it;
- a verified port of the lease, open to the project's network, and an IPv4 address of the cluster API.

The call repeats the preflight checks, records the state `joining` with the machine's future node name, and then does this in order:

1. **Placement.** The cluster's Application gets the value `metalWorker`, and nothing else changes in it. VM workers get the label `node-restriction.kubernetes.io/proxcloud-vm=true`, in place, without a replacement. The storage drivers' node pods, the MetalLB speaker and the address announcement run on VM workers only. If the cluster API accepts only some addresses, the machine's address is added.
2. **Admission.** Policies in the tenant cluster refuse the machine's node without the taint `proxcloud.io/metal=true:NoSchedule` and the label `node.kubernetes.io/exclude-from-external-load-balancers=true`; the ProxCloud load balancer leaves out a node with that label. A pod that tolerates the taint may use only `emptyDir`, `secret`, `configMap`, `projected` and `downwardAPI` volumes, without host network, host PID or host IPC. DaemonSet pods for other nodes and pods that select the VM label are not affected.
3. **Network.** Once the cluster shows all of this, its security group gets the six rules workers have for each other, from the machine's address alone. The machine's port gets the same six from the VM workers, and TCP 6443 and 8132 to the cluster API. All of these rules carry the comment `pc-metal-worker:<lease id>`. The project cannot add, edit or delete one, and no VM's address filter changes.

The first call answers `409` with "Metal worker placement is syncing". Send it again until it answers `200` with `"state": "joining"`, which takes as long as the cluster needs to apply the change. Every repeat continues where the last one stopped, and the message names the step it waits for. The log of the portal has the cause. After a restore of a database it answers `409` until [Metal is open again](metal-delivery.md#when-the-engine-or-the-portal-lost-its-database).

**The first bind can interrupt LoadBalancer addresses for a short time.** The label on the VM workers and the add-ons that select it arrive in one sync. If the add-ons are first, the MetalLB speaker and the storage drivers' node pods leave the VM workers until the label is there, and nothing announces the addresses meanwhile. Bind in a maintenance window when the cluster serves traffic.

**Update every API replica before the first bind.** A replica of an older version takes the new rules on the machine's port for a change from outside, closes the port and quarantines the lease.

| State | Meaning |
| --- | --- |
| `planned` | The hold of above. It can be cancelled. |
| `joining` | Bound, and not a node yet. Policy and network rules are being made or are complete, and a join may be running. |
| `active` | The machine is a node. `node_uid` names it. |
| `leaving` | It is being [detached](#detach-the-machine), or a join ended after the machine got, or may have got, access. Without `detach` in the answer nobody has asked for the detach yet: ask for it. |
| `released` | Detached. The lease and the cluster are free for another hold. |

In `joining`, `active` and `leaving` the cluster cannot be upgraded, scaled or deleted (`409`), the worker firewall cannot be removed, the hold cannot be cancelled and a returned machine is not isolated. In `active` a return is not even recorded (`409`): it would close the port, and the machine could not be drained any more. Bind only a cluster that can stay as it is until the machine is detached.

The limit stays 14 VM workers and one machine.

### Join the machine

`POST /admin-api/v1/metal/leases/{id}/worker-intents/{request_id}/join` (no body) repeats the checks of the bind and answers `201` with a `script`. It is shown once. Run it as root on the delivered machine within 30 minutes. For example, with the script in a file that only you can read:

```bash
ssh root@<machine> bash -s < join.sh && rm join.sh
```

**The script is a credential.** It holds a bootstrap token of the cluster. The portal stores and logs only the token's public ID.

What the script needs:

- Ubuntu 24.04 or 26.04 on amd64, a clean installation: no containerd, no other cluster, swap off.
- The leased address on the enrolled network card. The script stops on any other machine.
- TCP 6443 and 8132 to the cluster API, and HTTPS to `pkgs.k8s.io`, `download.docker.com` and the Ubuntu archive. The cluster's images are pulled from where the VM workers pull them.

It installs containerd, and kubelet and kubeadm in the exact version of the cluster, and runs `kubeadm join`. If it stops, fix what it names and run the same script again until it ends.

**What the token can do.** It belongs to the group `system:bootstrappers:proxcloud-metal`, which may ask for a certificate, look up the machine's own node name, and read `kubeadm-config` and `kubelet-config`. The cluster does not approve its requests by itself; a cluster that would approve them for every bootstrap token gets no token (`409`).

**What the portal approves.** One request for the whole life of the hold, and only if all of this is true:

- it came with this token, for the kubelet client signer and for client use only;
- its subject is exactly `system:node:<node_name>` in `system:nodes`;
- it is the only request of the token;
- the project is enabled, the machine is still delivered under the same lease, its port is verified open, and the cluster is the bound one.

A certificate request does not prove from which machine it came. The proof is the chain before it: the token is given to you alone, the script checks the card and the address, and the port carries that machine only.

**How it ends.** Read the hold: `join_reason` says what the join waits for, `join_until` when the token ends.

| Result | State | Next step |
| --- | --- | --- |
| The node is ready with the leased address | `active` | None. The portal has deleted the token. |
| No request was approved within 30 minutes | `joining` | The token is deleted. Ask for another script once `join_reason` says so: the portal first reads from the cluster that the last one gave no access. |
| A request was approved, but no ready node with the leased address came up to 10 minutes after the token's end | `leaving` | [Detach](#detach-the-machine) the machine. It has a certificate, so all fences stay. |
| Somebody else approved a request of the token, or the cluster could not be read, or the portal did not run, until 25 minutes after the token's end | `leaving` | [Detach](#detach-the-machine) the machine. It may have a certificate. |

The portal follows a join also when the Metal routes are switched off. It needs the maintenance jobs (`PROXCLOUD_JOBS_MAINTENANCE_ENABLED`); without them there is no join route.

**Certificates later.** As on the VM workers: the kubelet renews its client certificate, and the cluster approves that by itself, because the node asks for its own name. Until the [detach](#detach-the-machine) `access_until` is the end of the first certificate, not of the renewed ones. The kubelet signs its own serving certificate; there are no serving requests to approve.

**Not on this node:** the sign-in to a project registry with a pod's identity. The VM workers get it from their machine template. Use a pull secret for pods on the machine.

### Detach the machine

`POST /admin-api/v1/metal/leases/{id}/worker-intents/{request_id}/detach` with `evidence_ref` (a new reference of yours) and `force` (normally `false`) takes the machine out of the cluster. It is also the way out of a binding whose machine never joined, and of a join that ended in `leaving`. The machine is not erased or returned: the lease goes on, and the customer's files stay.

The answer is `202`. The work runs in the background, goes on after a restart of the portal, and cannot be stopped. Read it with the `GET` of the hold: `state` is `leaving`, and `detach` has the `step` and what it is `waiting_for`.

| `step` | What happens |
| --- | --- |
| `drain` | The node is cordoned and its pods are evicted. Pods of DaemonSets stay. A pod without a controller is not made again elsewhere. When a pod disruption budget refuses, the detach waits and names the pods. It also waits while a volume is attached or mounted on the machine, or while the kubelet does not answer. |
| `reset` | The answer has `reset_script`. Run it on the machine as root. It stops the kubelet, runs `kubeadm reset` and removes the state of the pod network. Then restart the machine. The detach goes on when the node is no longer ready. |
| `fence` | The firewall rules between the machine and the VM workers are removed on both sides. The machine's port VM drops everything to the cluster API address, also on open connections. Then the node is deleted, if it still is the one that joined, and the cluster gets its own placement and address announcement back. |

The state becomes `released` only after the node (except with `cluster_lost`) and the rules are read back as gone and ArgoCD has applied the cluster without the machine. From then on the cluster can be upgraded, scaled and deleted, and the machine can be returned or bound again. A binding whose machine never joined goes through these steps without a wait for you.

**A join that is still open ends with the detach.** The portal deletes the bootstrap token and its rights, and the certificate requests of the token that nobody has decided on. The script then no longer works. With `force` the firewall rules are removed first.

**The machine is dead or cut off.** Send `force: true`, also during a detach that waits, then with another `evidence_ref`. It skips `drain` and `reset`, never `fence`. Nobody has then checked that the pods ended and the volumes were unmounted, so make sure that the machine is off, or stays behind its port. If it starts again, run `reset_script` on it.

**The cluster is lost.** After the fence the detach reads and cleans up in the cluster, so it waits while the control plane does not answer. If the control plane will never answer again, send `force: true` and `cluster_lost: true` with another `evidence_ref`, also during a detach that waits. The detach then removes the firewall rules, blocks the API address, takes the placement out of the cluster's Application and releases the hold without a read of the cluster. Its node, the policies and an open bootstrap token stay in the cluster, so delete the cluster next. Do not use it for a cluster that is only down for a while.

**The API address stays blocked.** Deleting a node does not make its certificate invalid. The port VM therefore keeps the block after the release, until the last certificate has expired (`access_until`), or until the lease ends when that time is not known. The kubelet renews its certificate, so the release moves `access_until` to the latest time at which a renewed one can end. A join that gave no access leaves no block. Only a new binding to the same cluster lifts it earlier. The block does not cover a copy of the certificate that is used from another machine.

**A node of that name that did not join.** The detach never deletes a node with another UID. It waits until you have looked at that node and deleted it in the cluster.

**Upgrade a cluster that has a machine:** detach the machine, upgrade the cluster, then hold and bind the machine again.

Every API replica must run this version before the first bind or detach. An older one takes the new rules and the block on the port VM for a change by hand, closes the port and quarantines the lease.
