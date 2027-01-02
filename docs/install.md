# Install ProxCloud

`installer/` orchestrates the platform installation from a site inventory. Proxmox API access alone is **not** enough: the selected path also needs management-host SSH/sudo, reachable storage/network/DNS, an unused OS-build address and the dependencies below. Split services and sandboxes require additional prepared templates and network settings; defaults do not allocate safe site addresses for you.

```sh
cd installer
cp -r inventory/example inventory/mysite
$EDITOR inventory/mysite/hosts.yml inventory/mysite/group_vars/all/proxcloud.yml inventory/mysite/group_vars/all/vault.yml
make preflight INVENTORY=inventory/mysite
make install INVENTORY=inventory/mysite
```

The stages are designed for convergent re-runs, but `make install` is **not** a read-only check: changed pins/site values can reconcile resources, and some stages execute operational commands. Review the selected playbooks, inventory and migration gates before re-running on an existing site. A re-run preserves the Proxmox provider's console-set storage profiles, default profile and confirmed classes unless site group_vars override them; network, API URL and templates follow the site. Managed-provider registration and immutable machine templates have additional limits described under split mode.

**Back up `inventory/mysite/generated/`.** It holds the encryption key, database passwords and Proxmox token secrets. The encryption key cannot be recovered, and without it the stored provider secrets are lost. The directory is gitignored.

The BOM pins the broker-free chart/API at the stable release **v0.19.1** (after the
first stable `v0.4.0`); its tag publishes the images and app chart. Use
`images.build: true` (default) from a checkout containing the new core, or set
`images.build: false` once you have verified the `v0.19.1` chart and images are
pullable from your site.
`images.build: false` with an older Rabbit-dependent release is refused before
stage 40 writes secrets; the pin itself is not proof that images/packages exist.
No Git tag or release publication is performed by the installer. Public development
container images do not establish a public chart/release pin. A clean
`images.build: false` install from the released artifacts, and live installer
acceptance, have not been performed for this release.

**Current evidence (2026-11-10):** Debian 13 and Ubuntu 24.04 OS-template canaries
completed build, smoke and build-network cleanup on a development PVE 9.2 host.
The new Kubernetes static ISO seed mode has tests and full Packer configuration
validation, not a real ISO/reboot/Goss canary. These checks do not certify the
installer's split path end to end; dated lab reports below remain historical.

## What you need

