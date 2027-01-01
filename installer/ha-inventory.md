# Three-host management HA preview

This opt-in upgrade covers the portal, its database, ingress and sign-in. It does not make a whole site highly available. Do not use it as proof of recovery time, storage durability or continued access during a network partition.

## Before changing any host

1. Start with an existing, healthy, three-server k3s installation. Bootstrap and grow it with `mgmt.ha: "off"`. Keep the generated inventory directory, use published images (`images.build: false`) and pin the matching ProxCloud chart and images at v0.20.0 or later, including an RC for testing. The preview requires CloudNativePG chart `0.29.2`.
2. Verify recovery on a separate copy. Check that the site actually ran workers that defer newer job payloads. A site that already ran v0.20.0 (or one of its RCs) with `mgmt.ha: "off"` meets that worker prerequisite; **v0.19.1 alone does not**. Rehearse mixed versions, lease loss and rollback separately: running the same binary twice is not a mixed-version drill. Only then set `mgmt.ha_predecessor_verified: true`. This is an operator attestation, not automatic detection. Keep it false if the history is unknown.
3. Set a stable `ingress.domain`. Reserve two unused IPv4 addresses on the hosts' shared management subnet. Verify ARP announcements and ensure the installer can reach the public address on 80 and 443. In split mode, ensure the services nodes can reach the private address on 8443. Keep the private gateway restricted to services nodes; the installer host needs no access to it and does not probe it. No VIP is assigned to port 6443. Check for other owners outside Kubernetes; the installer cannot detect all external reservations.
4. Set three distinct Proxmox node names and interface CIDRs for `pve-vm`. For `ssh`, set `failure_domain` and `management_cidr` on each inventory host, and confirm physical and storage independence with `mgmt.failure_domains_confirmed: true`. Keep the clocks synchronised ([Time](#time)). `reserved_addresses` accepts named, exclusive IPv4 addresses, networks or ranges that neither VIP may overlap.

Example additions to an existing site's `proxcloud` configuration (replace the example addresses and retain other site settings):

```yaml
mgmt:
  ha: "database"
  placement: pve-vm
  vip: 192.0.2.40
  gateway_vip: 192.0.2.41
  reserved_addresses: {other_pool: 192.0.2.60-192.0.2.79}
  vm:
    servers: 3
    nodes: [pve1, pve2, pve3]
    ips: [192.0.2.31/24, 192.0.2.32/24, 192.0.2.33/24]
    gateway: 192.0.2.1
```

## Time

The clocks of the three management servers must agree and stay synchronised. Preflight reads them in every run that works on the management servers, `make preflight` too. With `mgmt.ha` on it refuses when they differ by more than 250 ms or when a server says its clock is not synchronised. With it off it only warns, also for a single server.

When the clocks drift apart by a minute or more, Keycloak replicas stop being ready (`Unable to check the cluster health because no coordinator has been found`, readiness 503) and sign-ins and token requests answer 500 for as long as they differ.

- **What the installer does:** stage 30 (`make install`, `make upgrade`) lets chrony step the clock whenever it is more than a second off, so a VM that was paused (suspend, a snapshot with memory, a stalled Proxmox host) is right again soon. chrony's own default steps only just after it starts. The settings are in `/etc/chrony/proxcloud.conf`. It installs chrony on the VMs it made (`pve-vm`). On your own servers (`ssh`) it changes chrony where it is installed and leaves another time daemon alone: set that up to do the same.
- **Time servers:** the distribution's pools are used by default (Ubuntu 26.04 uses NTS, which needs TCP 4460 and UDP 123 out). Where the site blocks them, name servers that answer; `make upgrade` adds them. With names set, the installer also writes `authselectmode ignore`: beside NTS sources, chrony's default never selects a server without authentication, so the named ones would have no effect. A Proxmox host can be one, once its chrony allows your management subnet (`allow 192.0.2.0/24` in `/etc/chrony/chrony.conf`, then restart chrony).

  ```yaml
  mgmt:
    ntp_servers: [192.0.2.11, 192.0.2.12, 192.0.2.13]
  ```

- **When preflight refuses an upgrade for the time**, stage 30 has not run yet. Correct the clocks by hand, then run the command again. On each management server (install chrony first if it has none). `authselectmode ignore` is needed for the reason above:

  ```sh
  printf 'authselectmode ignore\nserver <time server> iburst\n' | sudo tee /etc/chrony/conf.d/site.conf
  sudo systemctl restart chrony
  sleep 30 && sudo chronyc makestep
  chronyc tracking   # "Leap status : Normal" once it is synchronised
  ```

## Rollout and cutback

- Run `make upgrade INVENTORY=inventory/mysite` in `installer/` at **database** first. The installer spreads Traefik and CoreDNS, checks two operator pods, and waits for two streaming standbys before requiring synchronous replication. The portal stays at one copy. Incompatible site-owned ingress overrides stop the upgrade rather than being replaced.
- Before `on`: the chart still says to keep one API replica in production, and three copies are a preview ([what replicas share](../deploy/charts/proxcloud/README.md#multiple-replicas-preview)). An import of an image from a URL runs inside its request: it is cut when its pod stops and does not resume on another pod.
- Only after the database checks succeed, set `mgmt.ha: "on"` and run the upgrade again. The installer verifies live PostgreSQL settings, pod identity and promotion quorum before enabling three portal copies. It then checks kube-vip, adds Local Services derived from live selectors, verifies three ready endpoints and waits for ports 80 and 443 of the public address. Existing Services remain. Stage 60 registers the first host and the ingress VIP. Neither address can be proposed as a peer firewall block or added to a managed-service platform access allowlist, and new ranges at other installations cannot overlap either. Test the new addresses from actual clients, including a new login, **before** moving consumers and DNS. A failed rollout can leave a partially configured site; investigate rather than assuming automatic rollback.
- In split mode, then [move the managed clusters](#move-the-managed-clusters) with `make gateway-move TO=vip`. DNS follows, and the sandbox wake address of the next item.
- If sandbox wake uses the portal API and its DNS is moving to the VIP, set `sandbox.proxy.wake_address` to that VIP and rerun registration before cutting DNS. Verify the firewall sync and test waking a paused sandbox after the cut. The wake rule allows one address, so schedule the rule and DNS changes together and account for cached DNS answers. Keep a custom wake address or `"none"` if that endpoint is not moving.
- To leave the preview, first run `make gateway-move TO=first` in split mode, **before** either Service is removed: volumes and load balancers of a cluster that still names the VIP stop when it goes. Then move clients and DNS back to verified original endpoints. If you changed `sandbox.proxy.wake_address`, restore its previous value and rerun registration as part of the cutback; verify wake works before removing the VIP. Confirm the first management machine actually serves the private gateway. Run `make gateway-move TO=first` once more, and go on only when it ends with 0 failed steps. Remove only the installer-owned `kube-system/proxcloud-ha-ingress` and, if present, `<portal namespace>/proxcloud-ha-csi-gateway` Services after cutback. Upgrade at `database` and verify each application has a single ready replica. Then upgrade at `off` on the same compatible release. The installer releases synchronous replication before reducing the database. It retains the connection limit of 300. The ingress and DNS replicas, retry middleware and VIP controller are not removed automatically.

### Move the managed clusters

A managed cluster keeps the gateway address it was made with, so clusters from before `mgmt.ha: "on"` still depend on the first management server. In `installer/`:

```sh
make gateway-move TO=vip INVENTORY=inventory/mysite CHECK=<cluster id>   # to mgmt.gateway_vip
make gateway-move TO=first INVENTORY=inventory/mysite                    # back to the first management server
```

The command works through the clusters on the installer's services cluster, one after the other:

1. It checks from a pod on the services cluster that the new address answers on port 8443 with a certificate that the cluster trusts. If not, that cluster is left as it is.
2. It changes the address in the Secret of the volume controller and restarts the controller, and changes the address of the load balancer controller in the cluster's Argo CD Application. It waits until both run. Credentials and certificates stay the same.

Mounted volumes and running load balancers keep working. Attaching, resizing or deleting a volume waits while the cluster's controller restarts.

- **New clusters:** the portal gives them the address it was installed with. `TO=first` changes that before the first cluster moves, which replaces the API pods one at a time, so no cluster made during the cutback gets the VIP. Until you have upgraded at `database`, `make upgrade` with `mgmt.ha: "on"` gives new clusters the VIP again: run `make gateway-move TO=first` after such an upgrade.
- **`CHECK`** (optional) names a cluster of your own that has block volumes. It moves first. The command then makes a 1 GiB volume in it, mounts it in a pod and deletes both, and leaves every other cluster alone if that fails. The management servers must reach the API of that cluster, and its workers `registry.k8s.io`. Without `CHECK` no attach is tested. You can run it later: clusters that have moved are not changed again.
- **After a failure or an interruption**, run the same command again. It lists every cluster as `moved`, `ok` or `FAILED`, continues with what is left, and fails until every cluster is done.
- **The pod of the first check** runs the portal's own API image. If the services cluster cannot pull it, name another image with a BusyBox `wget` that supports TLS: `ARGS='-e pc_gateway_probe_image=<image>'`.
- **Clusters of other locations** are not on this services cluster. Move them [by hand](../docs/managed-k8s.md#9-how-a-cluster-lands-on-proxmox) ("When the gateway's address changes").

### Optional database failover tuning

The HA profile configures 3-second HTTP/2 idle and ping timeouts on the operator and database instances and a 6-second operator election lease. The 15-second database primary fencing lease is unchanged. Node timers stay stock unless you opt in. To try shorter detection on the installer-managed k3s cluster, append these flags to existing `mgmt.k3s_extra_args`:

```yaml
mgmt:
  k3s_extra_args: '--kube-controller-manager-arg=node-monitor-grace-period=16s --kube-controller-manager-arg=node-monitor-period=2s --kubelet-arg=node-status-update-frequency=4s'
```

An upgrade restarts the management servers one at a time when changing these flags. Test and soak the settings on a separate cluster first. In lab database power-cut trials, writes returned in about 33–43 seconds with the shorter node timer, HTTP/2 timeouts and operator election settings together, versus about 75–90 seconds with stock node timers. These are lab observations, not a recovery guarantee.

A frozen management host behaves differently from one that loses power. In testing, new sign-ins failed for up to about 90 seconds while a host was frozen, and again for up to a minute after it resumed. Existing signed-in sessions kept working. These are observations, not recovery guarantees.

Standard Traefik Ingress routes for the API, consoles and sign-in retry connection failures before forwarding a request. They do not evict failed backends with per-backend passive checks. Measure recovery on these product routes under hard host loss and check that writes are not replayed; do not infer their timing from a stand-in that uses passive health checks.

The probe establishes connectivity from the installer, not continuous availability, successful failover or a verified restore. A failed kube-vip process can leave a stale address during backoff. Validate loss of each host, application writes, client reconnects, backup and recovery under load on the actual candidate.

## Replace a lost server

Use this procedure for exactly one lost management server, including the first inventory entry. Keep `mgmt.ha` at `database` or `on`; normal upgrades still require three healthy servers.

1. Confirm that the old server is permanently fenced and cannot rejoin. From a surviving server, identify the lost Kubernetes Node and record the database instance and its local claims that were on it. Verify the two survivors are healthy and the current PostgreSQL primary is a reachable survivor. If there is no healthy primary, recover it before removing any database storage.
2. Remove **only** the lost Node with `kubectl delete node <lost-node>` on the management cluster. Keep the same management inventory slot and address. For `pve-vm`, release the lost guest's VM ID after verifying it is the right guest and will not return; the ID must be unused for the installer to create an empty replacement. Check that the planned node and disks are in a separate failure domain. For `ssh`, supply a reachable, empty server with synchronized time in the same inventory entry.
3. From `installer/`, run `make mgmt-scale INVENTORY=inventory/mysite`. If Proxmox must create the replacement, preflight checks both survivor clocks and the planned placement. After creation, all three clocks are checked. The empty server joins a ready survivor's embedded etcd; the installer never bootstraps a new cluster in this case. Confirm that all three Nodes are ready and the cluster identity is unchanged. If the join was interrupted, the next run refuses the replacement because it is no longer empty. Run `/usr/local/bin/k3s-uninstall.sh` **on the replacement only**, never on a survivor, or recreate that VM. Check on a survivor that no Node of the replacement is left, or remove it as in step 2, then run `make mgmt-scale` again.
4. A local database claim on the old machine cannot move with the Node. If CloudNativePG has not rebuilt the lost instance, recheck `kubectl cnpg status -n <portal-namespace> proxcloud-pg` and the pod and PV placement against the records from step 1. Use CloudNativePG's [instance-removal procedure](https://cloudnative-pg.io/docs/1.29/kubectl-plugin/#destroy), `kubectl cnpg destroy -n <portal-namespace> proxcloud-pg <lost-instance-number>`, only for the confirmed lost instance and its unusable claims. Never use this on a healthy primary or a replica with recoverable storage. Do not delete a PVC or pod based only on its name. Wait for the replacement standby to become ready and for two standbys to be streaming from the surviving primary, then run `make upgrade` again with the same HA mode. If backups are enabled, verify fresh WAL and a completed base backup.

For offline checks, put the four chart archives named by `deploy/charts/proxcloud/charts.sha256` in the adjacent `charts/` directory. Run `make -C installer test-ha` from the repository root with Helm 3 on `PATH`. This checks the archives, inventory validation, Service derivation, controller ownership, chart renders and simulated database observations. It does not run an installation.
