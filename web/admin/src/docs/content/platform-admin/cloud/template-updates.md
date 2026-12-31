# Template updates

ProxCloud publishes its VM templates (images of Ubuntu, Debian and CachyOS, as server or desktop editions,
and the Kubernetes node image) and its sandbox images on GitHub Packages. **System > Template updates** shows
the newest published version of each, next to what your site runs, lets you import a newer VM template, and
update a sandbox image. Which VM template lines it lists depends on your ProxCloud release.

## Connect GitHub (optional)

Public VM images in the signed catalog need no GitHub token. For private images, built-in versions
outside the catalog, higher rate limits or sandbox templates, connect GitHub:

1. On GitHub, create a **personal access token (classic)** with just the `read:packages` scope.
   Fine-grained tokens do not work with GitHub Packages.
2. In the admin portal go to **System > Integrations**, open **GitHub** and paste the token.
3. Save. The token is checked with GitHub right away; a token without `read:packages` is refused.

The token is stored encrypted and never shown again. To replace it, paste a new one; saving without a
token keeps the current one.

## What the page shows

- **VM templates** — one row per template line (an OS, or the Kubernetes node image of one Kubernetes
  version), the newest published version with its digest and size, and the templates each Proxmox
  provider already has. **Update available** means at least one provider has nothing that new.
  Versions that fail the published-artifact checks are never offered; the row says how many were refused.
- **Imported templates** — every VM template imported here, with its lifecycle state and actions (see below).
- **Sandbox templates** — the newest image of each built-in sandbox template, the digest each
  sandbox provider's templates use, and the sandbox update jobs.
- **Jobs** — every import you started and every smoke test, their progress and result.

Results are cached for two minutes. Replacing the GitHub integration or its token makes the next
check fetch a fresh list. *Checked …* under the list says when GitHub was last asked (up to two
minutes ago); **Check now** asks GitHub again and is there for roles that can manage services.
The remaining GitHub API quota is shown at the bottom.

## Importing a VM template

Imports must be enabled for your site by the operator (`PROXCLOUD_TEMPLATE_UPDATES_VM_ENABLED=true`);
until then the button is disabled. You need the *Manage external services* permission.

1. Choose **Import…** on a row.
2. Pick the Proxmox provider, the node, a storage with **import** content (where the download is
   placed) and the storage the template disk goes to. Only storages that are active on that node are offered.
3. The import always lands **staged**: tenants do not see it until you publish it (see below).
4. Paste the exact digest shown in the dialog to confirm, then **Import as new template**.

The download is checked three times (its SHA-256 while streaming, by Proxmox on upload, and against the
published digest), then imported as a **new** template VM in pool `pc-templates`, named
`pc-ghcr-<os>-…`. Existing templates are never changed or removed: remove old ones yourself when no
longer needed.

## Publishing a version on all nodes

On a site without shared storage every node needs its own copy of a Kubernetes node image: a cluster's workers are made
only on a node that holds the image. **Publish on all nodes…** on a row of **VM templates** does the steps for every
node of one provider.

1. Choose **Publish on all nodes…**, pick the Proxmox provider and paste the digest to confirm, then **Start**.
2. Keep the dialog open. It imports the version on one node, waits for its smoke test, publishes it, then goes to
   the next node. Only one import or one smoke test of the provider runs at a time, so this takes a while. Closing the
   dialog pauses; opening it again continues.
3. The table shows each node: *Published*, *Importing*, *Smoke test running*, *Not imported, waits its turn*, or
   why it stopped there.

What it does not do:

- A failed import or smoke test is not repeated. The row shows the reason; fix it and use **Import…** or
  **Run smoke** yourself.
- A node is skipped when it is offline, or when the provider's import storage or the default storage profile's
  storage is not active on it.
- When a publish is refused, or the next import cannot be started (for example GitHub rate-limits it), the dialog
  stops and shows why. What it already published stays published and is in the audit log. **Try again** repeats it.
- A node that is down is skipped, and the dialog warns before the version map line while one is: a copy on that node
  cannot be read and is not in the line. Wait until the node is back before you copy the line.
- Nothing is withdrawn, and the Kubernetes provider is not changed. Copy the **version map** line into the
  Kubernetes provider's versions yourself.

While the version does not cover every node the dialog warns above the line. A line with fewer nodes moves a
cluster's workers off the missing nodes when the cluster is upgraded to this version. Copy the line early
only when that is what you want.

## Known issue: Ubuntu 26.04 images exported before the fix

The first Ubuntu 26.04 OS and Kubernetes node images have a filesystem defect: the root filesystem of a VM
made from one can become read-only at a reboot. The affected versions are listed by digest in
`docs/public-vm-sanitization.md` of the repository. Ubuntu 24.04 images are not affected.

