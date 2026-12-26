### Upgrade notes

- **An image of your own that has the slug `ubuntu-2604-nvidia` or `ubuntu-2404-nvidia`** now follows the rules of the new images: with
  a GeForce card, or one older than Turing, a create and a rebuild with it are refused. For GeForce cards turn on **Offer the images for
  GeForce cards too** on the provider's **GPU** tab; or give the image another slug. A site without such an image has nothing to do.
- **Before you roll the portal back to an older version** on a site with GeForce or old cards, take the two images out of the catalog:
  that version offers them with every GPU flavor. Taking the tag `pc-public` off is not enough, because a pin in `config.templates`
  offers the VM without it and the next build publishes a new one. [The four steps](images/README.md#taking-a-driver-image-out-of-the-catalog).

### Added

- **Ubuntu 26.04 and 24.04 images with the NVIDIA driver, Docker and the NVIDIA Container Toolkit inside**
  (`ubuntu-2604-nvidia`, `ubuntu-2404-nvidia`; `images/packer/scripts/nvidia.sh`, `nvidia-server.sh`,
  [docs](images/README.md#the-nvidia-driver)). You build them on your site with `make templates` or the workflow. The driver is
  Ubuntu's own package of the long-term branch 620 for Turing cards and newer, with a module that Ubuntu builds for each kernel.
  ProxCloud hands out no NVIDIA file. NVIDIA's licence applies to whoever runs the site, so the build wants
  `--accept-nvidia-licence`, and the installer `templates.accept_nvidia_licence: true`. The scripts ran on both Ubuntu images in
  plain QEMU without a card; no server with a card has been made from them yet.
- **Kernel and driver move together on such a server.** apt leaves both alone, and `sudo proxcloud-gpu upgrade` moves them to the newest
  pair that Ubuntu has published, or changes nothing while there is none. Other packages, CUDA among them, are upgraded as usual.
- **The driver images are refused where they do not fit**, at create and rebuild: for a card older than Turing, and for a GeForce
  card until the operator turns that on (`config.nvidiaDriver.geforce`, a switch on the provider's **GPU** tab;
  `internal/cloud/pve/nvidia.go`). The cards are looked at again right before a new server gets them and before a rebuild replaces the
  disk. Plain images and servers that exist are not touched.

### Changed

- The weekly run and the runs on a push of `vm-templates.yml` build the two images as well, on the project's own cluster.
- `images/build.py` no longer deletes a finished template whose tag `pc-public` an operator took off. It took it for one that a failed
  build had left; those it still removes, by the tags that a VM has until it is published. Such a withdrawn template stays until you delete it.
- **The installer** clones the object store's VM and the sandbox entry VM from a published template when the node has one. Before, it
  could take one whose tag `pc-public` was off, however old. VMs that exist are not touched.
