### Added

- **VM image export: Debian images and three more Kubernetes versions** (#783,
  `.github/workflows/vm-artifact-export.yml`, `images/vm_export/`, `images/vm_sanitize.py`). The export workflow offers
  `debian-12`, `debian-13` and `debian-13-desktop` beside the two Ubuntu releases, each published to its own package
  `ghcr.io/mutex-solutions/proxcloud-vm-<os>`, and the Kubernetes node versions 1.35.11, 1.36.7 and 1.37.3 beside the
  three it had. The cold boot logs in as the image's own cloud-init user (`debian` on Debian), compares
  `/etc/os-release` with the OS and expects snapd only on Ubuntu; the copy step takes Debian's sha512 vendor checksum
  and counts only the vendor download of its own slug (`pc-debian-13-` is also how `debian-13-desktop`'s starts).
  `cachyos` and `cachyos-desktop` are not offered: the sanitizer refuses their layout (the ESP mounted at `/boot`) and
  does not know their pacman keyring. No Debian image and none of the three versions has been exported yet
  ([docs/vm-artifact-publishing.md](docs/vm-artifact-publishing.md)).
- **VM image export: a dispatch can name the cluster that holds the template** (#783,
  `.github/workflows/vm-artifact-export.yml`, `images/vm_export/pipeline.py`). The optional `environment` input works as
  in the two template workflows: blank is the export as it was, with the environment `vm-artifact-export` and the
  concurrency group `vm-templates`; a name uses that GitHub environment's secrets and variables and the group
  `vm-templates-<name>`. The plan stage checks the name as data before any secret is read and refuses
  `vm-artifact-export` itself. A target needs its templates on a directory storage mounted read-only on the export
  runner: the second cluster keeps them on `local-lvm`, so an export from it refuses at the template guard for now
  ([docs/vm-artifact-publishing.md](docs/vm-artifact-publishing.md#build-target)).
- **Template updates: the Debian desktop line** (#783, `internal/templateupdates/`). The portal discovers
  `proxcloud-vm-debian-13-desktop`, accepts its tags and its artifact contract, and its import smoke test expects Debian
  13 from the guest: an edition suffix of the slug is no longer read as part of the version.
