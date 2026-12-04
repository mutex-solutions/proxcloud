### Added

- **OS templates: Omarchy, experimental** (#676; `images/build.py`, `images/packer/iso/`,
  `.github/workflows/vm-templates.yml`, [images/README.md](images/README.md)). The catalog slug `omarchy` is a
  desktop: Omarchy has no server edition and no cloud image. It is built in a second mode of the same builder: the
  official 4.5.0 release ISO, with its SHA256 pinned, installs itself from a `cidata` drive (upstream's unattended
  install) through a second Packer template with the same pinned Proxmox plugin; the build then adds the guest
  agent and cloud-init, and the smoke test, tags, pool, prune and manifest are the shared ones. The build needs
  what the other slugs do not: DHCP on the build network with a reservation of the build address for the build
  VM's MAC, `iso` content on the import store, and `xorriso`, `openssl` and `ssh-keygen` on the runner. A server
  from it logs in as `omarchy` (Set password changes that account, `internal/cloud/pve/write.go`), needs a
  password at the greeter and a flavor with a 40 GiB disk. Differences from the template contract are listed in the
  README: the build does not upgrade the system and cloud-init's first-boot upgrade is off (Omarchy accepts
  upgrades from its own updater only), the disk is not encrypted, the ACPI power key powers a server off (stock
  Omarchy ignores it, and Proxmox could not stop the build VM), and Omarchy's factory reset removes the guest
  agent and cloud-init. Opt-in: the workflow builds it only when it is chosen by name; `all`, the scheduled build
  and the installer defaults are unchanged. **Source-supported only: it has never been built, and its first build
  and the checks by hand are owed** ([template-os-baseline.md](docs/template-os-baseline.md)). No Omarchy image
  is exported or published: the slug is offered on the operator's own site.