| | |
|---|---|
| Installer host | Linux with `python3`, `openssl`, `docker` and `helm`; `make deps` creates a virtualenv with `ansible-core`. SSH to the management host(s). `docker` and `helm` are for `images.build`, the default. |
| Proxmox VE | 9.2 or newer, datacenter firewall on, nftables firewall on every node. For EVPN tenant networks, `frr-pythontools` on every node. For `mode: split`, `libpve-access-control` 9.2.1 or newer on every node (`pveversion -v \| grep access-control`; [why](proxmox-permissions.md#the-mint-grant-in-m1)); the installer does not check it. |
| `simple` SDN zones | Stage 60 tries to set and check [gateway MAC announcements](cloud-integration.md#gateway-mac-changes-on-simple-zones) on Proxmox nodes it can reach with root privileges through the optional `pve` inventory. It names unverified nodes, prints the manual commands, and continues. |
| Management host | `mgmt.placement: ssh` (default): 1 or 3 Linux hosts with sudo, 4 vCPU and 8 GiB RAM or more, that are **not** Proxmox nodes. `mgmt.placement: pve-vm`: the installer creates the VMs. Three servers need published images (`images.build: false`). |
| Network | The management host reaches the Proxmox API, port 8006, and the internet (k3s, charts, images). OS-template builds use a reserved unused static address on the template bridge/access VLAN; the build host must reach its SSH port and the guest must reach working DNS/package repositories. DHCP is not required for OS templates. |
| Credential | A root-equivalent Proxmox credential for the install, in the vault. The portal itself runs on a least-privilege token the installer creates ([proxmox-permissions.md](proxmox-permissions.md)). |

Ansible uses OpenSSH `StrictHostKeyChecking=accept-new`: first contact records the key without a prompt, a repeat accepts the same key and a changed key stops the connection. Verify first contact on a trusted network or provision the key beforehand. Hosts listed in the inventory keep their SSH arguments. For management and object-store VMs that it adds to the inventory, the installer uses the site's `generated/known_hosts` and `mgmt.ssh_common_args`. Before requesting a new clone in stage 25 or 45, it clears only that VM's address from the site file, so a retry works even if the wait for the clone was interrupted. For any other change, verify the new key independently before updating the matching entry.

## Stages

| Stage | Playbook | What it does |
|---|---|---|
| 00 | `00-preflight.yml` | Version, firewall, FRR, reach, refuses a Proxmox node as management host, refuses a tenant network the portal would refuse at stage 60 (see `network.kind`), detects storage and proposes profiles, pins the API certificate ([what is checked](#the-certificates-the-installer-checks)), fio class suggestion. |
| 05 | `05-storage.yml` | With a NAS: creates `nas-templates`, `nas-capacity`, `nas-backup` over NFS. |
| 10 | `10-pve-identity.yml` | Roles, users, privilege-separated tokens, ACLs and pools. `mode: split`: also the rows on each PCI mapping of [GPUs for Kubernetes nodes](proxmox-permissions.md#gpus-for-kubernetes-nodes) (from v0.19.0), so run `make upgrade` or `make services` after you made one. |
| 25 | `25-mgmt-vms.yml` | `placement: pve-vm` only: the management VMs. |
| 20 | `20-templates.yml` | OS templates through [images/build.py](../images/README.md), from the selected management host. |
| 30 | `30-mgmt-cluster.yml` | k3s with embedded etcd: started once, on a site known to be fresh. A new server joins one that answers; a new version or setting goes through the servers one at a time ([rules](#placement-of-the-management-cluster)). |
| 35 | `35-local-images.yml` | `images.build`: builds images and chart from this checkout, into a registry on the management cluster. A tag that is there with its chart, which is pushed last, is not rebuilt. The consoles show the release when the checkout is at its tag with no local change to the image sources, else `X.Y.Z-dev+<commit>`. |
| 40 | `40-mgmt-platform.yml` | Read-only existing-site migration gate, then ArgoCD and Applications: cert-manager, CloudNativePG, ProxCloud (API, consoles, Keycloak, PostgreSQL durable jobs). No new RabbitMQ. Scheduler/debug off unless explicitly enabled; workers always finish queued work. |
| 45 | `45-object-store.yml` | The object store, see below. |
| 50 | `50-services-cluster.yml` | `mode: split`: Cluster API and CAPMOX on the mgmt cluster, then the services cluster and its platform. See "Split mode" below. |
| 55 | `55-sandbox-cluster.yml` | `mode: split` with `sandbox.enabled`: the sandbox cluster's vnet, the cluster from the kamaji chart, then `deploy/sandbox-cluster` on it. See "Sandbox cluster" below. |
| 55 | `55-sandbox-registry.yml` | `sandbox.registry.address` set: the sandbox registry (Zot on the services cluster, its bucket on the object store), the images of `deploy/templates/images.yaml` copied in and pre-pulled on every sandbox node. Also run by `make upgrade`. See "Sandbox registry" below. |
| 56 | `56-sandbox-edge.yml` | `sandbox.enabled`: the public entry of sandbox ports: `sandbox-proxy` and its MetalLB address, the wildcard certificate on the services cluster and its copy, the DNS record and TSIG key on PowerDNS, the HAProxy entry appliance. Also run by `make upgrade`. See "Sandbox ports" below. |
| 60 | `60-register.yml` | Best-effort gateway MAC announcements for `simple` SDN zones, the [clean-up of leftover SNAT rules](cloud-integration.md#leftover-snat-rules) on the Proxmox nodes, logins, an Admin-API key, the Proxmox provider, fio suggestions; on the first run `deploy/seed/seed-operator.py` (platform and billing configuration, flavors, public price plan, quota). `mode: split`: looks which build of the Cluster API provider for Proxmox the services cluster runs, and once `v0.9.2-pc.5` or later is the only one that runs, has the portal write `config.cluster.gpuNodeGroups: true` on the Kubernetes provider `<provider name> Kubernetes` of this site where the key is absent (from v0.19.0; stage 50 brings the build, so `make services` comes before `make upgrade`; [GPU node groups](managed-k8s.md#gpu-node-groups)). While its rollout has not finished, or if two providers of this site have that name, it writes nothing, says why and goes on: run `make upgrade` again. Prints the URLs. |

Stage 40 no longer installs, waits for, upgrades or removes the RabbitMQ operator.
Existing brokers/operators/PVCs remain for recovery; new sites need none.
A site that began without RabbitMQ (first installed at v0.4.0 or later) has nothing to decide here: leave
`proxcloud.jobs_migration` alone. Up to v0.17.1 stage 40 stopped every later `make install` and `make upgrade` of such a site
and asked for this decision; the installer of a newer release does not. Keep the values if you answered `cutover` to get past
that stop: the site's Application holds the answer, so the inventory has to give it on every run.
**Before upgrading a site that has or had RabbitMQ**, complete the
[stop-producers, drain/reconcile, snapshot and retain runbook](postgres-jobs-migration.md),
including live Argo `Prune=false,Delete=false` protection. Set
`proxcloud.jobs_migration` with your explicit retain/cutover decision and evidence;
stage 40 fails before applying anything if the required proof/protection is missing,
or cluster discovery is forbidden/unavailable. It never deletes or patches the broker.
cert-manager stays for TLS/ingress and the CSI gateway. k3s's bundled Traefik and
ServiceLB serve the portal on the management host's ports 80 and 443. Stage 30 raises Traefik's limit for one
request from 60 seconds to an hour, for uploads, with a `HelmChartConfig` named `traefik` in `kube-system`. On a management
HA site, `make upgrade` adds the timeouts to the unchanged HA values installed by v0.20.0-rc.1. If the site has its own
values, the installer leaves them alone and lists the arguments to add if no read timeout is set. MetalLB and
the services cluster arrive with split mode.

**cert-manager v1.21.4** (`cert_manager_chart`, the platform BOM's pin; v0.10.2 to
v0.16.0 pin v1.21.3, older ones v1.20.2).
1.21 lists Kubernetes 1.33 to 1.36, so the installer's 1.35 is inside it, and none
of upstream's three 1.20 to 1.21 breaking items touches what the installer sets (the
values are `crds.enabled: true` only). **No drill covers this path.**

- Stage 40, the management cluster: `make upgrade` re-applies the cert-manager
  Application with the new version, and ArgoCD upgrades it in place, CRDs included.
  The stage's wait (`rollout status deploy/cert-manager-webhook`) can pass on the old
  Deployment before ArgoCD has synced; read the Application (`k3s kubectl -n argocd
  get application cert-manager`) for Synced and Healthy at v1.21.4.
- Stage 50, the services cluster (split mode): `make upgrade` does not run it, so
  cert-manager moves there at the next `make install` (`helm upgrade --install`
  from charts.jetstack.io, in place). Besides the product, plugin-barman-cloud uses
  it there (two Certificates and an Issuer, `cert-manager.io/v1`); none of the
  breaking items touches them.

**Cilium 1.18.16 to 1.19.12 and proxmox-csi 0.5.15 to 0.5.17** (`cilium_chart`,
`proxmox_csi_chart`) are on the services cluster only, so stage 50 moves them, at the next
`make install`; `make upgrade` does not. Cilium 1.19 lists Kubernetes 1.32 to 1.35, so
1.35.10 is inside it. While a node's Cilium agent restarts, open connections keep going, new
pods wait, and DNS through Cilium's proxy fails on that node. Mounted volumes stay
mounted. [managed-services.md](managed-services.md#a-cilium-move) has what upstream
changed and the pre-flight check to make first. **No drill covers this path.**

**Kamaji 26.12.5-edge and etcd v3.6.18** are on the services cluster only.

- **Kamaji** (`kamaji_image`) moves at the next `make install`, with more CPU and memory for the controller and no reports to
  the vendor ([managed-services.md](managed-services.md#a-kamaji-and-etcd-move)).
- **A new services cluster gets an etcd of three members** (`kamaji_etcd_chart`, `kamaji_etcd_image_tag`): 8 GiB of
  storage, 50 thousandths of a core and 256 MiB of requested memory each, on different nodes where there are enough, and a defragmentation on Sundays.
- **An etcd of three members that is there keeps the CPU request it has**, also none, and stage 50 says so when it has none. A
  new request replaces all three members, and nothing in the installer checks one before the next goes. Give it one
  [by hand](#a-cpu-request-for-an-etcd-that-runs) before a cluster takes cluster chart 0.2.2 or later.
- **An etcd with one member stays as it is**, at the chart and the image it has, and stage 50 says so. Its
  restart would stop the API of every tenant cluster, some for minutes, and the installer does not grow it. Tenant
  clusters with three control planes go on as before. What such a site misses:
  - the two fixes in etcd's permission check, which keeps the tenants' data apart
    ([which](managed-services.md#a-kamaji-and-etcd-move)), and the defragmentation;
  - high availability: three API servers of a tenant cluster still stop with that one member. The portal does not know how many
    members there are on such a site. It takes `SET_HA` and says so.
- **The installer does not renew etcd's certificates**, with one member or three. The chart signs them for one year, and when
  they end every tenant API stops. See the date with
  `kubectl -n kamaji-system get secret kamaji-etcd-certs -o jsonpath='{.data.server\.pem}' | base64 -d | openssl x509 -noout -enddate`.
- When the StatefulSet `kamaji-etcd` is gone and its volume is still there, stage 50 stops: a new etcd would not start on it.

`barman_plugin` stays at v0.15.1: a new plugin restarts every PostgreSQL and FerretDB database with backups.
**No drill covers this path.**

**CloudNativePG 0.29.2** (`cnpg_chart`) is on both clusters. `make upgrade` moves it on the management cluster, the next
`make install` on the services cluster. The new operator replaces its instance manager inside the running database pods,
so neither the portal's own database nor a tenant's restarts
([managed-services.md](managed-services.md#a-database-operator-move)). Stages 40 and 50 also shorten the shutdown of
each of these databases (`smartShutdownTimeout`, 180 to 5 seconds, without a restart), so that a later restart takes about half a
minute and not over three. A stage goes on when that fails: stage 40 shows an ignored error, stage 50 a line with
`WARNING`. **No drill covers this path.**

**Ubuntu 26.04 on the management servers.** From v0.20.0 stage 30 sets the kernel setting
`kernel.apparmor_restrict_unprivileged_unconfined` to `0` on each of them, in `/etc/sysctl.d/90-proxcloud-apparmor-stack.conf`. Without it
PostgreSQL cannot start there on kernel 7.0.0-42 or later ([why](managed-services.md#known-issue-no-postgresql-database-on-a-node-image-built-before-2026-11-16)).
A container that runs already keeps its old label: delete a database pod that hangs at its start, and it comes up.

**k3s v1.35.12+k3s1** (`k3s`, was v1.35.10+k3s1) is on the management cluster. Stage 30 of `make upgrade` moves it, one
server at a time.

- **Why:** Kubernetes 1.35.12 fixes CVE-2026-124275 and CVE-2026-126533. Only an administrator of that cluster could use them.
- **What stops:** the API of the management cluster while k3s restarts. Your pods and the databases keep running. Then k3s replaces the
  pods it brings along, and their images come from Docker Hub at that moment. A slow download makes these gaps longer:
  - Traefik (3.7.15 to 3.8.1), one pod, and the ServiceLB pod of each server (klipper-lb v0.4.17 to v0.4.18), one server at a time. Together
    they serve ports 80 and 443: the portal, the sign-in page and `s3.<domain>` can fail for some seconds, and open connections are cut.
  - CoreDNS (1.14.7 to 1.15.0), one pod. Until the new one is ready no name resolves inside the management cluster, and the
    portal can fail where it opens a new connection.
  - The local-path provisioner (v0.0.37 to v0.0.38) and metrics-server (v0.9.0 to v0.9.1). No customer uses them, and volumes that exist stay.
- **What stays:** Traefik's chart is the same upstream version. Its notes from 3.7.16 to 3.8.1 change nothing for an Ingress
  or the `IngressRoute` of the object store. Tried in a container on data that 1.35.10 had written: both answered as before, and
  the store's admin paths stayed closed.
- **Run on a test site** with three management servers and `object_store.mode: vm`, without TLS and without a sandbox cluster, asked from outside twice a second
  at one server's address: the portal, the sign-in page, the API and `s3.<domain>` were away once for 12 seconds and four more times for up to 3 seconds. Every
  pod of the portal, Keycloak and the database kept running. With the download blocked on the second server the run ended red there, the third server
  stayed on the old version and the portal answered; once repaired, the next run finished, and one more changed nothing.
- **When it stops:** stage 30 goes on to the next server only when this one's API server reports the pinned version. A download that
  fails, or an old k3s that still runs after 5 minutes, ends the run there; the servers after it are untouched. The message names the
  server and the exit status and not the command, which can hold the join token. When
  `k3s --version` already shows the new one, run `systemctl restart k3s` on that server. Then run `make upgrade` again.
- **Sign-in:** Keycloak itself is not restarted: its chart and images stay as they are (`keycloakx` 7.2.0).
- **Images:** from this start on k3s writes a pulled image to the disk before it counts as complete ([why](managed-services.md#a-machine-with-broken-images-after-a-power-loss)).
- `services.k8s_version` stays at 1.35.10: with a sandbox cluster, `make upgrade` orders that version for its machines, and
  their node templates (`services.templates`) are built by you for one version.

**The sandbox nodes and the sandbox registry** (`make upgrade`, stage 55, only with `sandbox.enabled`):

- **gVisor 20261225.0** goes onto the sandbox nodes, one at a time. Sandboxes that run stay
  ([details](managed-sandbox.md#41-sandbox-proxy)). Every run of this stage also restarts Cilium on these nodes, with a new version or
  without one: a DNS lookup in a sandbox can fail while the agent of its node restarts.
- **Zot v2.1.24** (`zot_image`, was v2.1.22), only with `sandbox.registry.address`, replaces the one pod of the registry. For some seconds no image is pulled, pushed
  or built; a template build in that moment fails and must be started again. Sandboxes that run do not notice. The images stay in the bucket.
  The pods that keep the templates' images on the nodes are replaced too, for pause 3.10.2. A site without that address has neither.

**Packer 1.16.3 and Helm v3.22.2** (`packer`, `helm`) are for a new installation. A management host that has these programs keeps them: no
stage replaces `/usr/local/bin/packer` or `/usr/local/bin/helm`. To get the pinned one, delete the file on the selected management host. The next
`make templates` installs Packer again, and stage 35 (`images.build`) or stage 50 (split mode) installs Helm.

When one of them or `clusterctl` (split mode, stage 50, the same folder) does not start, delete it as well: before this release a download that broke
off could leave half a file, and the next run took it for installed. Now it leaves none, and the next run downloads it again.

**`mgmt.placement: pve-vm`, with the group `mgmt` of the inventory left empty**: `make upgrade` works there from this release on. Before, it never
reached the management cluster, which moved at `make install`. With `images.build: true`, the default, it stopped in stage 35 with
`list object has no element 0`; with `images.build: false` it skipped every stage of that cluster and ended without an error. So the first
`make upgrade` moves everything on the management cluster that is pinned here. A site that lists its VMs in the inventory keeps that list.

### A CPU request for an etcd that runs

From cluster chart 0.2.2 the control planes of tenant clusters request CPU
([why](managed-k8s.md#cpu-of-a-hosted-control-plane)). An etcd beside them that requests none is served last on a busy machine, and
every API server waits for it. The installer's own sandbox cluster takes the chart of the checkout at the next `make upgrade` or `make install`, so do
this **before** that one: the request first, then `make services`, then `make upgrade`. A later `make install` keeps the request. On the first management host, for three members:

```bash
export KUBECONFIG=/root/services.kubeconfig
healthy() {   # every member answers and sees a majority
  for member in 0 1 2; do
    kubectl get --raw "/api/v1/namespaces/kamaji-system/pods/kamaji-etcd-$member:2381/proxy/health" | grep -q '"health":"true"' || return 1
  done
}
hold() { kubectl -n kamaji-system patch statefulset kamaji-etcd -p '{"spec":{"updateStrategy":{"type":"RollingUpdate","rollingUpdate":{"partition":'"$1"'}}}}'; }

hold 3 &&     # no member is replaced yet
kubectl -n kamaji-system set resources statefulset kamaji-etcd -c etcd --requests=cpu=50m &&
for n in 2 1 0; do
  until healthy; do sleep 5; done
  hold "$n" && kubectl -n kamaji-system rollout status statefulset kamaji-etcd --timeout=10m || break
done
until healthy; do sleep 5; done
```

When it waits for longer than some minutes, a member does not come back: stop it, and repair that member before you go on. For an etcd with
one member the line with `set resources` is enough. It restarts the member, and the API of every tenant cluster is away for that,
of some for minutes. **No drill covers these commands.**

## Options

[`installer/playbooks/group_vars/all/defaults.yml`](../installer/playbooks/group_vars/all/defaults.yml) documents every option; [`versions.yml`](../installer/playbooks/group_vars/all/versions.yml) pins every version. Override them under `proxcloud:` in the site's `group_vars`; the two are deep-merged. A changed version of k3s, clusterctl, packer, helm or the database backup plugin needs its new `*_sha256` too. The ones most sites touch:

| Option | Default | Choices |
|---|---|---|
| `mgmt.placement` | `ssh` | `ssh`, `pve-vm` |
| `ingress.domain` | `<mgmt ip>.sslip.io` | Your domain; the portal uses `app.`, `admin.`, `api.`, `id.`, `s3.` under it |
| `ingress.tls` | `none` | `none`, `acme` (Let's Encrypt, needs public DNS), or the name of a TLS Secret |
| `images.build` | `true` | Builds images and chart from this checkout and pushes them to a registry on the management cluster. Only with one management server: the others could not pull the images, so preflight refuses it with three. Before you grow such a site from one to three, set `false` and run `make upgrade`, with a release that is not older than your checkout. `false` pulls the release pinned in `versions.yml` from `images.registry` (for that, a release must be published) |
| `images.pull_secret` | none | `{username, password}` for a private registry |
| `network.kind` | `evpn` | `evpn`, `simple` (one node), `vlan` (needs `network.bridge`, and `network.vlan_min` to `network.vlan_max` as whole numbers from 1 to 4094 with `vlan_min` at most `vlan_max`). `network.isolation: evpn` needs `evpn`, and `network.cidr_pool` is IPv4 `/24` or larger: preflight refuses anything else, as the portal would at stage 60 |
| `object_store.mode` | `vm` | `vm`, `truenas-app`, `external`, `ceph-rgw` |
| `templates.per_node` | `auto` | `auto`: a copy per node unless the default profile is on shared storage |
| `templates.os` | `[debian-13, ubuntu-2404]` | Any slug of [images/README.md](../images/README.md#os-choices-and-safe-defaults) |
| `templates.accept_nvidia_licence` | `false` | `true`: you accept [NVIDIA's licence](https://www.nvidia.com/en-us/drivers/nvidia-license/) for its driver, which applies to you, who run the site. Needed only with `ubuntu-2604-nvidia` or `ubuntu-2404-nvidia` in `templates.os`; without it stage 20 stops before it builds anything ([more](../images/README.md#the-nvidia-driver)) |
| `storage_profiles`, `storage_classes` | detected | Override detection; confirm a fio suggestion |
| `update_check` | `on` | `on`, `off`, `log`. With the published images (`images.build: false`) the portal asks the project once a day for the newest version, the first time when it first starts, and the project counts installations by it. Set `off` before the first `make install` for no request at all ([update-check.md](update-check.md)) |
| `certificates.letsencrypt` | `false` | `true`: customers get certificates from Let's Encrypt through the portal, which renews them ([configuration.md](configuration.md#certificates-the-portal-gets)). It accepts the subscriber agreement of Let's Encrypt |
| `customer_iso.storage`, `customer_iso.staging_claim` | none | [Customer ISOs](customer-iso.md#the-storage-with-the-installer): the store on Proxmox, and the volume where the portal keeps an import before the copy |
| `vault_continuity.*` | none | `host_path`, `domain` and `node` of the [independent Vault disk](vault-continuity.md#independent-online-anchor). Managed Vault stays closed without it |
| `portal_values` | `{}` | [More portal settings](#more-portal-settings): environment, volumes, monitoring, the Vault listener and the Vault sign-in client |
| `jobs.scheduler_enabled`, `jobs.debug_triggers` | `false`, `false` | Gates for new scheduled work/debug routes, **not** a pause of existing durable jobs. Enable scheduling deliberately after cutover. `debug_triggers` alone mounts the unauthenticated `POST :8081/debug/*` job triggers: lab installs only. On demand, use the authenticated `/api/v1/admin/job/*` endpoints ([jobs-scheduling.md](jobs-scheduling.md#manual-triggers)). |
| `jobs.maintenance_enabled` | `true` | The portal's own upkeep ([maintenance jobs](jobs-scheduling.md#maintenance-jobs)); it charges nothing and runs with the scheduler off too. `false`, with `scheduler_enabled: false`, starts a restored database without new timed jobs; work already queued in it still runs. |
| `jobs.worker_concurrency`, `jobs.poll_interval`, `jobs.lease_duration` | `2`, `1s`, `1m` | Per-pod worker bounds: `1..16`, `100ms..1m`, `10s..10m`. |
| `database.instances`, `database.status_read_replica` | `1`, `false` | Replica opt-in for history/metrics only, requires at least two instances. Queue/finance use `-rw`. |
| `jobs_migration.*` | unset | Only a site that has or had RabbitMQ: explicit retain/cutover, old producers/consumers stopped, drain/reconciliation and snapshot evidence; [runbook](postgres-jobs-migration.md). |

### More portal settings

Some guides give a setting as a value of the portal's Helm chart, for example under `api.extraEnv`. On a site that the installer made, put the same YAML under `proxcloud.portal_values` in the site's `group_vars` and run `make upgrade`. Do not change the Deployment or the Argo CD Application by hand: the next sync or installer run takes such a change back.

```yaml
proxcloud:
  portal_values:
    api:
      extraEnv:
        - {name: PROXCLOUD_PLATFORM_ENABLED, value: "true"}
        - {name: PROXCLOUD_METAL_A_ENABLED, value: "true"}
        - {name: PROXCLOUD_METAL_SITE_FILE, value: /etc/proxcloud/metal/site.json}
        - {name: PROXCLOUD_VAULT_METERING_ENABLED, value: "true"}
      extraVolumes:
        - name: metal-site
          secret: {secretName: proxcloud-metal-site}
      extraVolumeMounts:
        - {name: metal-site, mountPath: /etc/proxcloud/metal, readOnly: true}
      vaultNative:
        enabled: true
        existingSecret: proxcloud-vault-native
        allowedSources: [192.0.2.60/32]
    keycloakConfigCli:
      vault:
        hosts: [vault.example.org]
        existingSecret: vault-oidc
```

- **Allowed:** `api.extraEnv`, `api.extraVolumes`, `api.extraVolumeMounts`, `api.metrics`, `api.tracing`, `api.projectMetrics`, `api.vaultNative` and `keycloakConfigCli.vault`. The installer decides the other values, and preflight refuses them here. Set Vault continuity and ISO staging with their own keys in the table above. Preflight also refuses Vault values that the chart would not render, and an `extraEnv` name that the installer or the chart already sets.
- **Lists replace each other.** Keep all entries of `extraEnv` in one place. Every `value` is a quoted string.
- **Vault listener:** Keep `PROXCLOUD_PLATFORM_ENABLED` set to `"true"` in `api.extraEnv` when `api.vaultNative.enabled` is true. See [managed Vault prerequisites](managed-vault.md#1-check-the-site).
- **Secrets:** make a Secret in the portal's namespace on a management server (`k3s kubectl -n proxcloud create secret generic ...`) before you run the installer, and name it here. For a variable use `valueFrom: {secretKeyRef: {name: ..., key: ...}}`. The inventory and the Argo CD Application hold these values in clear text, so preflight refuses a variable whose name says password, secret, token or key and that has a `value`.
- After a change of such a Secret alone, restart the API: `k3s kubectl -n proxcloud rollout restart deploy/proxcloud-api`.
- The Vault values, `vault_continuity` and `customer_iso.staging_claim` need a portal of v0.20.0 or later.
- Stage 40 waits until Argo CD has rendered the portal Application and applied the API's Deployment, and fails with Argo CD's message when it does not.

**Monitoring (v0.20.0 or later):** operator metrics, OTLP traces and customer project scrapes are off by default. Follow [Switch it on](monitoring.md#switch-it-on) to create the Secrets and choose your scraper peers. On installer sites, put the Helm example under `proxcloud.portal_values` and run `make upgrade`. The dedicated metrics port does not go through the public ingress.

### Proxmox endpoints and cluster CA (stage 60)

**Before routing between locations**, check `config.installerNetwork` on the Proxmox provider.
Stage 60 records the management ingress and, when present, the sandbox entry's public IPv4 address
(`sandboxIngress`). In split mode it also records the services subnet (`platformPrefix`), API and nodes
(`platformCidrs`) and MetalLB pool (`loadBalancers`). If an older split site lacks `platformPrefix`,
run `make upgrade` there once to repeat stage 60 before saving a second installation through the portal API.

The installer has no installation record in the console. On a retry, keep the registered provider name.
With one Proxmox provider, you can change the primary endpoint. Stage 60 keeps stored failover addresses
if you omit `pve.portal_api_urls`. With multiple Proxmox providers, stage 60 also requires the site's
`operator-seeded` marker and a matching portal endpoint (primary or explicit failover).

Set `network.blocked_cidrs` to a YAML list of IP addresses or CIDR strings, even for one range
(`blocked_cidrs: ["192.0.2.0/24"]`). Use `[]` for none. Stage 00 rejects a single string or an invalid entry.

Stage 60 fills these settings on an upgrade too. It replaces local `blockedCidrs` with
`network.blocked_cidrs` from inventory. Removing a range there removes that local block on the next
run. No installer request confirms or clears a peer fence. Review the
[proposal at each location](cloud-integration.md#several-proxmox-clusters) before connecting them.

`pve.api_url` is the installer's endpoint; `pve.portal_api_url` is the portal's
primary endpoint, falling back to `api_url`. `cluster_ca` below also counts for the
[installer's own connection](#the-certificates-the-installer-checks). They are not interchangeable when the
installer uses a bastion/forward. To register failover, explicitly supply **every
additional portal-reachable** endpoint under `pve.portal_api_urls`. Stage 60 copies
the list, in order, into the existing provider field `config.apiUrls`; it does not
discover or replace addresses with the installer-side endpoint.

The portal sends a stored token only to the addresses it was entered for. When a registered provider gets a
new address, stage 60 first tests the installer's platform token through the portal at each new address alone, then
saves it with them. If one of them does not answer or does not accept that token, for example because you replaced it
in the console, the stage stops and changes nothing on the provider. Correct the address, or change the addresses in
the console, enter the token's secret there, and run the stage again. The token for block volumes of tenant clusters is
replaced in the same run: the installer's own (`csi@pve!gateway`) is entered again, and one that the portal made gets a
successor. If that last step fails, press **Turn on block volumes** on the provider's page.

Stage 60 does not have the Kubernetes token for customer ISOs or the seed inventory token. If the provider stores
either, the portal refuses the address change and stage 60 shows the refusal. Save the new addresses under
**Cloud providers → Connection** with the platform token secret and each of those stored token secrets in the
same save, then run stage 60 again.

```yaml
proxcloud:
  pve:
    api_url: https://installer-pve.example.org:8006
    portal_api_url: https://pve1.example.org:8006
    portal_api_urls:
      - https://pve2.example.org:8006
      - https://pve3.example.org:8006
    # PUBLIC certificate only, obtained and verified through your trusted operator channel.
    # Never paste a private key. This maps to config.caCert, NOT an ignored config.clusterCA key.
    cluster_ca: "{{ lookup('ansible.builtin.file', inventory_dir ~ '/pve-root-ca.pem') }}"
```

The public PVE cluster CA is normally available to an authorized operator as
`/etc/pve/pve-root-ca.pem`. Do not copy a node's private key or use an unverified
network download as your trust source. The installer only validates the supplied
certificate bundle locally (PEM parsing, certificate-only blocks, at most 64 KiB);
it does not prove that a particular endpoint presents a chain issued by that CA.
The existing PVE client verifies the certificate chain against `config.caCert`
without checking the hostname, for PVE node IPs/VIPs. `caCert` takes precedence over
`fingerprint`, but `insecureTls: true` bypasses both; explicitly supplying a CA
therefore also writes `insecureTls: false`. An expired, wrong or non-signing CA
still fails the real connection rather than falling back to a fingerprint or
insecure TLS. An empty, malformed, missing-file or private-key input stops payload
resolution before a provider POST/PUT; it never selects another trust mode.

**Existing-site migration / retry rules:**

1. Back up the site's configuration and generated secrets through the existing
   private backup process. Inspect the registered provider's public connection
   fields in the admin console; do not export its encrypted credentials.
2. With both new inputs omitted or `null`, stage 60 keeps installed `apiUrls`,
   `caCert`, `fingerprint` and `insecureTls` exactly, including absent keys (system-CA
   verification). A fresh site with no CA retains stage 00's pinned leaf
   fingerprint. Existing `pve.fingerprint` and `portal_api_url` inputs still work;
   one leaf pin generally cannot verify different nodes' certificates.
3. For CA-backed failover, supply the verified public CA and the additional
   portal-reachable URLs. `portal_api_urls: []` deliberately clears only the
   additional list. `cluster_ca: ''` is invalid, **not** a request to erase trust;
   to leave installed trust unchanged, omit it or use `null`. Trust-mode removal
   remains an explicit admin-console action, not an installer default.
4. Plan/run stage 60 only under your normal change authorization: the complete
   playbook also manages logins, seeds and other providers and performs its existing
   live connection test. `make upgrade` is **not** a registration-only preview; it
   runs other stages too. This change has only offline test/render/syntax evidence,
   not fresh-install, failover, restore or live migration acceptance.
5. Stage 60 requires a unique matching name identifying a valid `CLOUD`/`proxmox`
   row before and after creation. A duplicate name or collision with another
   provider kind stops registration; resolve it in the admin console rather than
   letting the installer repurpose a row. On retry it uses the same row, sends no
   `secret` on its configuration PUT and keeps rotated `tokenId`, service toggles,
   detected capabilities and unrelated config. Only connection and the
   installer-owned network, storage and template fields are reconciled; an unchanged
   payload skips the PUT. This is sequential rerun safety, not cross-process CAS.

Offline regression commands (no endpoint or private inventory required):

```sh
installer/.venv/bin/python installer/tests/test_registration.py
installer/.venv/bin/python installer/tests/test_filters.py
installer/.venv/bin/python installer/tests/test_identity_migration.py   # stage 10 against a fake Proxmox API, about 3 minutes
```

### The certificate of Proxmox in a template build

Stage 20, `make templates` and, for a new management VM (`placement: pve-vm`), stage 25 and `make mgmt-scale` check the
certificate of Proxmox before they send the image token. With `pve.cluster_ca` they check it against that CA. Without it
they accept only the certificate that preflight pinned in `generated/pve-fingerprint`. The certificate they check against
is written to `generated/pve-ca.pem`; it is public.

Stage 25 uses `pve.api_url`, stage 20 uses `pve.portal_api_url` where it is set. If that leads to another node than
`pve.api_url`, the node has another certificate: set `pve.cluster_ca`.

In stage 20 Packer also checks the name. The host in `pve.portal_api_url` (else `pve.api_url`) must be in the certificate of the
node that answers. A certificate that Proxmox made holds the node's name and its address. For a shared address or another
name, give the nodes a certificate that has it.

### Access over plain HTTP

`ingress.tls: none` is for a lab or a management network you trust. A browser has no WebCrypto outside a secure context, so the consoles would refuse to sign in: the installer sets `allowInsecureAuth` on both consoles, which makes them log in without PKCE, and stops requiring PKCE on the Keycloak clients; credentials cross the network in the clear. Use `acme` or a TLS Secret on anything else.

### Placement of the management cluster

Never on a Proxmox node: k3s and `pve-firewall` fight over FORWARD and AppArmor, and evictions read the ZFS ARC as used memory. Preflight refuses it.

```yaml
proxcloud:
  mgmt:
    placement: pve-vm
    vm: {servers: 1, ips: [192.0.2.30/24], gateway: 192.0.2.1}
```

Leave the inventory group `mgmt` empty for `pve-vm`: the installer fills it from `mgmt.vm.ips`. When running a management playbook directly, put
`playbooks/mgmt-hosts.yml` and `playbooks/mgmt-probe.yml` before it to discover and select a server. The VMs go into pool `proxcloud-system`, which the platform token cannot touch. Stage 25 finds them by VM ID, pool and name on whichever node they run, and stops without a change when another guest has one of the IDs.

The installer grows a new VM's boot disk before setting cloud-init and starting the VM. A retry skips growth if the disk already meets the requested size. For a VM already configured by an older installer, check and grow an undersized disk in Proxmox before retrying.

The installer prefers the first healthy k3s API in inventory order and skips unavailable hosts and existing members whose API is not ready. It bootstraps embedded etcd only when every listed server is known empty and there is no record of an existing cluster in `generated/`. Otherwise an empty server must join a healthy member. If none answers, restore the existing cluster before retrying. This selection does not move portal URLs or the non-HA CSI gateway address, which still name the first configured server by default.

`mgmt.ha` defaults to `"off"`. The [three-host preview](../installer/ha-inventory.md) requires a separate `database` stage before `on`. Preflight warns rather than blocking a non-HA site if it cannot verify the following:

- Three management VMs on separate Proxmox nodes. Preflight looks up existing VMs and their disks in Proxmox on each run, because placement can change. If two or more VMs use the same shared store, set `mgmt.vm.storage_redundant: true` only if that store can tolerate a storage machine failing. Different storage IDs do not prove that the backends are independent.
- For `placement: ssh`, three separate physical machines with independent or redundant disk storage. Set `mgmt.failure_domains_confirmed: true` only after verifying both.
- No more than 250 ms of clock skew between management servers, and every clock synchronised. An SSH round trip too long to verify the bound is reported separately from measured skew. A single management server that is not synchronised gets the same warning. Name time servers in `mgmt.ntp_servers` where the distribution's do not answer: [Time](../installer/ha-inventory.md#time).

Stage 30 writes `/etc/rancher/k3s/config.yaml.d/90-proxcloud.yaml`. Keep installer-managed options in `mgmt.k3s_extra_args` as long flags, for example `--kubelet-arg=node-status-update-frequency=4s`. Stage 30 moves equivalent legacy flags out of the systemd unit without restarting solely for the migration. A changed option or k3s version restarts one server at a time and waits for its local API before continuing. With more than one etcd member, a server restarts only while the others keep the quorum: with one of three down, the run warns, leaves the other two on their running version and settings, and goes on. Bring the server back and run it again. To replace one that is gone for good, follow [Replace a lost server](../installer/ha-inventory.md#replace-a-lost-server). Deleting the Node alone does not unblock the other two: an etcd of two members cannot lose one. Do not set conflicting settings in other k3s config files or systemd drop-ins.

### Storage classes

Preflight detects each storage's type and proposes profiles: `std` on ZFS, `ceph` on RBD, `capacity` on an NFS store with `images` content. An NFS store that also holds `iso` or `import` content is the template store, not a profile. With hosts in the inventory group `pve`, it also runs fio on a 4 GiB scratch volume per storage and suggests a class (`generated/storage-classes.json`):

| p99 sync-write latency | Class |
|---|---|
| under 1 ms | `performance` |
| 1 to 5 ms | `standard` |
| over 5 ms, or under 2,000 randread IOPS | `capacity` |

This is only a suggestion. It lands as `suggestedClass` on the provider, and the operator confirms it in the admin console or with `storage_classes`. The thresholds are `preflight.fio_*`. A NAS's cache can flatter randread, so latency decides first.

### Object store

| Mode | What happens |
|---|---|
| `vm` | A RustFS VM in `proxcloud-system`, cloned from the Debian template, with an XFS data disk on `nas-capacity` when present (qcow2, so the VM can be snapshotted), else on the default profile's storage. |
| `truenas-app` | The TrueNAS community catalog app on the NAS pool, driven through the TrueNAS REST API (`vault.truenas_api_key`). |
| `external`, `ceph-rgw` | Nothing is deployed. `ceph-rgw` registers `object_store.{endpoint,access_key,secret_key,region}` as the `ceph-s3` provider. Its key belongs to an RGW admin user with caps `users=*;buckets=*;usage=*`. Preflight refuses blank values and stage 60 tests the endpoint and key through the API before storing anything. A re-run writes the corrected endpoint or rotated key to the provider. `region` is what tenants see and send, so use the zonegroup's `api_name` or keep `us-east-1`; it is read only when the provider is created. |

For `vm` and `truenas-app`, the public endpoint is `s3.<domain>` through the management ingress with `/rustfs/admin`, `/minio/admin` and the console blocked. The root credentials are generated, FTP, SFTP and WebDAV are off, and the internal buckets `cnpg-backups` and `etcd-snapshots` get versioning, Object Lock GOVERNANCE and a user limited to the bucket.

[Portal database backups](portal-database-backup.md#enable-backups) are opt-in through `proxcloud.database.backup`. Use a published chart at 0.20.0 or later or a local build that includes the backup templates. Stage 40 installs Barman Cloud on the portal management cluster and keeps the backup settings on upgrade. Only the names of pre-created Secrets go in inventory.

Stage 45 creates `cnpg-backups` **after** the portal is deployed. To reuse that bucket, finish installation before enabling portal backups. The stage also makes the [portal's key and its expiry rule](portal-database-backup.md#the-installers-bucket) for the folder `portal/`. Use the HTTPS endpoint `https://s3.<domain>` with `s3.pathStyle: true`. For an existing portal, first set `schedule: ""`; add the schedule only after verifying WAL archive progress.

The off-site copy, OTLP metrics and k3s backups to the bucket are not automated.

## Day 2

If the live Application already enables portal backups, copy its `cnpg.backup` values into `proxcloud.database.backup` before upgrading. Stage 40 refuses to omit live backup settings or to use an incompatible chart. Afterward, [verify fresh WAL and a completed base backup](portal-database-backup.md#verify-the-first-backup-and-monitor-freshness), even if Argo CD reports `Synced`.

**Before `make upgrade` to 0.20.0, dump the portal database.** `make upgrade` takes no backup, and the 0.19.x
API does not start on the database once the 0.20.0 API has started. The chart README has
[the dump and the way back](../deploy/charts/proxcloud/README.md#going-back-from-0200): take the Argo CD steps
there, on the management cluster (`proxcloud.namespace` of your inventory in place of `proxcloud`, if you set
one). Do not use `make upgrade` of an older checkout to go back: it is not tested and moves the other pins too.

Wait for all native rating workers and admin API replicas to finish upgrading before changing
[price plan assignments](billing.md#price-plans-and-price-plan-rules). Older versions can drop the start time
of an assignment and charge for usage before it began.

| Command | What it does |
|---|---|
| `make upgrade` | After bumping `versions.yml`: stages 00, 10 (Proxmox identity), 30 (k3s), 35 (images), 40 (chart, operators), 55 (registry: copies the newly pinned sandbox images in), 56 (sandbox edge) and 60, and with a sandbox cluster stage 55 (cluster), which takes gVisor and the rest of `deploy/sandbox-cluster` to this release. It does not run stage 50. In split mode run `make services` yourself, and **before** `make upgrade`, when a pin it uses changed (CAPI, CAPMOX, kamaji) or when this checkout has another version of `deploy/charts/proxmox-kamaji-cluster`: stage 55 points the sandbox cluster at that version, and only stage 50 puts it into the site's own chart registry (`services.chart_repo`). Until it is there, that cluster keeps running and none of its machines can be changed. Run it once for v0.20.0 in any case: it [closes that registry to other pods](#the-sites-own-chart-registry). The same order serves a site first installed with v0.16.1 or older: its database provider pins a chart before 0.6.0, with which the portal makes no new PostgreSQL database, and stage 60 moves it to `deploy/charts/database-cluster` of this checkout once stage 50 has put that chart into the registry ([chart pin](managed-dbaas.md#chart-pin--platform-update)). In split mode stage 10 also moves the portal's mint grant of an install from before 2026-11-16 ([an existing site](proxmox-permissions.md#an-existing-site)); a task that fails with `NOT FINISHED` and is ignored means another portal token of the Proxmox cluster still needs its own script run. |
| `make services` | Split mode: stages 00, 10 and 50, the part that `make upgrade` leaves alone, and the [clean-up of leftover SNAT rules](cloud-integration.md#leftover-snat-rules). It can replace machines of the services cluster: read [Split mode](#split-mode-managed-kubernetes-and-databases) first. |
| `make identity-check` | What stage 10 would grant, align and take away, writing nothing. Run it before an upgrade that changes grants. |
| `make templates` | Build new template versions now. Keeps two per OS and node. |
| `make storage-rebench` | Re-run fio. Never changes the class of a live volume. |
| `make add-node NODE=pve4` | Checks the node (version, empty, chrony, latency) and, before the join, that an SDN apply harms nobody: no edit that nobody applied, and no leg added by hand on `services.network.bridge` ([a leg on another bridge is not seen](managed-services.md#the-path-from-tenants-to-the-platform)), drops the QDevice when the member count turns odd, joins, FRR, SDN apply, the [clean-up of leftover SNAT rules](cloud-integration.md#leftover-snat-rules), its template copies, fio, re-detect. Safe to re-run on a member. |
| `make remove-node NODE=pve3` | [Takes a node out of the cluster](#remove-a-node), one that runs or a dead one. Stops while the node has a guest or a template that is not proven to be on another node too; changes nothing before the node is off. |
| `make mgmt-scale` | Joins new servers to etcd. At an HA site, [replace one permanently lost server](../installer/ha-inventory.md#replace-a-lost-server) while two healthy members remain. |
| `make rustfs-upgrade VERSION=x.y.z` | Read the release notes and advisories first, and add the release digest to `versions.yml`. Downloads the pinned binary and checks it, then stops RustFS, takes a VM snapshot, installs and verifies, also that the version is the one you named. A failed download stops nothing. After a failed check, the same command with the same version starts and verifies again and keeps the snapshot from before the upgrade. One upgrade or rollback of the VM runs at a time: a second one of the same site directory waits, and one from another installer host or directory is refused. If that other run is dead and cannot be repeated there, remove `/run/pc-rustfs-upgrade` on the VM. |
| `make rustfs-rollback` | Rolls the VM back to that snapshot, binary and data together. Anything written since is lost. |
| `make backup-key` | Split mode, once after the first `make upgrade` to v0.19.1 or later: [changes the key of the backup bucket](#the-key-of-the-backup-bucket). |
| `make gateway-move TO=vip` | Split mode with `mgmt.ha: "on"`: [moves the managed clusters to the gateway VIP](../installer/ha-inventory.md#move-the-managed-clusters), and with `TO=first` back to the first management server. |

`add-node` needs SSH from the node to an existing member (`pvecm add --use_ssh`). On a 2-node cluster it does not set up the QDevice for you: it needs a machine outside the cluster.
If `add-node` reports that it removed a QDevice but the join did not finish, wait for the join to settle and check `pvecm status`
on an existing member. A lost connection does not mean the node failed to join. If the cluster still has an even member
count and no QDevice and you abandon the join, restore the tie-breaker with `pvecm qdevice setup HOST`.
`add-node` also tries the [gateway MAC workaround](cloud-integration.md#gateway-mac-changes-on-simple-zones) on the new node when
applicable, including on retries; if it cannot verify the setting, it warns and continues.

### Add a portal-installed Proxmox server

Use this path for a cluster with per-project EVPN (`proxcloud.network.isolation: evpn`) and OS templates.
See [New physical servers as Proxmox nodes](metal-hosts.md) for setup, approval and recovery.
The new server needs the **same storage layout as the existing members**:
the cluster's storage list replaces the server's own list at join. A matching filesystem alone does not create the same pools.
Keep the installer's inventory, vault access and `generated/admin-api-key.json` on one installer host. List an existing member
by its Proxmox name in `pve`, with root SSH. Verify the management and member SSH host keys for the account running the installer.
Use a trusted management network: the first SSH connection to a freshly installed server accepts a new key but never a changed one.

1. From `installer/`, run `make server-media INVENTORY=inventory/mysite`. The `pve_iso` and `pve_iso_sha256` pins in
   `playbooks/group_vars/all/versions.yml` must match the cluster's major and minor release. Use the amd64 image and checksum
   from [Proxmox](https://enterprise.proxmox.com/iso/). Allow 6 GiB free in `/var/tmp` on a member, 2 GiB there on the installer
   and 2 GiB on each management host for the image. The command verifies the download, checks that the prepared image contains
   one unchanged placeholder and publishes the same file on every management host. An intact set is reused.
2. Append the printed volume and read-only mount to [the portal settings](#more-portal-settings). Put the printed `iso` and
   `isoSHA256` in `hosts` in the [Metal site file](metal-a.md#site-file-wire-and-engine). Include the installer account's SSH
   public key in `hosts.sshKeys`. Apply the chart settings and restart the API with the updated site file. Making the image
   alone does not enable joins. Repeat the media step when changing release or adding a management host, and use the new
   path and digest together. Do not remove an image still in use.
3. Run `make servers INVENTORY=inventory/mysite` once, then enable the timer below. Without `hosts`, or with no work, it
   exits without contacting a new server. After approval and installation, the portal closes the node to placement first.
   The installer checks its identity and disk, uses the first member's package sources (not its subscription) and exact
   `pve-manager` version, then runs `add-node` with HA maintenance enabled before SDN. The sources must work on the new node.
   The new node gets its own copy of every template, also when the default storage is shared, because the test needs one there.
   Right before opening, it looks as root for guests on the node, because the portal cannot see those outside its own pools.
   With any guest besides the templates in `pc-templates`, the node stays closed. A successful portal test and opening end
   maintenance. Subsequent commands include the node from `inventory/mysite/servers.yml`.

On the installer host, adjust the user, checkout and inventory paths. The service account must be able to run the command
without prompts. Save as `/etc/systemd/system/proxcloud-servers.service`:

```ini
[Unit]
Description=Join approved Proxmox servers
After=network-online.target

[Service]
Type=oneshot
User=installer
WorkingDirectory=/opt/proxcloud/installer
ExecStart=/usr/bin/make servers INVENTORY=inventory/mysite
```

Save as `/etc/systemd/system/proxcloud-servers.timer`:

```ini
[Unit]
Description=Check for newly installed Proxmox servers

[Timer]
OnBootSec=60
OnUnitInactiveSec=60
AccuracySec=1s

[Install]
WantedBy=timers.target
```

Run `systemctl daemon-reload` and `systemctl enable --now proxcloud-servers.timer`. Another run against the same site exits
while one holds the lock. Leave `generated/server-next.json` and `generated/server-next.yml` in place after an interruption:
the next run consults the portal and resumes, including after opening. If the portal refuses the join, look for the reason
in the output of `make servers` or `journalctl -u proxcloud-servers.service`. For a stopped server, read the reason, correct
it and choose **Try again** in the console. You cannot cancel a server while it is joining: the command may be adding it to the
cluster. Let `make servers` finish first. If it loses the connection to the new server during the join, it waits up to two
minutes for the command there to end. Even if the command is still running after that wait, the installer removes the
server's temporary access to the cluster. It reports the failure only once it can verify that the original member is no
longer adding a node or has left the cluster. Otherwise, the server stays in **joining** and the next run tries again. A
failed join can leave an even cluster without a QDevice. The installer reports this if it sees it after the join settles;
if you abandon the join, follow the QDevice recovery instructions above.

If the portal restarts during a test, check the leftovers before choosing **Try again**. The next test cleans up test VMs with the
`pc-probe` tag and networks it can identify. It does not remove an untagged VM or a zone left without its network. Check
Proxmox task history and SDN settings; remove those leftovers by hand only if you confirm they belong to the test.

Cancellation skips cleanup if the installer already confirmed it. If cleanup was interrupted, a resumed or cancelled join
can use a different inventory member only if that member has quorum and confirms the original member has left the cluster.
The installer removes the old temporary key through the remaining member before resuming the join or finishing cleanup.
To abandon a half join, follow [Remove a node](#remove-a-node) with
`make remove-node NODE=pve4 INVENTORY=inventory/mysite`, then cancel in the console. If you reinstall at the same address,
verify the new SSH host key at the server console. Then run `ssh-keygen -R ADDRESS` as the installer account on the installer
host. If the join already stopped at SSH, choose **Try again**; another installation is not needed. The timer never removes
a member, reinstalls a server or controls its power.

### The certificates the installer checks

The installer logs in to Proxmox with a credential that owns the cluster, and with `object_store.mode: truenas-app` to
TrueNAS with an API key. For these logins and its own requests to the two APIs, every command compares the certificate on
each connection before it sends anything. Plain `http` is refused, except to a forward on the same machine. A certificate
passes when one of these is true:

- It is the pinned one: `pve.fingerprint` or `nas.fingerprint` in the inventory, else the file `generated/pve-fingerprint`
  or `generated/nas-fingerprint`. Without either, the first command that connects writes the file and prints what it saw
  (`First contact with ...`). Compare that line with the server's own: on a Proxmox node, `openssl x509 -noout -fingerprint -sha256 -in /etc/pve/local/pve-ssl.pem`,
  or `pveproxy-ssl.pem` in the same folder when the node has one.
- Proxmox only: `pve.cluster_ca` is set, the certificate is signed by it, and it names the host of `pve.api_url`. A renewed
  node certificate then needs no step here. With `cluster_ca`, no unknown certificate is recorded on first contact.

The template build (`images/build.py` and packer, stages 20 and 25) checks the same certificate, through `generated/pve-ca.pem`.

**Not checked yet:** programs that the installer sets up with a limited token of their own. For these, the pin and
`cluster_ca` have no effect, so keep the path to the Proxmox API on a network that you trust:

- On the services cluster: the storage driver (Proxmox CSI) and the machine provider (Cluster API), each with a token that
  `50-services-cluster.yml` gives it, and the machine provider again for the sandbox cluster (`55-sandbox-cluster.yml`).

#### A renewed certificate

A command that stops with `It is not the pinned one ... Nothing was sent` met another certificate. When you renewed it
yourself, compare the fingerprint in the message with the server's as above. Then correct the `fingerprint` in the
inventory, or delete the file in `generated/` when the inventory has none, and run the command again. When you did not renew
it, find out what answers at that address first. A portal that pins the same certificate needs the new fingerprint too:
**Cloud providers** in the operator console.

### Remove a node

It needs root SSH to another member that is online, in the inventory group `pve` under the name that it has in Proxmox.
`pve.api_url` must not be the address of the node that goes.

1. Run `make remove-node NODE=pve3`. It changes nothing. It stops with a list of every server, container and template that
   it cannot prove to be on another node too, with the pool and the storage of each, and says how to move them. A template
   outside pool `pc-templates` may be a customer's private image. Proxmox does not move a template that linked clones still
   use: move the disks of those servers to another storage first, or delete them.
2. Move what the list names, or delete what nobody needs, and run the command again. **Proxmox does not move every machine:**
   it refuses a machine that has a disk `vm-9999-pvc-…` on the node's own storage, because that is the volume of a cluster and
   not the machine's own. These are workers with volumes, and machines of the [managed platform](managed-services.md) with databases,
   etcd or object storage. Such volumes stay behind and are lost with the node:
   - Once the node is no member any more, the next sync ends the bill of the customers' volumes among them
     ([more](managed-k8s.md#9-how-a-cluster-lands-on-proxmox), "A node or a store that was removed").
   - Make sure first that nothing has its only copy there. A database of three instances goes on with the other two, but the
     lost one does not come back by itself: its volume was on that node. A database of one instance comes back from its backup only, so
     take a new backup and check it. The same holds for any other service with one copy.
   - Never take two members of the customers' etcd away at once
     ([which members are where](managed-services.md#when-a-machine-or-a-proxmox-node-stops)).
   - Then take the node out of the group's nodes in the platform's settings and apply, while the node still runs. The platform
     builds the group's machines on the nodes that are left and deletes the one here. The node of the platform's control plane
     cannot be changed.
   - The platform does not replace a lost machine by itself. With the seed's kubeconfig,
     `kubectl -n pc-platform delete machine NAME` makes Cluster API build a new one
     ([more](managed-services.md#failure-retry-cancel-and-remove)). It builds it on the same Proxmox node, so for a node that is gone
     change the settings first. Do not delete a control plane machine that way.

   The last two points were not run on a site. They are for the managed platform that the portal installs. The services cluster of an
   installer in split mode has its own machines: read there first what runs on the node.

   The command counts a template as a copy only when both were imported from the same artifact by [Template updates](template-updates.md) (same name and tags, `pc-src-`
   among them), the other node is online, and the disks are on the node's own storage. A template that the installer or a
   pipeline built has no such proof: delete it on the node yourself (`qm destroy ID --purge`) when the other nodes have
   their own build of that image.
3. When the list is empty, the command asks you to power the node off. Do it, then run
   `make remove-node NODE=pve3 ARGS='-e pc_node_is_off=true'`. It refuses until Proxmox reports the node as offline and the
   member that does the work does not see it either; a node with status `unknown` may still run. Then it takes the entries
   of the proven copies out of Proxmox and removes the member. The disks of the node are not erased. Never start the node
   again in that network with its old installation.

The list has no ISO files, backups, snippets or disks without an owner on the node's own storage. Copy what you need before
you power the node off. If the last step fails half way, a copy can be left with pool `none` and the next run stops at it: put
it back with `pvesh set /pools/pc-templates --vms ID` on another member and run the command again.

Once the member is removed, `make remove-node` removes its entry from the generated `servers.yml` under the same site
lock as `make servers`. If only the inventory update failed, or an older removal left a stale `servers.yml` entry, run
`make remove-node` again with the same site and node name. The command checks that the node is absent from both the
Proxmox API and the surviving member before cleaning up an earlier removal. If the node is listed by hand in `hosts.yml`,
remove that entry from the `pve` group yourself before running other installer commands. On an older installer without
this cleanup, remove the stale `servers.yml` entry by hand while no `make servers` is running, after confirming the member is gone.

**A dead node** goes the same way: nothing is asked of it. What HA protects moves to another node by itself. For the rest the
command says how to move a guest's configuration file to another member. The guest works again there if its disks are on
shared storage. What had its disks only on the dead node must come from a backup. Delete a template of pool
`pc-templates` that lost its disks right after you moved its file (`qm destroy ID --purge`): the portal offers it until
then. In a cluster of two nodes without a QDevice the member that is left has no quorum and the command stops: run
`pvecm expected 1` there first.

## Per-organization SSO: restrict Keycloak's egress

If you enable per-organization SSO, Keycloak calls URLs tenants choose, and a DNS name checked when it was saved can
point at an internal address later. No check in the API can close that. Allow Keycloak egress to DNS, its database and
the public internet on 443 only, and deny the pod, service, node and management networks, the Proxmox, TrueNAS and
database addresses, and `169.254.0.0/16`. A `NetworkPolicy` with `ipBlock` `0.0.0.0/0` and an `except` list does it on
a CNI that enforces policies. The installer does not apply one, since the ranges are specific to the site.

## Credentials

- **Proxmox tokens:** Stage 10 keeps successfully minted secrets in `generated/` even if another mint fails. Retry after the API recovers. The installer never rotates an existing token; if its secret is missing locally, supply it in the installer vault.
- **Installer's admin key:** `proxcloud-api admin-key create -description installer`, run in the API pod by stage 60, mints an Admin-API SigV4 key directly in PostgreSQL. It needs database access and no login, which is what makes it usable before the first operator exists. Stage 60 registers the provider and runs the first-run seed (`deploy/seed/seed-operator.py`) with it; no client takes the password grant. Delete it from the admin console (API keys) if you do not want to keep it, and remove `generated/admin-api-key.json`.
- **Operator login:** user `keycloak.operator.username` in realm `proxcloud-admin`, password in `generated/operator-password`. That realm has no self-registration, because every login in it is an administrator.
- **Customers:** realm `proxcloud`, with self-registration on.

**The system journal.** Up to v0.20.0-rc.1 the installer's modules wrote their arguments to the system journal of the host they ran
on: your control host and the management server. Among them are the installer's Proxmox token (or its login ticket) and, where the
site uses them, the PowerDNS and TrueNAS API keys. They no longer do. Old entries stay in the journal: if other people
can read it, or it is forwarded to a log server, replace these credentials in Proxmox, PowerDNS and TrueNAS and in the site's vault.
A run with `ARGS=-vvv` prints them on the screen: do not share that output.

## Split mode: managed Kubernetes and databases

**Without the installer.** A ProxCloud that was not installed from here, for example the [Compose install](../deploy/compose/README.md), can build managed Kubernetes and databases from the operator console instead: `./proxcloud-up.sh install --managed-services` sets `PROXCLOUD_PLATFORM_ENABLED` and turns VM template updates on with it (the job imports its two images through them), and System → Managed services then builds a seed VM and one platform cluster with the node groups `system`, `kamaji` and `dbaas`. That path needs no management host and no root credential in a vault; it has block volumes for tenant clusters only with the gateway listener (`--cluster-gateway`), and it does not adopt the services cluster of this section. See [managed-services.md](managed-services.md) for the steps and for when to use which path; for managed object storage (`spec.objectStore` enabled on such a platform), the DNS record `s3.<site>` and the ports the ProxCloud API host must reach on the gateway are in [managed-object-storage.md](managed-object-storage.md#network-and-dns). The rest of this section is the installer's path.

Stage 50 passes the Proxmox CSI configuration directly to `kubectl` on standard input. It no longer writes a temporary token file on the management server.

`proxcloud.mode: split` adds stage 50: Cluster API and CAPMOX on the mgmt cluster build a kubeadm **services cluster** of PVE VMs, which then runs Kamaji, its own Cluster API, ArgoCD, MetalLB, proxmox-csi and the database operators. ArgoCD's `default` project is locked there (no source, no destination): every Application on that cluster belongs to `proxcloud-k8s` or `proxcloud-dbaas`. While one there is still in `default`, stage 50 names it and stops before the lock: locked, it would stop syncing, and deleting it would delete nothing it created (on a tenant cluster, its control plane and VMs would stay). A Kubernetes provider whose ArgoCD AppProject is `default` (Admin → Cloud providers, or `config.argocd.project`) puts its tenant clusters there: set it to `proxcloud-k8s`, move its clusters' Applications, then run stage 50 again. Stage 60 registers the Kubernetes and database providers. Tenant clusters get persistent volumes from `services.kamaji.rwx_gib` (a NAS dataset per cluster) and from proxmox-csi through the CSI gateway, which stage 40 turns on in split mode: see [managed-k8s.md](managed-k8s.md#9-how-a-cluster-lands-on-proxmox). Stage 60 only registers these two providers when they do not exist yet, so `services.kamaji.*` and the chart version count at the first registration, and a re-run changes nothing on them. To change one later, see "Changing a setting later" in [managed-k8s.md](managed-k8s.md#2-provider-setup-admin--cloud-providers--add-provider--kubernetes). `services.iso_storage` (default `local`) receives each new node's kubeadm join token until the node joins: preflight refuses a shared store there, and on an install from before this rule `make upgrade` re-runs stage 10, which narrows the services token to that store and then checks with PVE that it is the only ISO store the token sees (`make identity-check` shows the changes first), see "Bootstrap ISOs" in [managed-k8s.md](managed-k8s.md#9-how-a-cluster-lands-on-proxmox).

1. Build the node templates **separately** (`images/k8s-node-template.sh`, see [images/README.md](../images/README.md#kubernetes-node-templates) and the [static quickstart](quickstart.md#d-managed-kubernetes-databases-and-sandboxes-split)). The GitHub workflow defaults `network_mode=static` and reads cluster values from the secrets of the GitHub environment `pve-build-1`; direct script use must explicitly set `PVE_BUILD_NETWORK_MODE=static` or it selects legacy DHCP. Static mode uses a private NoCloud seed ISO, `BUILD_IP`/gateway/DNS and an explicit SSH host; it needs xorriso/OpenSSL and scoped ISO upload/delete access, not a DHCP server or inbound runner HTTP route. Use separate `PVE_TEMPLATE_STORAGE` (`images`) and `PVE_ISO_STORAGE` (`iso`) when needed. Stage 50 only consumes the resulting template IDs; it does not run this builder or consume its Actions Secrets. The static path still requires real ISO/reboot/Goss acceptance for the selected Kubernetes version.
2. Set `proxcloud.services` in the site's group_vars ([defaults.yml](../installer/playbooks/group_vars/all/defaults.yml) documents it): the network, `templates`, `control_plane`, one `workers` entry per PVE node a zone should exist on, and `kamaji.version_images`. A database with replicas needs a worker per replica, on different nodes. `object_store.mode` must be `vm` or `truenas-app`, because database backups go to the installer's own bucket. Preflight checks all of this.
3. `make install`.

The services subnet must be reachable from tenant networks (it holds the API endpoints and database addresses) and must reach the PVE API. Stage 10 grants what per-cluster tokens need, see [proxmox-permissions.md](proxmox-permissions.md#managed-kubernetes): read that first, since it gives the portal token `Permissions.Modify`.

**What ran where:** `50-services-cluster.yml`'s template and `files/services-platform.sh` ran on a lab through hand-written drivers, against a site already installed in `allinone`. Preflight in split mode and stage 60's registration ran on that lab against that cluster, and a project attached to both providers. The playbook itself and stage 10's split grants have not run end to end on a clean site.

When stage 50 was cut off while it installed Cluster API, run it again: on both clusters it installs the providers that are missing. It leaves a provider that is there at its version. Every run then gives the Proxmox provider this release's image and its memory, waits until the controller of each provider runs, and stops at one that does not, also at one that is scaled to zero.

A re-run of stage 50 from a release that changed the control plane's kubeadm configuration in `services-cluster.yml.j2` (the release with kube-vip's 60 s lease and the kubelet's `node-ip` does, and v0.20.0, which names the same kube-vip image by digest) **replaces the services cluster's control plane machine**: Cluster API joins a second control plane VM and then deletes the first. That needs one spare address in the services network's range and room for one more control plane VM on its node while it lasts, and the API address can be away for up to a minute when the old machine's kube-vip does not release it. This roll has not run on a lab.

Stage 50 cannot change the machines of a running cluster: a `ProxmoxMachineTemplate` is immutable, so a changed size, template or pool in `proxcloud.services` fails the apply. New control plane machines default to 4 cores and 6 GiB of memory. On a re-run, stage 50 keeps the previous defaults where it finds them (2 cores before v0.20.0, 4 GiB before v0.17.0) and reports the size. Set `proxcloud.services.control_plane.cores` before the first install to choose another size. A re-run of stage 50 that moves Cilium can take more memory than such a machine has ([measured on platform clusters of that size](managed-services.md#memory-of-the-control-plane)), and the stage does not check it. Moving an `allinone` site with a hand-built services cluster onto this stage means rebuilding that cluster.

### Where databases may connect to

From v0.20.0 stage 60 sets `config.database.egressFence: "public"` on the database provider of the site and applies the right for it on the
services cluster. The databases then reach public addresses and the backup store, and no longer the site's private network. This happens
at the first provider sync after `make upgrade`, without a restart. [What that closes, and how to keep it off](managed-dbaas.md#where-a-database-may-connect-to).

### The site's own chart registry

Stage 50 puts the charts of Kubernetes clusters and databases into a registry on the services cluster (`services.chart_repo`), and ArgoCD
installs them from there. Before v0.20.0 every pod of that cluster could write to it. Now only ArgoCD reaches it, and what it reaches
only reads: a push needs a `kubectl port-forward` to the pod, which takes the admin kubeconfig of the cluster. With `images.build: true` the
registry on the management cluster is the same, and stage 35 changes it at `make upgrade`.

`make upgrade` does not run stage 50, so a site in split mode gets this with:

```bash
cd installer
make services INVENTORY=inventory/mysite   # read the notes on stage 50 above first: it can replace machines
```

It also pushes both charts of this checkout again, over whatever the registry has under their versions, and restarts ArgoCD's
repository server and cache, so that ArgoCD fetches them again. **It does not push older versions**, and a cluster or database keeps the version it was
made with. Compare those with the published charts once, on the management server as root:

```bash
export KUBECONFIG=/root/services.kubeconfig
kubectl -n argocd get applications.argoproj.io -o jsonpath='{range .items[*]}{.spec.source.chart} {.spec.source.targetRevision}{"\n"}{end}' | sort -u
kubectl -n proxcloud-registry port-forward deploy/pc-registry 15000:5001 &
# for each line that the first command prints:
chart=database-cluster version=0.7.3 work=$(mktemp -d)
helm pull oci://127.0.0.1:15000/charts/$chart --plain-http --version $version --untar -d $work/site
helm pull oci://ghcr.io/mutex-solutions/charts/$chart --version $version --untar -d $work/published
diff -r $work/site $work/published && echo same
# at the end, stop the port-forward: stages 35 and 50 use the same port
kill $!
```

A version that was installed from a checkout between two releases can differ from the published one, or have no published one at all, for that reason. If you cannot explain a difference,
treat the clusters and databases on that version as changed by somebody else: look at what ArgoCD applied to them, then push the published
chart (`helm pull` without `--untar`, `helm push <file> oci://127.0.0.1:15000/charts --plain-http`) and run `make services` again.

### The key of the backup bucket

Up to v0.19.0 every database on the services cluster held one key, that of `cnpg-backups-svc`, and it reaches the backups of
every project. From v0.19.1 stage 60 gives the portal the admin address of the object store, and the portal makes
[a key for each project](managed-dbaas.md#one-key-for-each-project-on-an-operators-store), for new databases and for those that are
there. No database restarts. The old key has to be changed once, because customers may have read it:

```bash
cd installer
make upgrade    INVENTORY=inventory/mysite   # the new portal, and stage 60
make backup-key INVENTORY=inventory/mysite   # a new secret for cnpg-backups-svc
```

`make backup-key` waits up to 20 minutes until no Secret on the services cluster has the old key. It stops and changes nothing
while one has it, or while a PostgreSQL backup or recovery runs, and names them. Then it writes a new `generated/rustfs-cnpg-secret`, sets it on the store
and on the provider, and takes the right to bypass the retention from that user. It can be run again.

The new keys come from a [maintenance job](jobs-scheduling.md#maintenance-jobs) every 15 minutes. With `jobs.maintenance_enabled: false`, or
while the database provider is `DISABLED`, no database gets one, and the command stops after its 20 minutes.

The command looks at the services cluster only, and there at PostgreSQL backups and recoveries. If you registered another database cluster on
this store, check that one first with the command in the linked section. With MariaDB or MySQL databases on this store, check first that their
binlog archiving uses the new key.

## Sandbox cluster (split mode)

`proxcloud.sandbox.enabled: true` with `mode: split` builds the platform's sandbox cluster, where tenant code runs
under gVisor ([managed-sandbox.md](managed-sandbox.md)). Tenants reach it through the sandbox provider stage 60
registers, once the operator sets it live (step 2).

1. Set `proxcloud.sandbox.network` ([defaults.yml](../installer/playbooks/group_vars/all/defaults.yml)): a subnet outside
   `network.cidr_pool`, its gateway, the worker range (`nodes`), the cluster's LoadBalancer range (`metallb`) and DNS
   servers that are not on the management network. Stage 55 refuses a subnet overlapping the tenant pool, the
   services network, `network.blocked_cidrs` or `network.public`, an address outside the subnet, a VNI
   (`sandbox.network.tag`) another vnet holds, and a services network outside the private, CGNAT and link-local ranges
   the sandbox guardrail denies (a sandbox pod would reach the tenants' control planes there). The portal refuses a
   subnet overlapping a node's management network. With `network.isolation: evpn` set `sandbox.network.zone` to an
   EVPN zone made for the sandbox: there is no shared zone, and a tenant's zone would put the workers in its VRF.
   Set `sandbox.network.snat` to the sandbox's own egress address: an IPv4 address on the exit node's uplink network
   that the uplink routes to that node and nothing else uses, so abuse reports and blocklists name it and not the
   nodes or the portal. The zone needs one exit node (or `exitnodes-primary`), and that node must be in the inventory
   group `pve` with root ssh. `snat: node` shares the exit node's own address instead.
2. `make install`, or stages 10, 55 and 60 on an installed site. Stage 10 creates pool `proxcloud-sandbox` and token
   `capmox@pve!sandbox` ([proxmox-permissions.md](proxmox-permissions.md#managed-kubernetes)). Stage 55 creates the vnet
   (`sandbox.network.vnet`, in the EVPN zone `sandbox.network.zone`, default the provider's default zone), applies an
   ArgoCD Application of the kamaji chart this checkout pushed (NodeRestriction on, checked), waits for the workers,
   keeps `generated/sandbox.kubeconfig`, and applies `deploy/sandbox-cluster` in its README's order, stopping if the
   cluster has IPv6. The cluster has two node groups, both with addresses from `sandbox.network.nodes` (stage 55
   stops if the range is too small for both): `sandbox` (`sandbox.nodes`) for tenant code, and `sandbox-system`
   (`sandbox.system_nodes`, by default two VMs of 2 vCPU and 2 GiB) for Cilium's operator, MetalLB's controller, the
   agent-sandbox controller and, with a sandbox domain, sandbox-proxy, which hold Secrets or rights over them and so
   never run next to tenant code ([managed-sandbox.md §4.5](managed-sandbox.md#45-what-a-compromised-worker-can-reach-here)).
   It also puts `sandbox.network.snat` on the exit node (`/etc/network/interfaces.d/proxcloud-sandbox-snat`),
   turns PVE's own SNAT off for the subnet, and keeps `generated/sandbox-firewall.kubeconfig` (nodes only). Stage 10
   also gives the portal token the `ProxCloudSandboxGuard` role on the sandbox pool and checks it. Stage 60 writes the
   subnet to the Proxmox provider's `network.sandboxCidrs` and the workers to `config.sandbox` with that kubeconfig;
   the next sync adds the isolation drops and the workers' VM firewall, and takes the `proxcloud.io/unsecured` taint
   off each worker once it is fenced and 20 minutes old (`sandbox.unsecured_min_age_minutes`). Stage 55 also keeps
   the portal service account's `generated/sandbox-portal.kubeconfig`, and stage 60 registers the sandbox provider
   `<provider name> Sandboxes` with it, stored `DISABLED` (templates and limits from `sandbox.templates` and
   `sandbox.limits`; a site's `templates` replace the default `python` one). Once the taint is off, open it under Cloud
   providers, run "Check release gates" and set the status to `PUBLIC`. A re-run leaves an existing sandbox provider
   alone, also one renamed in the console.
3. The portal creates the default EVPN zone with the first tenant network. If the zone is missing on first install,
   stage 55 skips the cluster and stage 56 skips the public entry. Stage 60 still registers the Proxmox provider.
   Create a tenant network, then rerun stages 55, 56 and 60 (or `make install`). Until stage 60 and one sync have run,
   the workers have no isolation drops and no VM firewall,
   and they keep the taint, so nothing but platform DaemonSets runs on them (CoreDNS and the agent-sandbox
   controller wait too).

**What ran where:** stage 55 has not run on a lab (it would add an Application to the lab's shared services cluster).
Its template was rendered and the chart output read; the manifests and the IPv6 check ran against the hand-built SB0
cluster; the isolation drops ran through a portal on the lab ([managed-sandbox.md](managed-sandbox.md)). The VM
firewall pass ran on the lab with the portal token against the SB0 cluster, the guard role was granted by hand with
stage 10's rows, and the exit node's SNAT file was written by hand with the content stage 55 renders
([managed-sandbox.md §2.5](managed-sandbox.md#25-measured-on-the-lab-2026-11-07)). Stages 10, 55 and 60 themselves
have only been syntax-checked.

## Sandbox registry (stage 55)

The sandbox nodes pull templates and `sandbox-proxy` from the platform's own registry (the envd runtime image still from `images.registry`), each project with an account
that reads its own images and the built-in ones only ([managed-sandbox.md §6](managed-sandbox.md#6-the-sandbox-registry-sb6a)).

1. `sandbox.registry.address`: one address of `services.network.metallb`, unused. The stage refuses an address
   outside that range.
2. The bucket `sandbox.registry.bucket` (default `pc-sandbox-registry`) goes on the object store of stage 45:
   - **Standard** (`object_store.mode: vm` or `truenas-app`): RustFS. The stage creates the bucket and a user
     `<bucket>-svc` limited to it with the RustFS root key (`generated/rustfs-*`).
   - **Full** (`object_store.mode: ceph-rgw`): RGW. `object_store.access_key`/`secret_key` must be an RGW user with
     `users=*` caps (the same key the ceph-s3 provider uses); the stage creates the user `<bucket>-svc` through the
     admin ops API, and that user creates and owns the bucket. `object_store.region` is the zonegroup's `api_name`.
   - `external`: the store's own key creates and keeps the bucket.
   The bucket has no Object Lock (Zot's garbage collection deletes unreferenced blobs); its secret is
   `generated/sandbox-registry-s3-secret`. A second bucket, `sandbox.registry.builds_bucket` (default
   `pc-sandbox-builds`), gets the same treatment for custom template builds (secret
   `generated/sandbox-builds-s3-secret`). Build pods fetch from it, so the store's endpoint must be an IPv4 address with
   its port; the stage refuses a name.
3. `make install`, or stages 55 (both), 56 and 60 on an installed site. Stage 55 (registry) runs Zot in
   `sandbox.registry.namespace` with a CA of its own, writes `generated/sandbox-registry-{admin,gc,pull-nodes,key}`
   (the accounts and the key project passwords derive from), copies each pinned image and the release's
   `proxcloud-sandbox-proxy` in (skopeo on the selected management host; `images.pull_secret` if ghcr needs a login) and
   applies `deploy/sandbox-cluster/registry.yaml`, the prepull and the build namespace `sbx-build`
   (`templates/sandbox-builds.yml.j2`: its egress policy, the registry CA, the portal's and the sync's rights there)
   on the sandbox cluster. Stage 56 runs sandbox-proxy from the copy. Stage 60 gives the Proxmox provider
   `config.sandbox.registry` and `config.sandbox.buildStorage` (the workers' firewall then admits those two addresses
   and ports) and, when it first registers the sandbox provider, the templates with `pin:<name>` resolved to the copies,
   `templateRegistry`, `imageAdoption` (`sandbox.registry.adoption`), the build bucket, the registry CA,
   `registryPrune` (`sandbox.registry.prune`, default `off`; no image is deleted yet) and the `gc` account
   ([managed-sandbox.md §7](managed-sandbox.md#7-custom-templates-sb6b)).
4. Check: after the next sync, `kubectl -n sandbox-system get pods -l app=template-prepull` on the sandbox cluster
   shows one Running pod per node; a re-run of stage 55 reports the count.
5. New template images: merge the `sandbox-templates` workflow's pull request, then `make upgrade`. The portal moves
   the templates to the new digests once every node pre-pulled them (`imageAdoption: on`).

The registry sync invokes `sandbox-proxy registry-users`, so its image must contain that subcommand; an
older incompatible image stops with "unknown subcommand". The Docker workflow now builds six images, including
`proxcloud-sandbox-proxy`, `proxcloud-sandbox-runtime` and `proxcloud-sandbox-import`, and development tags are public. **Stage 35 still builds
only API/web/admin**, and the BOM selects the stable release `v0.19.1`; this source pin does not prove its sandbox images were published or are pullable. On a source-build site,
explicitly pin `sandbox.proxy.image` and `sandbox.runtime_image` to compatible, pullable development tags or digests;
do not assume `<images.registry>/…:<release>` exists. A complete split/sandbox installation from coordinated public
release artifacts has not been accepted yet.

An existing sandbox provider keeps its templates: set `Template registry` (`<address>/t`), `Built-in image updates`
and the templates' images (the `library/` copies) in the console, and for custom templates "Custom template builds"
(endpoint, bucket and keys from `generated/`), "Unused template images", the gc account
(`generated/sandbox-registry-gc`) and the registry CA. Upgrading from SB6a replaces the `push` account with per-project
build accounts; nothing used `push` before SB6b.

**What ran where:** stage 55 (registry) ran on the lab against the SB0 cluster from a scratch site, with RustFS and
then RGW as the backend; stage 60's new keys and the release proxy copy did not run there
([managed-sandbox.md §6.6](managed-sandbox.md#66-measured-on-the-lab-2026-11-07)). SB6b's additions to stages 55 and
60 have not run on the lab: running stage 55 there was refused by the session's permission check
([§7.6](managed-sandbox.md#76-measured-on-the-lab-2026-11-08)).

## Sandbox ports (stage 56)

Sandbox ports answer at `https://<port>-<sandboxId>.<sandbox.domain>` ([managed-sandbox.md §4](managed-sandbox.md#4-public-entry-tls-and-wake-sb4)).

1. Give the sandbox a domain of its own (`sandbox.domain`, e.g. `example-sandbox.net`): a registrable domain apart
   from the portal's, on the Public Suffix List if you can, since every tenant's sandbox shares its cookie site
   (managed-sandbox.md §4.3). A zone on PowerDNS, delegated from its parent, with `dnsupdate=yes` and
   `allow-dnsupdate-from=` (empty) in `pdns.conf`, `sandbox.powerdns.api_url` and `.nameserver` set and
   `pdns_api_key` in the vault. Without PowerDNS set `sandbox.tls.issuer: secret` (your `kubernetes.io/tls` Secret
   for `*.<domain>` in `pc-sandbox` on the services cluster, `sandbox.tls.secret`) and write `*.<domain>` yourself.
2. `sandbox.proxy.address`: one address of `sandbox.network.metallb`. `sandbox.entry`: the appliance's address on the
   sandbox vnet (outside the gateway, the workers and the MetalLB range) and its public bridge, address (CIDR) and
   gateway. No `entry.public.bridge`: no appliance; forward TCP 443 to `sandbox.proxy.address` yourself.
3. Stages 10, 55, 56 and 60 (or `make install`). Stage 10 creates pool `proxcloud-sandbox-entry` with the
   `ProxCloudSandboxEntry` role for the portal. sandbox-proxy runs on the node group `sandbox-system` that stage 55
   builds (`sandbox.system_nodes`), never on a sandbox worker. Stage 56
   writes the record and, for `acme`, the TSIG key (`generated/sandbox-tsig.json`), builds the appliance (VM
   `sandbox.entry.vmid`), applies the issuer, the certificate and cert-sync on the services cluster and `sandbox-proxy`
   on the sandbox cluster. It generates `generated/sandbox-wake-token`: put it into the sandbox provider's
   `secret.proxyWakeToken` (the proxy calls the wake endpoint at `sandbox.proxy.wake_url` to resume paused sandboxes). Stage 60 gives the Proxmox provider
   `config.sandbox.proxy`; the next sync fences the system nodes, opens the workers to the appliance and installs
   HAProxy's config on it. Run stage 56 again after that sync: it then waits until the proxy serves.
4. Check: `curl https://8000-<id>.<domain>/` with a sandbox serving on 8000 (`GET_ACCESS` gives its host and token).

**What ran where:** stage 56 ran on the lab against the SB0 cluster (a split-mode copy of the lab site, the SB0
cluster's kubeconfig in place of stage 55's, the services objects in a scratch namespace), with `selfsigned` and then
`acme` against an ACME test server (DNS-01 through the lab PowerDNS); stage 60's and stage 10's new rows did not run
there ([managed-sandbox.md §4.6](managed-sandbox.md#46-measured-on-the-lab-2026-11-08)).
