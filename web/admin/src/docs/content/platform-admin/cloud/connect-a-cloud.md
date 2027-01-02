# Connecting a Proxmox VE Cluster

ProxCloud provisions and meters against one or more Proxmox VE clusters. You register each cluster as a *cloud provider* in the admin portal. One provider is one cluster, and one cluster is one region. ProxCloud drives the cluster through its REST API on port 8006 with a single API token. Tenancy is enforced on the platform side: every project gets its own resource pool, and ProxCloud checks ownership of every VM, network, firewall group and GPU mapping against its own database before it changes anything.

The **Add provider** dialog also offers other provider kinds: `ceph-s3` (S3 object storage on Ceph RGW), `rustfs` (S3 object storage on RustFS), `truenas` (NFS and SMB file shares), `powerdns` (tenant DNS zones), `kamaji` (managed Kubernetes), `dbaas` (managed databases) and `sandbox` (gVisor sandboxes on the platform's sandbox cluster). This page covers the `proxmox` kind, and at the end the connection test of [`powerdns`](#powerdns-test-connection).

## Before you start

You'll need:

- **The cluster's API URL**, e.g. `https://pve1.example.com:8006`.
- **A dedicated, privilege-separated API token**, such as `proxcloud@pve!platform`, holding the `ProxCloudPlatform` role. Do not use a `root@pam` token. The role, its ACL paths and the pool layout are defined in the repository document `docs/proxmox-permissions.md`. In short:
  - `ProxCloudPlatform` on `/` (no propagation), `/pool`, `/sdn` and `/storage`, and on `/mapping/pci` for GPU clusters.
  - Read-only `PVEAuditor` on `/nodes`.
  - `NoAccess` on the `proxcloud-system` pool.
- **The datacenter firewall switched on** (Datacenter → Firewall → Options). Without it, security groups and tenant network isolation are not enforced.
- **The nftables firewall on every node** (`nftables: 1` under Node → Firewall → Options). The legacy iptables firewall ignores the FORWARD rules that isolate tenant networks.
- **A CIDR pool for tenant networks**, e.g. `10.100.0.0/16`. Every project subnet is carved from it.

## Registering the provider

Open **System → Cloud providers**, choose **Add provider**, and pick the **Proxmox VE** kind.

| Field | Description |
|---|---|
| Display name | A unique name for the provider, for operators. |
| Region | A short key for this cluster, e.g. `pve`. It is set once and never changes, and no two clusters have the same one. The name customers see is `config.regions.<region>.displayName`, which you can change through `PUT /api/v1/admin/service/{id}`. |
| API URL | The cluster API endpoint, e.g. `https://pve1.example.com:8006`. |
| API token ID | The full token identity, e.g. `proxcloud@pve!platform`. |
| Token secret | The token's secret. It is encrypted at rest and never returned by the API. When you edit the provider later, leaving it blank keeps the stored secret. Enter it again when you add or change an API URL: the stored secret is sent only to the addresses it was entered for, in **Test connection** too. If the provider has a token for block volumes, **Save** then also makes a new one; remove the old one in Proxmox. |
| TLS certificate fingerprint | Optional SHA-256 pin for a self-signed cluster certificate (`pvenode cert info` prints it). Empty means the system CA pool is used. |
| Skip TLS verification | Last resort. Prefer the fingerprint pin. |
| Pool prefix | Default `pc-`. Each project gets the pool `<prefix><projectId>`, which is its tenancy boundary. Don't give your management pool a name that starts with this prefix. A second portal on the same cluster needs its own prefix. |
| Guest DNS servers | Optional (`config.guestDns`). Up to three distinct IPv4 resolvers for new servers and load balancer appliances on networks without DHCP. The template's DNS takes precedence; if both are blank, guests inherit the node's DNS. |
| Tenant network isolation | `Shared zone` (default) or `EVPN zone per project`. Both drop cross-tenant traffic with cluster firewall rules inside the CIDR pool, including other tenants' gateway addresses, and keep tenants off the nodes' management networks plus any **Networks tenants must not reach** you list; the EVPN mode also gives every project its own EVPN zone (VRF). The sync job puts these rules back within 15 minutes if they change, and a changed setting reaches existing projects the same way. Switching mode applies to new networks: existing ones stay in their zone until they are deleted. Widen the CIDR pool rather than move it: subnets left outside the pool lose the rule that separates them. |
| EVPN controller | Only for `EVPN zone per project`: the controller every project zone uses. Blank means the default zone's controller. |

Saving creates the provider as `PUBLIC` and enables the four services a Proxmox cluster serves in its region: `compute`, `network`, `volumev3` and `image`. There is no discovery round-trip. Traffic is metered from Proxmox's own counters (`pve`) from the start (see *Usage metrics* below).

When adding a Proxmox address, enter the **Kubernetes token secret for customer ISOs** and **Seed inventory token secret** in the same save as the platform token if the provider stores them. If installer stage 60 asks for these secrets, save the addresses here first and rerun that stage. On a sandbox provider, changing the **Template registry** host likewise requires the stored **Registry gc password** and **Registry mirror password** in the same save.

**Tiếng Việt:** Khi thêm địa chỉ Proxmox, hãy nhập lại các giá trị bí mật của token nền tảng, token Kubernetes cho ISO của khách hàng và token kiểm kê seed nếu đã lưu. Nếu bước 60 yêu cầu các giá trị này, hãy lưu cùng lúc với địa chỉ mới tại đây rồi chạy lại bước 60. Khi đổi máy chủ kho ảnh sandbox, hãy nhập lại mật khẩu của các tài khoản `gc` và `mirror` nếu đã lưu.

## Test connection

**Test connection** is available both in the Add dialog and on the provider's **Connection** tab. It authenticates with the token and then runs these preflight checks. The test **fails** when:

- the datacenter firewall is disabled;
- any online node still runs the iptables firewall instead of nftables;
- a configured public network sits on a node's management bridge, meaning the bridge carries the node's own IP or default gateway.

It **warns** without failing when:

- the token belongs to `root@pam`;
- the token lacks a `ProxCloudPlatform` privilege. A cluster without GPUs can, for example, leave out the PCI mapping privileges on purpose;
- `gpus` is set on a saved provider and the token sees none of the PCI mappings named there. No GPU server can be created until you grant the token and its user `Mapping.Audit` and `Mapping.Use` on `/mapping/pci`, or correct the mapping ids;
- there is another Proxmox provider and the two are the same cluster, or share a region, public addresses, a CIDR pool, VLAN tags or an ASN; see *A second cluster* below.

On success it reports the Proxmox VE version and how many nodes, storages and PCI mappings the token can see.

![Current Add cloud provider dialog showing Proxmox connection fields with an example.invalid endpoint and empty secret](/docs-img/add-proxmox-provider.png)

*Local mock illustration of the connection fields; the dialog has additional options below the visible scroll area. No token was entered and no cloud connection was attempted.*

## A second cluster

Nodes that join a cluster you have already added need nothing here. Add a provider only for another cluster, or for a machine that stands alone. Before you save it, choose numbers that no other cluster uses:

| Setting | Why |
|---|---|
| Region | One key per cluster. A key that is taken is refused. |
| `cidrPool` and public addresses | Refused when another cluster has them, or a server there still has the address. Two clusters with one tenant range could open a file share to another customer's network. |
| `vlanMin` and `vlanMax` of a VLAN zone | On one switch, equal tags put networks of two customers on one segment. |
| `asn` of an EVPN zone (65000 when it is not set) | If the clusters peer with each other or with one route reflector, equal ASNs join networks of two customers. |

For VLAN tags, the ASN and private addresses the save is refused with a question, because only you know how the clusters are wired. If they share no switch and no route reflector, send the same save through the API with `"acknowledgeOverlap": true` beside `config`. A cluster that is already registered is refused too: ProxCloud compares the names and addresses of the nodes. If another site only looks the same, or a cluster or one of the addresses you entered cannot answer at the moment, add `"differentCluster": true`. Both answers go to the audit log.

New projects are not attached to a further cluster until you turn on *Attach new projects automatically* on its **Projects** tab. A project that has a file server is not attached to a second cluster with the same tenant range; the attach says why, in bulk too.

**Sandboxes in both places.** A project can be on a sandbox provider of each cluster. Its API keys, templates, snapshots and functions then each belong to one of them: when you switch one provider off, a key made there gets a `503` for a new sandbox and starts nothing in the other; reading and deleting go on. Update every API replica before you attach the second one. Just before a project gets its second sandbox provider, ProxCloud writes on its older keys and templates that they belong to the first. When that cannot be stored, the attach is refused; try it again.

If you had two clusters before this check existed, nothing changes for what runs. Run **Test connection** on each: it names what the two share.

## Proxmox resources

Update **Guest DNS servers** on the provider's **Connection** tab. Choose resolvers reachable from tenant
networks and from a single load balancer's public network. The setting does not change node DNS, DHCP, or
existing guests. The `tenant-dns` check in Platform setup's **Network** step checks addresses against blocked
networks for the default zone; it does not send DNS queries from guests.

The provider's **Connection** tab has a **Proxmox resources** card with one JSON editor per configuration block. Each block saves on its own.

| Block | What it holds |
|---|---|
| `network` | `defaultZone` and `zones` (SDN zones by kind: `evpn`, `vlan` or `simple`, with per-zone settings such as peers, exit nodes and, for `evpn` zones, `mtu` (default 1450)). Also `cidrPool` (required), `isolation`, `evpnController` and `publicNetworks`. |
| `storageProfiles` | Named storage profiles mapping nodes to a Proxmox storage (`"*"` for every node where the storage is active), with an optional `label` shown to clients, capability flags (`shared`, `snapshots`, `thin`, `liveMigrate`, `replication`) and the caps `bootDisk` and `dbaas` (both on unless set to `false`). Flavors and volumes refer to a profile by its slug. The save is checked against the cluster; see *Storage* below. |
| `templates` | Optional. OS templates are discovered from their tags in the cluster; an entry here overlays one (`name`, `osDistro`, `minDiskGb`), and `vmid` + `node` pin it: `{slug: {vmid, node, name, osDistro, minDiskGb}}`. `minDiskGb` is only needed to ask for more than the template's own disk: a server is never made smaller than that disk, and it is what counts against the project's quota. |
| `gpus` | GPU PCI mappings by mapping id, each with the model `alias` used everywhere GPU-related, e.g. `{"<mapping-id>": {"alias": "nvidia-4090"}}`. With `"kubernetes": true` its cards go to Kubernetes nodes and to no server ([Cards for Kubernetes nodes](#cards-for-kubernetes-nodes)). |
| `metadata` | Server seeds (cloud-init user-data delivery), all optional: `url` (the API as tenant networks reach it), `isoStorage`, `forceIso`, `vendorData`. |

Set **Backup store** (`backupStorage`) and **Import store** (`importStorage`) in **Platform setup → Storage**. The
installer sets both on a site with a NAS. The import store must allow `import` content to offer **Import image** from
a URL. The backup store turns on the client's **Backups** tab. To create new backups, it must be shared, allow
`backup` content and be active on at least one node. If setup status warns about the backup store, check it under
**Datacenter → Storage** in Proxmox, run storage detection again in Platform setup and save an eligible store.

### Public networks

Projects have no floating IPs. A server becomes reachable from outside when it gets a public NIC: a second interface on an operator-designated bridge, with one address allocated from that network's pool and pinned by the VM firewall. Declare those bridges under `network.publicNetworks`:

```json
"publicNetworks": [
  {
    "id": "vmbr1",
    "name": "Internet",
    "cidr": "203.0.113.0/24",
    "gateway": "203.0.113.1",
    "ranges": ["203.0.113.10-203.0.113.200"],
    "exclude": ["203.0.113.53"]
  }
]
```

`ranges` and `exclude` are optional; without `ranges` the whole CIDR is the pool. Never use the management bridge. **Test connection** rejects a public network on a node's management bridge. The traffic-metrics job also uses these bridge ids to tell public traffic from private traffic. Which public networks a given project may use is set on the project's detail page (see [Running the Platform](/docs/platform-admin/overview)).

A public NIC is bridged straight to the uplink, so the isolation rules do not apply to it: the server reaches whatever the uplink routes. Filter management and internal networks on the uplink's router.

## Storage

![Current Storage tab showing synthetic storage capabilities and class selectors](/docs-img/provider-storage.png)

*Local mock data illustrates the layout; it is not live storage detection or PVE acceptance evidence.*

ProxCloud reads what each Proxmox storage can do from the cluster instead of trusting the profile flags. The provider's **Storage** tab lists every storage with its type, content, tier (*full* for Ceph RBD/CephFS, otherwise *standard*), capability badges (shared, snapshots, thin, live migrate, replication), the nodes where it is active, and its class. Detection runs on every sync cycle, on every save of the storage profiles, and when you press **Re-detect capabilities**.

### Storage classes

Each storage has a class: **performance** (local ZFS, LVM-thin, Ceph RBD), **standard** (CephFS, iSCSI, shared LVM) or **capacity** (NFS, SMB, directory storage). The detected class comes from the storage type. The **Class** select overrides it, for example to mark an SSD NFS share as *standard*; choose *Detected* to clear the override. The **Suggested** column shows the installer's disk benchmark result. It is only a suggestion and is never applied on its own.

A profile's class is the lowest class among its storages. A **capacity** profile, such as an HDD NAS share labelled "Capacity HDD (NFS)", is for bulk data volumes only. Clients can't put a server's boot disk on it, can't run a managed database on it, and can't snapshot a server into an image while one of its disks is attached. This holds whatever the profile claims, and the editor lists your capacity profiles above the JSON.

### What a profile save checks

Saving the storage profiles runs a fresh detection. The save is refused when:

- a profile maps a storage that does not exist, is not active on the node it is mapped to (or, for `"*"`, on any node), or does not hold VM disks (`images` content);
- a profile claims a flag the storage does not support, such as `shared` on local ZFS or `snapshots` on NFS (you can always turn a flag off);
- a capacity profile sets `snapshots`, `bootDisk` or `dbaas` to `true`.

If the cluster can't be reached, the save is refused too.

### Placement and free space

When a client creates a server, ProxCloud picks a node where the flavor's storage profile is active and where the storage keeps at least 10% of its size free after the new disk. Adding a volume and changing a volume's type check the same on the server's node. To change the 10%, set `storageHeadroomPct` (0–99) in the provider config through `PUT /api/v1/admin/service/{id}` with `{"config": {"storageHeadroomPct": 15}}`; there is no form field for it yet.

Where an OS template's disks live matters too. Proxmox clones to another node only from shared storage to shared storage. A template on shared storage (NFS, Ceph) can be cloned to any node when the flavor's profile is shared too (Ceph RBD, a shared LUN). A template on local storage, or any template with a local profile such as local ZFS, can only be cloned on the template's own node, so servers from it always land there, and the create is refused with a clear message when the flavor's profile is not active on that node. To spread local-ZFS servers across nodes, keep one template per node.

A detached volume on local storage can only be attached to a server on the same node as its current server. On shared storage (Ceph RBD, NFS) it can go to any server: Proxmox moves a disk between VMs on one node only, so ProxCloud carries it across on a short-lived holder VM, which migrates offline without copying data. Clients see the servers they can pick.

### A volume without a VM

A failed clone, or a VM that was destroyed without its disks, can leave a volume such as `vm-118-cloudinit` on a storage while no VM has the ID 118. Proxmox keeps offering that ID, and a clone under it ends with "already exists". ProxCloud then creates the server under the next free ID and leaves the volume where it is, because it may be a disk somebody wants. The API log has a warning, "a volume without a VM is in the way", with the VM ID, the volume, the storage and the node. If it has an error with "its VM is not proven gone" instead, ProxCloud stopped, because a VM of the failed try may still be there: look at the VM with that ID, and destroy it only if it has the name in the log line.

**Do not leave it there.** ProxCloud passes the ID over for an hour at most: a restart of its API ends that, and a second API replica does not know of it. After that a new server can get the ID, for example one whose disks go to another storage. When ProxCloud later deletes that server, it deletes every volume that has the server's ID on every storage, so this one too.

To remove it, as root on that node:

1. Check that no VM or container has the ID and that none uses the volume: `ls /etc/pve/nodes/*/*/118.conf` finds no file, and `grep -r vm-118- /etc/pve/nodes/*/qemu-server /etc/pve/nodes/*/lxc` prints nothing. If another Proxmox cluster uses the same storage, check there too.
2. List what is there: `pvesm list <storage> --vmid 118`.
3. Free the cloud-init volume: `pvesm free <the volume as listed>`.

If step 2 also lists a `vm-118-disk-…`, keep that disk under a VM of your own until you know whose it was: run `qm create 118` before step 3, and `qm disk rescan --vmid 118` after it. Without that VM, the disk is deleted together with the next server that gets the ID.

Machines of the managed platform and nodes of Kubernetes clusters are made by another program that does not go past such a volume: they fail until it is freed.

## Default quota

The provider's **Quota** tab sets the default quota that applies to every project without a quota of its own: `servers`, `vcpus`, `ramMb`, `diskGb`, `networks`, `floatingIps` (public addresses) and `gpu` (the any-model GPU limit). Changing the default applies to those projects at once. A project's own quota, set on its **Quota** tab, replaces the default for that project.

Two more keys, `securityGroups` and `securityGroupRules`, limit what a project's members write into the cluster's firewall configuration, which every project's rules are read from: the security groups they make, and the rules in those groups. They are never unlimited. Each is resolved by itself: the project's value, else the provider default's, else 10 groups and 100 rules. The project's `default` group and the group of a Kubernetes cluster are made by the platform and are not counted; a rule a member adds to one of them is. A project that already holds more keeps everything and is refused the next group or rule until it is below the limit or the limit is raised.

Below the quota, the **Firewall file** card shows how many rules and IP set entries the cluster's firewall file holds: every project's, the platform's and any made in Proxmox. Every node reads the whole file whenever a rule changes, so this total, not one project's, decides how fast a change takes effect. Above 5,000 the card warns: on the cluster this was measured on, a change reached every node within about 8 seconds at 2,700, and the measured growth reaches 10 seconds at about 5,000. Lower the limits of the projects that hold the most, or place new projects on another provider.

## Usage metrics

The **Metrics** tab chooses where the traffic-billing job reads per-VM network usage:

- `pve` is the default for a Proxmox provider. It reads the byte counters of each VM's public NIC from Proxmox every minute. SDN traffic is not metered. Traffic in the last minute before a VM stops or migrates is lost, because Proxmox restarts the counter there.
- `none` turns traffic metering off.
- `prometheus` reads a Prometheus-compatible endpoint (Prometheus, Mimir, VictoriaMetrics or Thanos). Set the endpoint URL and the metric schema, plus headers, credentials or a custom CA if needed. The only schema today is `libvirt-exporter`, a legacy layout that doesn't match Proxmox VMs yet.

Put a password or token in its own field, not in the URL or the headers: every operator who can open the provider sees those, so ProxCloud refuses a header such as `Authorization`, `Cookie` or `X-Api-Key`. When you change the endpoint to another server, enter the password or token again. The stored one is sent only to the server you entered it for.

Always run **Test** after you change the source. A misconfigured source doesn't fail loudly; ingestion stops and traffic goes unbilled. The same settings are available through `PUT /api/v1/admin/service/{id}/metrics-config`, `POST /api/v1/admin/service/{id}/metrics-test`, and the admin MCP tools `set_metrics_config` and `test_metrics_config`.

## After the provider is saved

- **Bootstrap.** When a billing profile is activated (or an admin provisions a project), ProxCloud bootstraps each project onto the provider. It creates the project's pool and default security group; the provider's default quota applies to the project until it gets its own. See [Account Activation](/docs/platform-admin/account-activation).
- **New and existing projects.** On the provider's **Projects** tab, *Attach new projects automatically* controls whether a new project is attached to this provider when it is first opened. It is on by default, but off on a Proxmox provider added beside another one. Projects that existed before the provider are not attached on their own: use *Attach to existing projects* to attach all projects, the projects of chosen organizations, or chosen projects. It runs in the background and shows progress, up to 5000 projects per run. Projects already attached and projects being deleted are skipped, and suspended projects are attached and stay suspended. You can cancel a run, and retry the projects that failed; results are kept for 30 days. Starting a run needs both the *Manage external services* and the *Edit projects* permission. You can still attach a single project from that project's page.
- **Sync.** A periodic sync, every 15 minutes, keeps ProxCloud's cache of each project's servers, volumes, networks, security groups and templates in step with the cluster, so billing accrual reflects what exists. VMs outside the project pools are invisible to ProxCloud. The same cycle re-detects the storage capabilities. Each volume carries its storage profile and storage class, so a price rule can filter on `profile` or `storage_class` to price capacity storage separately.
- **Firewall state.** Test connection checks the datacenter firewall and the nodes' firewall once. The sync reads both again on every cycle. If the datacenter firewall was switched off, or a node runs the legacy firewall, the provider's page shows a red row with the reason, the audit log gets one **FIREWALL_NOT_ENFORCED** event and the API log one error line with `alert=pve_firewall_not_enforced`; tenants see a warning on their servers and security groups. Nothing is blocked: servers can still be created, and their rules are not applied until the site enforces again. The row clears on the first sync after that, with one **FIREWALL_ENFORCED** event. While Proxmox cannot be reached the last state stays. The row also turns red when a VM's firewall names a security group that no longer exists: Proxmox then stops applying every firewall change on that VM's node, so the row names the node and the VM; delete that rule from the VM or make the group again. With the optional grant to read the nodes' system log (`docs/proxmox-permissions.md`, "The nodes' firewall log") the row also names a node whose firewall service fails to apply its rules for any other reason; without it, check a node with `journalctl -u proxmox-firewall`. When a rule of the product's groups names an IP set that no longer exists, Proxmox skips only that rule: the page shows it as a note, not as a red row. Another note names the unfinished VM that a copy of a server left when its node went down: the security groups of that project cannot be deleted until you have removed the VM as root with the two commands of the note (`docs/cloud-integration.md`, "A clone that was cut off").
- **Addresses.** The sync allocates every address a server has and the portal doesn't know, for example after a restore of an older portal database. If the address is allocated to another server, it changes nothing and writes one `ADDRESS_CONFLICT` event on the provider to the audit log, with both servers. Detach the public network of one of the two servers and attach it again to give it another address.
- **Network changes.** A customer's network change makes Proxmox reload the network of every node. ProxCloud refuses it while a node holds an address on the managed-services bridge that was added by hand, because the reload would remove it and cut tenant clusters and databases off, and while a node, or the SDN configuration, has an edit that somebody saved and did not apply, because the change would activate it. It also waits while a node does not answer or has not loaded the current SDN configuration, because such an address would not show. Customers then read that network changes are paused; nothing that runs is touched. An IPv6 address that a node took from a router advertisement on the managed-services VLAN, and a connected address that was added with `ip addr add` on a node that needs no leg, look the same to Proxmox and pause changes too; `docs/managed-services.md`, "The path from tenants to the platform", says how to end each. ProxCloud does not see such an address when the same bridge has any other `iface` line on the node, in `/etc/network/interfaces` or in any file of `/etc/network/interfaces.d`, and does not look for one on a site whose services cluster the installer built. On such a site run the node leg command before the next network change: from **Managed services**, step 3, or, on a site of the installer, from that section of `docs/managed-services.md`. The provider's page shows a red row with the reason and what to run, the audit log gets one **NETWORK_CHANGES_PAUSED** event and the API log one error line with `alert=network_changes_paused`. After the repair the next network change goes through, and the row clears on the next sync with one **NETWORK_CHANGES_RESUMED** event.
- **The path from tenants, after a network change.** For some minutes after each network change that ProxCloud applies, it looks every minute whether the workers of customers' Kubernetes clusters still report to their API servers. When none on a Proxmox node does any more, the provider's page shows the red row **Tenants may be cut off from the platform** with the node and what to run, the audit log gets one **TENANT_PATH_LOST** event and the API log one error line with `alert=tenant_path_lost`. The row clears when a worker on that node reports again, or when no worker is left there, with one **TENANT_PATH_RESTORED** event. Stopping, restarting or replacing a silent worker, or rebooting the node, does not clear it. This also covers an address on the managed-services bridge that the pause above does not see. It needs a customer cluster with a running worker on the node and an enabled Proxmox provider with its compute service on, and it does not follow changes that you apply in Proxmox yourself or that the installer makes.
- **New resources.** Stop new orders without stopping sync and billing on this provider; see [Service Availability](/docs/platform-admin/cloud/service-availability).
- **Tabs.** A Proxmox provider has the Connection, Storage, New resources, Sync and metering, Configuration, Quota, GPU, Metrics, Projects and Advanced tabs. The **Advanced** tab's Danger zone is where a provider is deleted.

## GPU capacity and quotas

GPUs are exposed through Proxmox PCI resource mappings, one mapping per card. List each mapping under the `gpus` block with its model alias, e.g. `nvidia-a6000`. That alias is the shared vocabulary for pricing rules (`gpu_model`), flavors (System → Flavors (Proxmox)), this capacity view and project quotas.

The provider's **GPU** tab shows capacity per model: the cards in the mappings for that alias, and how many of them are not free: a server has them, the scan refused them, or their node does not answer. The same tab lists **unpriced flavors**, meaning flavors that match no enabled public price rule and would therefore bill zero. The dashboard has a usage bar per model. It counts the cards for servers and those [for Kubernetes nodes](#cards-for-kubernetes-nodes) together, and a line below a model that has the second kind gives each.

If the portal cannot read the clusters, cards reserved for future nodes may appear free. The dashboard and the project's **Quota** tab show a warning next to the counts. Check again when the clusters respond, even if the project's own usage is available.

### Where the cards sit

A server with several GPUs is fastest when they share a CPU socket, and slowest when the guest sees cards of two sockets in a mixed order. ProxCloud picks the closest free cards and gives them to the server in the order of their places. For that it needs to know where each card is, which the Proxmox API does not say. Run the scan that ships with the installer as root on every node with GPUs:

```bash
scp installer/playbooks/files/gpu-scan.py root@<node>:
ssh root@<node> python3 gpu-scan.py            # read only: the cards, their problems, and what would be written
ssh root@<node> python3 gpu-scan.py --apply    # writes the result into the description of the cards' mappings
```

Run it once, and again after you add, move or remove a card, change its mapping, or change NUMA or IOMMU settings in the firmware. It only writes the `proxcloud …` part of the description: your own text stays, and no mapping is made or removed. For a card without a mapping it prints the command that makes one.

- **It refuses a card** whose IOMMU group also holds another device of the host (a PCI bridge does not count), and one that a VM uses that ProxCloud did not make. ProxCloud then gives that card to no server. Mend the cause and scan again.
- **A card listed in `gpus` belongs to ProxCloud.** Do not give it to a VM by hand: the portal's token does not see VMs outside its pools, and would hand the card out a second time.
- **Two cards in one IOMMU group** only go to one server together. A flavor with one GPU does not get either of them, and the table says so on both.
- **One mapping with several devices of a node** counts as one card for servers, because Proxmox picks the device when the server starts. Make one mapping per card and put these into `gpus` in place of the old one. Leave the old mapping in Proxmox until no server uses it: such a server does not start without it, and all cards of the mapping stay taken as long as it is there. Its GPUs are still billed and counted in the quota: ProxCloud takes the number from the VM's `g-<model>x<n>` tag, so leave that tag as it is.
- **A node that was not scanned** keeps working: its cards are used in the order of their PCI addresses. Servers that ask for one socket (`gpuSameSocket`) are refused there.

The **GPU cards** table on the provider's GPU tab lists every card: its node and address, CPU socket, PCIe switch, link, who holds it and what is wrong with it. The link is the most that the card and its slot both take. Two equal cards can differ in it several times over, and ProxCloud does not choose by it.

Servers that exist keep their cards in the order they have. **Sort GPUs** in that table gives a stopped server the same cards in the order of the table. Ask its owner first: programs in the guest may name GPUs by number.

### Cards for Kubernetes nodes

A card is for servers or for the nodes of Kubernetes clusters, not for both. The nodes of a node group are copies of one template, so ProxCloud cannot choose a card for each: Proxmox gives a node a free one when it starts. These cards therefore share **one mapping per model**, with one entry per card, on as many Proxmox nodes as you like. Its id begins with `k8s-`, which is how `gpu-scan.py` knows it, and `gpus` marks it with `"kubernetes": true`, without quotes around `true`:

```json
{
  "gpu-pve1-1600": {"alias": "nvidia-3090"},
  "k8s-nvidia-3090": {"alias": "nvidia-3090", "kubernetes": true}
}
```

Begin the alias of an NVIDIA model with `nvidia-`. ProxCloud knows by it whose GPU it is: under another name a model is not offered for node groups, and **Create server** does not put the images with the driver first for it.

Customers get these cards through node groups with a GPU flavor, once you turn that on for the Kubernetes provider ([Node groups with GPUs](/docs/platform-admin/cloud/kubernetes-clusters#node-groups-with-gpus)).

To move cards from servers to Kubernetes:

1. Choose cards that no server has, and take their mappings out of `gpus`. A server of a model that has only a Kubernetes mapping is refused. Look at the backups and snapshots too: a restore or a rollback that would bring back a card that is set apart now is refused, and a server that goes back to a mapping you deleted does not start.
2. Delete these mappings in Proxmox. A Kubernetes mapping must be the only one that names its cards.
3. Make the new mapping under **Datacenter → Resource Mappings**, with one entry per card.
4. Copy `gpu-scan.py` of this version to each of its nodes and run it there as root with `--apply`, [as above](#where-the-cards-sit). It writes what it finds, a refusal too, into each entry.
5. Add the mapping to `gpus` with `"kubernetes": true`.
6. Run the script of step 2 of [Managed services](/docs/platform-admin/managed-services) again as root on a node. For every mapping of NVIDIA cards whose id begins with `k8s-` it lets the portal give a cluster's Proxmox token the cards. If it says that the mappings could not be read, run it again. On a site of the installer `make upgrade` does it.
7. Open **Platform setup**, step 8. Its rows `kubernetes-gpu:…` say what is still missing, on this side and on the Kubernetes provider's.

Proxmox may pick any entry, and it starts no VM with the mapping while one entry on that node does not fit the hardware. So **one bad entry takes the whole mapping out on its node**; the other nodes go on. The node offers no card while:

- an entry names several devices or no IOMMU group, or two entries share a card or an IOMMU group. Cards of one IOMMU group can only be cards for servers;
- another mapping names one of the cards, or a device of its IOMMU group;
- an entry was not scanned, or not by the `gpu-scan.py` of this version;
- the scan refused an entry or found another GPU in its IOMMU group, also one without a mapping;
- Proxmox finds that a card has moved or is gone, or does not show the mapping any more;
- a VM has one of the cards by its PCI address;
- a card is not from NVIDIA, or older than Turing: the driver image for nodes does not support it.

**GeForce cards** go to Kubernetes nodes only once you turn them on, as for servers: [GeForce cards](#geforce-cards).

`GET /api/v1/admin/service/{id}/gpu-info` has these cards under `kubernetes`, and so has the MCP tool `get_gpu_capacity`: per node the cards, how many are in use and by whom, how many are free, and each problem with what to do. A card that a cluster holds for a node that is not made yet is in use too, the maximum of an autoscaled node group included. The provider's **GPU** tab shows the same in its table **GPUs for Kubernetes nodes** (from v0.19.0); the tables **GPU capacity for servers** and **GPU cards** are about the cards for servers only.

A VM made by hand that names the mapping has one of its cards, until it is removed from that VM; no new scan is needed then. It is counted only if the portal's token sees the VM, so do not make one outside ProxCloud's pools.

Counting a card as in use is one thing, billing it another. A server of a project is billed for its cards, and they count in its quota, whichever mapping they come from. A VM that somebody put into a project's pool by hand takes a card here, but it is billed and counted in the quota only if ProxCloud lists it as a server: once it has the tag `proxcloud`.

### Servers with the NVIDIA driver

Two images have the NVIDIA driver, Docker and the NVIDIA Container Toolkit inside: `ubuntu-2604-nvidia` and `ubuntu-2404-nvidia`. From v0.19.0 the portal makes them on your site from the plain Ubuntu images it offers: **Add NVIDIA driver** on **System > Template updates** ([Template updates](/docs/platform-admin/cloud/template-updates)). A site that builds its templates can also build them, with `make templates` or the workflow; [images/README.md](https://github.com/mutex-solutions/proxcloud/blob/main/images/README.md#the-nvidia-driver) says how, and what they hold. ProxCloud hands out no NVIDIA file: the packages go from Ubuntu and NVIDIA straight to your site, and NVIDIA's licence applies to you, who run it. Both ways ask for your yes.

Once made, customers see them like any image. They go with a GPU flavor whose card the driver supports:

- **Turing and newer.** For an older card, a Tesla P40 or V100 say, a create or rebuild with these images is refused. Plain images go on working with it.
- **GeForce and Titan cards only after you turn them on**: see [GeForce cards](#geforce-cards).

Plain images, customers' own images and passthrough are not touched by these rules, and a customer who installs the driver by hand is not looked at. If you already offer an image of your own under one of these two names, the same rules apply to it.

In the customer console a flavor with an NVIDIA GPU puts the images with the driver first and picks one by itself. If you arrange images in groups under **System → Instances**, put these images into a group: an image that is in no group is not offered there.

### GeForce cards

NVIDIA licenses GeForce software for cards you own and not for data centres (clause 2.8 of [its licence](https://www.nvidia.com/en-us/drivers/nvidia-license/)), so only you can say whether it fits your site. One switch per Proxmox provider answers for servers and for Kubernetes nodes: **Offer the images for GeForce cards too** (from v0.19.0). It is off until you turn it on.

- **Where it is.** On the provider's **GPU** tab, once the provider has a mapping in `gpus`, and in the dialog **Add NVIDIA driver** when Proxmox shows a GeForce card or cannot say. `PUT /api/v1/admin/service/{id}/nvidia-driver` with `{"geforce": true}` does the same. In the provider's `config` it is `nvidiaDriver.geforce`.
- **While it is off** a create or rebuild of a server with a GeForce or Titan card from an image with the driver inside is refused, and so are a new node group with such a card and more nodes for one that is there, because every Kubernetes node with a GPU runs NVIDIA's driver. The customer reads that the operator has not turned it on, and **Create server** then offers the plain images for that model.
- **What it does not touch:** servers and node groups that exist, also when you turn it off again (a group goes on scaling within its maximum, and its nodes are replaced), plain images and other cards.
- **Which cards count.** ProxCloud tells such a card by the name that Proxmox shows for it, and a card without a name counts as one. A new workstation card can be without a name when the node's list of PCI names is older than the card: `update-pciids` on the node fetches the newest list.

The portal keeps beside it, in `nvidiaDriver.licence`, who confirmed NVIDIA's licence in **Add NVIDIA driver**. No save of the provider changes that.

### Per-project GPU quota

On a project's **Quota** tab, set per-model device limits (`nvidia-a6000 → 4`, or `*` as a catch-all). ProxCloud enforces them when servers with GPUs are created, resized or restored through the client portal or API, and when a Kubernetes cluster gets a node group with GPUs or a higher maximum for one. They count over all of the project's locations, and a node group counts at its maximum: the page shows what it holds beyond the nodes that run. A request that would exceed the limit is rejected with a clear error. No entry means unlimited.

## PowerDNS: Test connection

A PowerDNS provider has **Test connection** on its **Connection** tab. It uses the stored API key, changes nothing and shows a row for each check:

- **api**: the server answers, accepts the key, and its version. If this fails, the reason is shown and nothing else is tested.
- **soa-default**: a warning while the server's `default-soa-content` is still the placeholder PowerDNS comes with. Zones that customers create get a correct SOA record anyway. Zones you make by hand do not until you set it in `pdns.conf`, and zones made before v0.18.0 keep a wrong one until you repair them. A failure means that the server does not answer for its settings, and then no zone can be created.
- **name-server**: each name server of the provider is asked, over TCP port 53, for the customer zone with the highest serial number. A warning means that it has another serial or that the portal cannot reach it. A failure means that it answers but does not serve the zone: customers' domains that point at it do not work there. PowerDNS copies nothing by itself for these zones (kind `Native`), so set up database replication.
- **resolver**: each resolver in `ownershipResolvers`, or `1.1.1.1` and `8.8.8.8` when the provider names none, is asked for a public name. A warning is about that one resolver: it has no answer. A name server that knows only its own domains refuses such a question. Customers can still prove their domains when the other resolver answers. When none does, they cannot, and their page says that no DNS resolver answered. Name resolvers that know the public DNS, unless only domains of your own network are used.

A project can have at most 50 zones. A project with more keeps them and gets no new one.

## Domains at Cloudflare

A provider of the kind `dns-hosted` lets customers connect domains that stay at Cloudflare, each with a token of their own. It has no form yet: add it with the Admin API, as the repository document `docs/cloud-integration.md` shows under "Domains at Cloudflare". Then attach the projects that should have it. Its page shows the optional *site zone*, the ending of the names this cloud gives out itself, and the domain at Cloudflare that holds it. No project can write a name there through the portal, also not in a zone it has on PowerDNS at or below that ending.

**With a site zone, customers get certificates for a domain at any DNS host.** The certificate form then shows them one CNAME record to add, once. It leads to a name below `acme.` in the site zone, for example `<label>.acme.apps.example.net`, where the portal writes the proof of each order for some minutes. The label is of one project and one domain, so nobody gets a certificate through the record of somebody else. Without a site zone a domain has to be a DNS zone of the project, or at Cloudflare with a token. The portal looks for the customer's record in the public DNS, over TCP port 53, at the `ownershipResolvers` of the project's PowerDNS provider, or at `1.1.1.1` and `8.8.8.8` when it names none. While none of them answers, these orders wait, and the page of the customer says so.

- **Keep the ending.** With another one, every customer who made such a record has to change it before his next renewal. His certificates serve until they end.
- **Keep the site's token working.** While it is refused, orders over these records wait, and say that this cloud cannot write its own zone.
- **To clear the site zone, or to move it to another domain,** choose a moment without an order: for the minutes in which a proof stands in it the save is refused. It is also refused while an app has a name in the zone, and the message shows that name. Delete the app first, so that its name does not go on leading to an address that another customer can get.

For names below the site zone itself, once your cloud gives them out: if your domain has CAA records, let the authority in with a line that names no account, since each project has an account of its own. The certificates for these names share the weekly limit of your domain, and a project gets five new ones in seven days. Neither is about the domains that customers prove with a CNAME record: there the CAA records and the limit of the customer's domain count.
