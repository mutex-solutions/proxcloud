### Upgrade notes

- **Nothing happens by itself.** A site that updates and does nothing gets no new image and no new job; plain images, node groups and
  servers stay as they are.
- **To use it, the provider's smoke-test network needs a way out**: to `archive.ubuntu.com`, `security.ubuntu.com` and `nvidia.github.io`, and a
  nameserver (`config.templateSmoke`). The smoke test alone needs none of that. Without it the job ends and says so.
- **A smoke test can wait a little longer.** When the portal stopped in the middle of one and the smoke-test network has a static address, the
  next one starts when the test VM that was left is removed, which the portal does by itself. A test VM on a node that is offline is not waited for.
- **Before you roll the portal back to an older version** on a site with GeForce or old cards, delete the server images with the driver that the
  portal made: that version offers them with every GPU flavor.

### Added

- **Add NVIDIA driver**, a button on **System > Template updates** of the admin console: the portal makes images with the NVIDIA driver on the site,
  from the plain Ubuntu images it already offers. That is a server image of Ubuntu 26.04 and of 24.04 (driver, Docker, NVIDIA Container Toolkit) and the
  Kubernetes node image of every offered version (driver and Container Toolkit), on each Proxmox node that has the plain one. No build machine,
  no graphics card and no GitHub token are needed, and ProxCloud hands out no NVIDIA file: the packages go from Ubuntu and NVIDIA to
  the site. NVIDIA's licence applies to whoever runs the site, so the first time asks for a yes, which is kept with who gave it.
  In the API: `GET`, `POST` and `DELETE /admin/template-updates/nvidia` ([docs](docs/template-updates.md#4a-images-with-the-nvidia-driver-from-v0190),
  `internal/templateupdates/nvidia.go`).
- **An image is offered only when a machine made from it has booted and its kernel, driver module and libraries fit.** A job that fails or is cut
  off removes what it had made. The test has no card: run `nvidia-smi` on a first server with a GPU.
- **The images follow the plain ones.** The portal adds the driver to newer versions of each server image you select. It follows new
  Kubernetes versions only after you make a Kubernetes node image with the driver. Delete all images of one server line or all Kubernetes
  node images to stop following them. The portal keeps the two newest server images per node and all node images until you delete them.
- The switch for GeForce cards (`config.nvidiaDriver.geforce`) is in the same dialog when the site has such a card. It is the one of the
  provider's **GPU** tab.

Node groups with a GPU flavor start from the node image with the driver, and the portal finds it by itself ([docs](docs/managed-k8s.md#gpu-node-groups)). No
other node group gets it. The job ran against virtual machines in plain QEMU ([what ran](docs/template-os-baseline.md#images-the-portal-adds-the-driver-to)), not on a Proxmox host and
not with a card.

### Changed

- `images/k8s-build-cleanup.sh` is in two files. `images/k8s-node-cleanup.sh` has the part that the portal runs too; a build of a node image
  runs both, as one script.

### Fixed

- **Template updates** protects both worker images during a rollout. To check image use, update the management role from
  `deploy/mgmt-cluster/rbac.yaml` or use `proxcloud-platform` 0.1.10 or later. While clusters cannot be read, node images cannot be deleted
  but server images remain available. **Add NVIDIA driver** leaves the GeForce setting alone if a refresh hides its switch.
- The dashboard and the project's **Quota** tab warn when the portal cannot read cluster reservations and may show reserved GPUs as free.
- A command that the portal runs in a guest and that a signal killed (no memory left, for example) counted as a success. It is a failure now, for
  the scripts above, the smoke tests, and what the portal does in a load balancer's appliance (`internal/cloud/pve/agent.go`).
- Two smoke tests could run on the one static address of the smoke-test network when the portal had stopped in the middle of the first.
