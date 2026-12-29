# Platform setup

**System → Platform setup** takes a new install from an empty portal to the first tenant server. It has eight steps. Each step shows its state, read from the portal and, when you press **Check again**, from the Proxmox VE cluster itself:

| State | Meaning |
|---|---|
| Done | Every check of the step passed. |
| Needs attention | It works, with a warning you should read (for example, no GPU mapping on a cluster without GPUs). It does not block going live. |
| To do | Something is missing or failed. |
| Unknown | The portal could not read the cluster. Fix the connection and check again; an unknown step is never shown as done. |

The page needs read access to services, price plans, the platform configuration and the billing configuration. Without those four, the Dashboard card and the menu entry are hidden.

## 1. Prepare Proxmox

Done by hand, as root, on one node of the cluster. Enter the API token ID you want (default `proxcloud@pve!platform`), say whether the cluster has GPUs to map, and name the store for image imports if you have one. The page then shows one script to paste into a root shell. It creates the `ProxCloudPlatform` role, the pools `pc-templates` and `proxcloud-system`, the user, its token and the ACLs, and it can be run again safely. The token secret is printed once: keep it for the next step. The last lines print what the token holds and the node's certificate fingerprint.

The portal holds no root credential and never asks for one. Turn on the two firewalls yourself in the Proxmox UI: **Datacenter → Firewall → Options → Firewall** and, on each node, **Firewall → Options → nftables**.

## 2. Connect

Enter the API URL, the token ID and secret, and how to trust the certificate. Pin the fingerprint the page shows only after comparing it with `pvenode cert info` on the node. **Test** runs every check at once and lists one row per check: reachability and TLS, the token, both firewalls, the privileges on each ACL path, Proxmox VE 9.2 or later, and the pool `pc-templates`.

**Pool prefix** (default `pc-`): every project gets the pool `<prefix><projectId>`. If another portal already uses this cluster, give this one its own prefix and its own tenant network range: the cluster firewall rules that isolate tenants are owned per prefix, and two portals with the same prefix rewrite each other's rules.

**Save provider** creates the provider with automatic attachment off. You can save with failed checks; the step stays open until they pass. To register another cluster, choose **Add another cluster** and give it a region key of its own.

## 3. Network

The tenant network settings, as a form: the zone kind (simple, VLAN or EVPN) and its id, the CIDR range tenant subnets are carved from (set it once: subnets outside a later range lose the rule that separates them), the exit nodes, an optional public network on a bridge that is not any node's management bridge, and the networks tenants must not reach. Saving keeps every other stored network setting.

**Platform addresses** lets the portal reach managed databases and Kubernetes APIs for updates and checks. Enter up to eight IPv4 addresses or networks from `/24` to `/32` as the services see them. Use dedicated portal addresses only, never a tenant pool, public network, load balancer address, tenant leg or shared NAT. Check any translation outside ProxCloud. The initial list comes from the managed object store's admin sources, otherwise the seed's API sources. Check it before relying on it. Clearing and saving keeps it empty.

A restricted database also allows these addresses on its read endpoint and dashboards. A password is still required. Restricted Kubernetes APIs also allow these addresses; Kubernetes permissions are unchanged. Existing services pick up changes, including removals and switch-off, on the next sync after any pending change finishes. Open services stay open. An address the customer also allows stays allowed.

**Server seeds** says how a new server on a network with DHCP gets its hostname, password and SSH keys. A server that cannot get them boots with the template's hostname, no password and no guest agent, and nothing reports it, so the step needs attention until you choose (it does not block going live):

- **By URL from** the API address shown: tenant servers download their seed from it. Choose this only when they can reach that address and trust its certificate. When the API has no base URL and the provider sets no seed URL, this choice is disabled: every seed goes on an ISO.
- **On an ISO**: the seed goes on a CD in the server. Choose this for a LAN install or a certificate tenant servers do not trust, for example the one-host install with TLS mode `internal` (its own CA).

Servers on a network without DHCP always get an ISO. **Save server seeds** changes only this choice; the other seed settings of the provider are kept.

## 4. Storage

**Detect** lists the cluster's storages with a proposed storage profile for each. Confirm the profiles, pick the default, the store for image imports (it needs the `import` content type; only a store that holds files can take it, such as a directory, NFS, CIFS or CephFS, and an attached ESXi host is read-only and not offered) and the store for server backups. New backup store choices must be shared, allow `backup` content, and be active on at least one node. The page explains how to add NAS stores to Proxmox and how to connect TrueNAS for tenant file shares.

## 5. OS templates

Done as soon as the cluster has at least one published OS template, for example from `images/build.py`. Otherwise the step walks you through importing the published images: the template updates switch of the install (`./proxcloud-up.sh install --template-updates` on the one-host install), an optional GitHub token (public images in the signed catalog need none), the smoke-test network, the OS and nodes to import, and **Publish all that passed**, which publishes every template whose smoke test passed. Nothing is published without that click.

## 6. Catalog and pricing

Shows the default flavors, quota and price rules before anything is created. **Apply** asks you to confirm the rates: they become invoices. Only missing items are created; an existing public price plan is never replaced. The step also lists flavors that no price rule matches, which would be billed as zero.

The step warns for each live Kubernetes, database, object storage or container registry provider without a price rule in an enabled public plan. One filtered rule clears the warning, so check every engine you offer. Private plans may already cover usage. Review **System → Price plans** before adding a paid rule: it also charges matching earlier usage in the open billing cycle, except for the container registry, where it counts from then on. A price of 0 marks a deliberately free service. The warning does not block go-live.

## 7. Go live

**Go live** needs a fresh check of the cluster. Finish steps 2 to 5 and complete or explicitly skip step 6.

- **First cluster:** Go live turns on automatic attachment for new projects, runs a sync and attaches projects created during setup.
- **Additional cluster:** Go live syncs this cluster first. If the sync fails, check that **Compute** is on in the provider's **Services** tab and try again. After a successful sync, choose the projects to attach. None are selected by default. The step is complete once at least one project is attached. Go live leaves automatic attachment unchanged. You can turn it on separately in the provider's **Projects** tab.

An idle job scheduler does not block Go live. Nothing syncs or bills on a timer until you turn it on (`./proxcloud-up.sh install --scheduler` on the one-host install).

## 8. Managed services (optional)

Kubernetes clusters and databases for tenants need a platform cluster. This step shows whether one is installed and links to **System → Managed services**, where it is set up; see [Managed services](/docs/platform-admin/managed-services). It comes after Go live and never holds it back. Once you set [GPU cards apart for Kubernetes nodes](/docs/platform-admin/cloud/connect-a-cloud#cards-for-kubernetes-nodes), the rows `kubernetes-gpu:…` of this step say what is still missing before a customer can use them.
