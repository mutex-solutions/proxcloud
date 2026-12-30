# Three-host management HA preview

This opt-in upgrade covers the portal, its database, ingress and sign-in. It does not make a whole site highly available. Do not use it as proof of recovery time, storage durability or continued access during a network partition.

## Before changing any host

1. Start with an existing, healthy, three-server k3s installation. Bootstrap and grow it with `mgmt.ha: "off"`. Keep the generated inventory directory, use published images (`images.build: false`) and pin the matching ProxCloud chart and images at v0.20.0 or later, including an RC for testing. The preview requires CloudNativePG chart `0.29.2`.
2. Verify recovery on a separate copy. Check that the preceding release actually ran workers that defer newer job payloads, and rehearse mixed versions, lease loss and rollback. **v0.19.1 alone does not establish this prerequisite.** Only then set `mgmt.ha_predecessor_verified: true`. This is an operator attestation, not automatic detection. Keep it false if the history is unknown.
3. Set a stable `ingress.domain`. Reserve two unused IPv4 addresses on the hosts' shared management subnet. Verify ARP announcements and ensure the installer can reach the public address on 80 and 443 and, in split mode, the private address on 8443. Keep the private gateway restricted to services nodes. No VIP is assigned to port 6443. Check for other owners outside Kubernetes; the installer cannot detect all external reservations.
4. Set three distinct Proxmox node names and interface CIDRs for `pve-vm`. For `ssh`, set `failure_domain` and `management_cidr` on each inventory host, and confirm physical and storage independence with `mgmt.failure_domains_confirmed: true`. Synchronize clocks. `reserved_addresses` accepts named, exclusive IPv4 addresses, networks or ranges that neither VIP may overlap.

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

## Rollout and cutback

- Run `make upgrade INVENTORY=inventory/mysite` in `installer/` at **database** first. The installer spreads Traefik and CoreDNS, checks two operator pods, and waits for two streaming standbys before requiring synchronous replication. The portal stays at one copy. Incompatible site-owned ingress overrides stop the upgrade rather than being replaced. The preview keeps stock node timers and does not install per-backend passive health checks on standard Ingress routes.
- Only after the database checks succeed, set `mgmt.ha: "on"` and run the upgrade again. The installer verifies live PostgreSQL settings, pod identity and promotion quorum before enabling three portal copies. It then checks kube-vip, adds Local Services derived from live selectors, verifies three ready endpoints and waits for the advertised ports. Existing Services remain. Test the new addresses from actual clients, including a new login and a CSI request, **before** moving consumers and DNS. A failed rollout can leave a partially configured site; investigate rather than assuming automatic rollback.
- To leave the preview, first move clients and DNS back to verified original endpoints. Confirm the first management machine actually serves the private gateway. Remove only the installer-owned `kube-system/proxcloud-ha-ingress` and, if present, `<portal namespace>/proxcloud-ha-csi-gateway` Services after cutback. Upgrade at `database` and verify each application has a single ready replica. Then upgrade at `off` on the same compatible release. The installer releases synchronous replication before reducing the database. It retains the connection limit of 300. The ingress and DNS replicas, retry middleware and VIP controller are not removed automatically.

The probe establishes connectivity from the installer, not continuous availability, successful failover or a verified restore. A failed kube-vip process can leave a stale address during backoff. Validate loss of each host, application writes, client reconnects, backup and recovery under load on the actual candidate.

For offline checks, put the four chart archives named by `deploy/charts/proxcloud/charts.sha256` in the adjacent `charts/` directory. Run `make -C installer test-ha` from the repository root with Helm 3 on `PATH`. This checks the archives, inventory validation, Service derivation, controller ownership, chart renders and simulated database observations. It does not run an installation.