- Do not publish such a template to tenants. The fixed images are published: for Ubuntu 26.04 the tag
  `ubuntu-2604-os-20261116170652-72f0eaa3d0d4`, for Kubernetes nodes
  `ubuntu-2604-k8s-1.35.10-20261116181221-72f0eaa3d0d4`,
  `ubuntu-2604-k8s-1.36.6-20261116194043-72f0eaa3d0d4` and
  `ubuntu-2604-k8s-1.37.2-20261116210716-72f0eaa3d0d4`.
- Import the fixed tag, wait for its smoke test, publish it, then withdraw each affected digest you had
  imported. Withdrawing changes no VM that already exists.
- A VM already made from one: test and repair it as described in `docs/template-updates.md` of the
  repository (section *Known issue*).
- Do not reboot a VM that already shows the ext4 error or a read-only root: shut it down and repair it first.

## Smoke test, publish, withdraw

The **Imported templates** tab shows each imported template's state: *Staged*, *Smoke running*,
*Smoke failed* (with the reason), *Ready to publish*, *Published (default)*, *Published (older)* or
*Withdrawn*.

- **Smoke test** — starts by itself when an import finishes, or with **Run smoke**. The images a
  managed-services install imports are the exception: their test does not start by itself (it would
  run beside the build), so press **Run smoke** before you publish one. The test VM does not upgrade
  its packages, so the smoke network needs no route to a package mirror (adding the NVIDIA driver does, see below). It boots a
  throwaway copy of the template in pool `pc-templates` on the provider's smoke network, with fresh
  cloud-init (a one-time SSH key nobody keeps, no password), waits for the guest agent, checks that
  cloud-init finished and the disk grew (and, for a Kubernetes node image, that kubelet and containerd
  are there), then deletes the copy. The provider needs a smoke network: set `config.templateSmoke`
  (for example `{"bridge":"vmbr0","vlan":29,"ip":"192.0.2.50/24","gateway":"192.0.2.1"}`, or just a
  bridge for DHCP) on the Proxmox provider. Without it the smoke test cannot run and the row says so.
  A Kubernetes node template whose Proxmox cloud-init drive is on another slot than `ide0` fails the
  smoke test (`template_mismatch`) before anything is copied: cluster machines made from it would never
  join. Run the `qm set <vmid> --delete <slot>` command of the message on that node, then smoke-test again.
- **Publish** — only after the template's latest smoke test passed. Confirm the digest. An OS template
  then joins the catalog, and the newest published version is what new servers get; older versions stay.
  A Kubernetes node image never appears in the OS catalog: publishing marks it ready and the row shows
  the exact version-map line to put on the Kubernetes provider.
- **Withdraw** — for a bad version: give a reason and confirm the digest. It leaves the catalog at once on
  every provider that has a copy (the previous published version takes over), its templates are kept for
  inspection, and its digest is blocked: it can never be imported or published again. If it is the only
  published version of that OS on a provider, you must tick *Withdraw anyway* and type the OS name, because
  no new server of that OS can then be created there until another version is published; if a node keeps
  no copy, you confirm that too. If a provider cannot be reached, its copy shows **Withdraw incomplete**:
  use **Finish withdraw** once it is back. For a Kubernetes node image the result gives the version-map
  line to put on the Kubernetes provider (it names images by VMID). Running servers are never affected.
- **Delete** — on a withdrawn row, removes the template from Proxmox with its disks. The dialog names the
  VM and asks you to confirm; it cannot be undone, and the digest stays blocked. It is refused, with the
  reason, while a Kubernetes cluster's node group or a provider's version map still names the template
  (new workers would be cloned from it: upgrade the cluster or change the map first), while a linked clone
  uses its disk, or while a smoke test of it is running.
- If the template is changed in Proxmox after its smoke test passed, run the smoke test again before
  publishing.

If an import or a smoke test fails, only what it created is removed, and the job shows why. To try again, start a
new import from this page: a failed import cannot be replayed from the durable jobs view (only one that
stopped mid-way, e.g. on an API restart, resumes on replay).

## Images with the NVIDIA driver

From v0.19.0 the portal can make images with the NVIDIA driver on your site, from the plain Ubuntu images it already offers: a server
image of Ubuntu 26.04 and of 24.04 (driver, Docker, NVIDIA Container Toolkit), and the Kubernetes node image of each version you
offer (driver and Container Toolkit). You need no build machine, no graphics card for this step and no GitHub token.

**Before you start**, the provider needs a smoke-test network (`config.templateSmoke`, see above), and this network needs a way to
`archive.ubuntu.com`, `security.ubuntu.com` and `nvidia.github.io`, and a nameserver. Imports must be enabled for your site, and you need the
*Manage external services* permission.

1. In **Images with the NVIDIA driver**, pick the Proxmox provider if you have several, then choose **Add NVIDIA driver**.
2. Tick the images that you want; the server images are ticked already. Tick the Kubernetes node images too if you set cards apart for Kubernetes nodes. Each is made on every Proxmox node that has the plain one, takes about
   five minutes, and up to 10 GiB on the storage of the plain image.
