### Upgrade notes

- **The upgrade of a managed platform does nothing more for this change**: no pin of the platform BOM moves here.
- **A site of the Ansible installer: `make upgrade` replaces k3s on the management cluster**, one server at a time, and with it the pods that k3s brings along:
  Traefik, the load balancer of ports 80 and 443, CoreDNS (one pod), the local-path provisioner and metrics-server. The portal, the sign-in page and
  `s3.<domain>` can fail for some seconds, longer when Docker Hub is slow. The run stops when a server does not come up with the new version.
- **An installer site with `mgmt.placement: pve-vm` and an empty group `mgmt`**: `make upgrade` works on its management cluster from now on, where it did nothing
  before. Its first one moves everything that is pinned there ([details](docs/install.md)).
- **With a sandbox cluster `make upgrade` also puts a new gVisor on each sandbox node**: running sandboxes stay. With `sandbox.registry.address` it restarts the
  sandbox registry once, for some seconds. Run `make services` first ([why, and the details](docs/install.md)).
- **A Docker Compose install: `proxcloud-up.sh upgrade` replaces Traefik and PostgreSQL** as well as the portal's own containers. The database was away for
  about 2 seconds on a lab, and sign-in for about 10. The volumes stay.
- **An install with the Helm chart**: with `cnpg.installOperator` the new operator restarts the databases of that cluster once; with one instance the portal is
  away until its database is back.

### Added

- **`make services`** updates the services cluster (split mode) without the rest of `make install`. `make upgrade` leaves that cluster alone, and there was no command for it.

### Changed

- **What the installer and the portal bring along is at upstream's newest patch, or has a dated reason why it is not.**
  - Installer (`versions.yml`): k3s v1.35.12+k3s1 (was v1.35.10+k3s1: CVE-2026-124275, CVE-2026-126533), Zot v2.1.24 (was v2.1.22) and pause 3.10.2.
  - Installer, new installations only: Packer 1.16.3 (was 1.16.2) and Helm v3.22.2 (was v3.20.2). A management host that has them
    [keeps its own](docs/install.md).
  - Compose: Traefik v3.7.23 (was v3.7.18) and the build of PostgreSQL 17.12 of 2026-12-16 (CVE-2026-137717, CVE-2026-144713 in Kerberos).
  - Template builds: Kaniko v1.29.4 (was v1.29.0), curl 8.24.0 (was 8.17.0) and crane v0.22.1 (was v0.20.3). The next build uses them; no template changes.
  - App chart: `cloudnative-pg` 0.29.2 (was 0.29.0). Keycloak and PostgreSQL stay at their versions, and Keycloak does not restart.
- **Chart `proxcloud-sandbox` 0.2.8**: gVisor 20261225.0 (was 20261116.0), busybox 1.38 and pause 3.10.2. The new gVisor needs containerd 2, which every node image
  of ours has. No BOM pins this chart yet ([what a move does](docs/managed-sandbox.md#41-sandbox-proxy)).
- **Chart `proxcloud-services-gateway` 0.4.1**: a newer build of the same HAProxy 3.2.29 (CVE-2026-150246, CVE-2026-124851), else 0.4.0. No BOM pins it yet.
- **The gateway of the object stores takes its image from its chart.** The portal gave it one before, so an update of the portal could have replaced the gateway's pods without
  a row in the plan.
- **The plan of an upgrade names how long a transfer through the S3 gateway may still run**: 295 seconds when the gateway that is replaced is chart 0.3.3 or later, 30 before.
- **Every version of a third-party component that stays behind has a reason and an end date** (`deploy/platform/upstream-holds.json`): 47 of them, for 30 days at most.
  The larger ones are Argo CD, Cluster API, CloudNativePG 0.30, RustFS 1.1, the backup plugin and the add-ons of customers' clusters. Four are only in the published
  versions of the two charts above, until a BOM pins the new ones.

### Fixed

- **`make upgrade` and `make install` no longer pass when k3s could not be downloaded.** The old k3s kept running and the run reported success. The
  installer now stops at that server and leaves the next one alone.
- **`make upgrade`, `make templates` and `make add-node` no longer skip the management VMs of `mgmt.placement: pve-vm`.** With the group `mgmt` left empty, as the example
  says, they found no host there. `make templates` and `make add-node` reported success. So did `make upgrade` with `images.build: false`; with the default
  it stopped in stage 35 with `list object has no element 0`.
- **A download of Helm, Packer or `clusterctl` that breaks off leaves no half program on the management host.** The next run took it for installed.
- **A k3s that the installer upgrades writes pulled images to the disk before they count as complete**, like a new one: this k3s version is the first that brings the
  setting to a management cluster that runs ([why](docs/managed-services.md#a-machine-with-broken-images-after-a-power-loss)).
