### Added

- **OS templates: Omarchy, experimental** (#676; `images/build.py`, `images/packer/iso/`,
  `.github/workflows/vm-templates.yml`, [images/README.md](images/README.md)). The catalog slug `omarchy` is a
  desktop: Omarchy has no server edition and no cloud image. It is built in a second mode of the same builder: the
  official 4.5.0 release ISO, with its SHA256 pinned, installs itself from a `cidata` drive (upstream's unattended
  install) through a second Packer template with the same pinned Proxmox plugin; the build then adds the guest
  agent and cloud-init, and the smoke test, tags, pool, prune and manifest are the shared ones. No DHCP is
  needed: the same `cidata` drive seeds the live ISO's own cloud-init, which writes a static NetworkManager
  profile for the build address, bound to the build MAC, into the installed system (deleted again by the build).
  The build needs what the other slugs do not: `iso` content on the import store, and `xorriso`, `openssl` and
  `ssh-keygen` on the runner. A server from it logs in as `omarchy` (Set password changes that account,
  `internal/cloud/pve/write.go`) and needs a password at the greeter. Its root disk is at least 40 GiB, whatever
  the flavor says, and the quota counts that; the flavor is not limited. Differences from the template contract are listed in the
  README: the build upgrades the whole system to the `stable` channel before it adds its packages (the installer
  leaves that channel unsynced; the build passes Omarchy's guard against a direct `pacman -Syu` with its documented
  bypass), cloud-init's first-boot upgrade is off (that guard would abort it), the disk is not encrypted, the ACPI
  power key powers a server off (stock Omarchy ignores it, and Proxmox could not stop the build VM), and Omarchy's
  factory reset removes the guest agent and cloud-init. Opt-in: the workflow builds it only when it is chosen by
  name; `all`, the scheduled build and the installer defaults are unchanged. **Source-supported only: it has never
  been built, and its first build and the checks by hand are owed**
  ([template-os-baseline.md](docs/template-os-baseline.md)). No Omarchy image is exported or published: the slug is
  offered on the operator's own site.