3. If one of your GPU cards is a GeForce, decide on the switch **Offer the images for GeForce cards too**. NVIDIA licenses GeForce software
   for cards you own and not for data centres. While it is off, a server with such a card cannot be made from these images, and no node group can be made with one or be enlarged. It is the
   same switch as on the provider's **GPU** tab, where you can change it later without making images
   ([GeForce cards](/docs/platform-admin/cloud/connect-a-cloud#geforce-cards)).
4. The first time, confirm that NVIDIA's licence applies to you, who run the site. Who confirmed it is in the audit log. ProxCloud hands
   out no NVIDIA file: the packages go from Ubuntu and NVIDIA straight to your site.
5. Choose **Add driver**. The images are made one after the other; the table shows how far each is. You can leave the page.

An image is offered as soon as a machine made from it has passed its test. The test has no graphics card, so make one server with a
GPU flavor and run `nvidia-smi` on it before you tell customers.

- **Automatic updates.** The portal adds the driver to newer versions of the plain images you selected. It follows new Kubernetes
  versions only after you make a Kubernetes node image with the driver. Selecting only server images does not start node builds.
  A run that failed is tried once more after a day; the button tries at once.
- **To stop it**, delete all images of that kind with the driver: those of one server line, or all Kubernetes node images of all versions
  together. A run that has begun by itself then ends with `not_followed` and offers nothing. To keep its image, choose
  **Add NVIDIA driver** for the same line while it is on its way: no second run starts, and what it makes is offered whatever you delete.
- **Old images.** The two newest server images of each node stay. Kubernetes node images stay until you delete them. **Delete…** is off while a
  provider or node group needs the image, including the old image during an upgrade. Servers made from it are not touched. If the portal
  cannot check the clusters, it disables deletion of node images only. The management account needs the updated `deploy/mgmt-cluster/rbac.yaml`
  or `proxcloud-platform` chart 0.1.10 or later. If deletion stops partway through, the image stays out of use. Retry **Delete…** to finish.
- **When you withdraw a plain image**, the image made from it stays: delete it too. The portal does not go back to the older plain image by itself;
  use the button if you want one made from it.
- **A disk warning under an image** names a disk that Proxmox did not remove, and the command to remove it.
- **Kubernetes.** A node group with a GPU flavor gets the newest node image with the driver by itself
  ([Node groups with GPUs](/docs/platform-admin/cloud/kubernetes-clusters#node-groups-with-gpus)); no other node group does. A new image changes no
  group that is there: such a group takes one with the next Kubernetes upgrade.

| If it fails with | Do this |
|---|---|
| `archive_unreachable` | The smoke-test network has no way to the archives, or no nameserver. The message has what apt says |
| `no_room` | Free space on the storage of the plain image: it takes up to 24 GiB for a while, and 10 of them stay |
| `install_failed`, `driver_check_failed` | Often Ubuntu has published a kernel before the driver for it: try again some hours later. The message names the step |
| `base_gone` | The plain image was replaced or withdrawn in the meantime: add the driver again |
| `not_followed` | Nothing: you deleted the last image of this kind while the portal was adding the driver to a newer plain one. If you want one after all, add the driver again |
| `smoke_network_unset` | Set `config.templateSmoke` on the provider |

A job that fails or is cut off, by a restart of the portal for example, removes what it had made; nothing half made is ever offered.

## Sandbox images

Sandbox image updates from the portal must be enabled for your site by the operator
(`PROXCLOUD_TEMPLATE_UPDATES_SANDBOX_ENABLED=true`); you need the *Manage external services* permission.

- **Update…** copies the newest published image, by digest, into the sandbox registry (the same digest,
  checked after the copy) and points the pre-pull on every node at it. Paste the exact digest to confirm.
  Templates switch to it once every Ready node has pulled it; until then sandboxes keep starting from the
  current image, which is never deleted. The row shows the progress: *Mirroring*, *Verifying digest*,
  *Updating prepull*, *Waiting for prepull on N/M nodes*, then *Switched*.
- **Rollback…** points the pre-pull back at the previous image; templates switch back once every Ready
  node has it.
- Each update is recorded as a pin that `make upgrade` reads, so an upgrade never puts an older image
  back. Use **Copy the images.yaml line to commit** so the repository matches. **Delete pin** forgets
  the portal's pin: the next `make upgrade` uses `deploy/templates/images.yaml` for that image again
  (nothing on the cluster changes).

When portal updates are off, use **Copy images.yaml pin**, put the line into
`deploy/templates/images.yaml` and run `make upgrade`: the installer copies the image into the sandbox
registry and pre-pulls it on every node, and the templates switch to it once every node has it.
