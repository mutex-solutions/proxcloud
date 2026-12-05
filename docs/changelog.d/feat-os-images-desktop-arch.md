### Added

- **OS templates: Debian with a desktop, CachyOS, and CachyOS with a desktop** (#673; `images/build.py`,
  `images/packer/`, `.github/workflows/vm-templates.yml`, [images/README.md](images/README.md)). Three catalog slugs
  join the four server images. `debian-13-desktop` is the Debian `generic` cloud image (the `genericcloud` kernel
  has no display or pointer driver) with Xfce and LightDM. `cachyos` is the official CachyOS Server Edition image,
  tag 2026.11.30, generic x86-64, with its SHA256 pinned in the builder: a build stops when upstream's sums file
  no longer names the reviewed digest. `cachyos-desktop` is that image with KDE Plasma and SDDM. A desktop is used
  through the graphical tab of the server console and needs a password at the greeter. The desktop templates have a
  20 GiB disk: the smallest root disk of a desktop server, and what the quota counts for it. The disk does not limit
  the flavor: a desktop server on a flavor with 1 GiB of memory is accepted, so the user picks the flavor by its
  memory (Xfce is expected to need 2 GiB, Plasma 4 GiB). A desktop build stops
  unless the display manager runs and the kernel has a driver for the display. The login user of a CachyOS server
  is `cachyos`, so Set password changes that account (`internal/cloud/pve/write.go`). All three are opt-in: the
  workflow builds one only when it is chosen by name, `all` stays the four server images, and the scheduled build
  and the installer defaults are unchanged. The Debian desktop installs `ssl-cert` (through `cups`), which makes a
  self-signed TLS key in the build VM; the template cleanup removes that key, its certificate and the hash link, so
  no two servers share one. **Source-supported only: none of the three has been built, their first
  builds and the checks by hand are owed** ([template-os-baseline.md](docs/template-os-baseline.md)). They are not
  exported as public images.
- **OS templates: a dispatch can build on a second Proxmox cluster** (#673, `.github/workflows/vm-templates.yml`).
  The optional `environment` input names a GitHub environment whose secrets replace the repository's for that
  build; blank, scheduled and push runs are unchanged ([images/README.md](images/README.md), "A second build target").
  A named target runs in its own concurrency group, `vm-templates-<name>`, so its build does not wait behind one on
  the repository's cluster; it is the group of a node build on the same target (#706), so the two never run
  together there. With no name the group stays `vm-templates`. Both jobs still ask for the one runner label
  `proxcloud-pve`, so with one such runner the builds still run one after the other.

### Fixed

- **OS templates: a build of one slug removed the downloads and unpublished templates of a slug that starts with
  its name** (#673, `images/build.py`). The builder removed every import named `pc-<slug>-…` and destroyed every
  unpublished VM named `pc-<slug>-…`. No two of the four slugs so far began alike; with `debian-13-desktop` beside
  `debian-13`, a `debian-13` build would have deleted the desktop slug's download and destroyed its half-built
  template. Both now match the exact names a build of the slug makes (`pc-<slug>-<12 hex>.qcow2`,
  `pc-<slug>-<12 digits>`). Checked against a fake Proxmox API; the test fails with the previous matching.
