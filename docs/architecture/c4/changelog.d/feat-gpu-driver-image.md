## 2026-12-26: OS templates with the NVIDIA driver inside

**What changed**
- Container "VM template pipeline": two slugs, `ubuntu-2604-nvidia` and `ubuntu-2404-nvidia`. Their build VM reaches one more
  external system, NVIDIA's package repository (`nvidia.github.io/libnvidia-container`), for the Container Toolkit; its key is
  checked by fingerprint and the version is pinned. The driver comes from Ubuntu's archive. ProxCloud publishes neither image.
- The build wants a yes to NVIDIA's licence: `--accept-nvidia-licence` of `images/build.py`, `templates.accept_nvidia_licence`
  of the installer.
- Component "GPU": `pve/nvidia.go` (`DriverCards`) decides at create and rebuild whether the server's card goes with such an
  image, and again right before the card is attached or the old disk is detached (`CardsOK`). New read of the portal: `GET /nodes/{node}/hardware/pci`, for a GeForce card's name, with the right it has already
  (`Sys.Audit` on `/`). New provider key `config.nvidiaDriver.geforce`.
- In the image, `proxcloud-gpu` and the unit `proxcloud-gpu-hold.service` keep kernel and driver in step; the portal does not
  talk to either.

**Why**
- A GPU server needed a driver installed by hand, and apt can take kernel and driver apart at the first boot. The hold is on
  the disk, so it covers every way a server is made from the image.
- NVIDIA licenses GeForce software for cards one owns and not for data centres. The site's operator decides, so it is a switch
  of the provider and off until then.

**Diagrams updated:** none; `c2-containers.md` (row "VM template pipeline") and `c3-components.md` (row "GPU").

**Not verified:** on a server with a card; a build on Proxmox.
