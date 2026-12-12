### Added

- **Template updates: the CachyOS lines** (#880, `internal/templateupdates/`). The portal discovers
  `proxcloud-vm-cachyos` and `proxcloud-vm-cachyos-desktop`, accepts their tags and their artifact contract (a
  provenance URL only from CachyOS Server Edition's release downloads, no Kubernetes variant), and imports them like
  the Debian and Ubuntu lines. CachyOS is a rolling release whose os-release has `ID=cachyos` and `BUILD_ID=rolling`
  but no `VERSION_ID`: the import smoke test expects `cachyos` with no version from `guest-get-osinfo`, then reads
  the guest's `/etc/os-release` through the agent and fails unless it says `BUILD_ID=rolling`. The other OSes are
  checked as before, so none of them passes without its `VERSION_ID`. No CachyOS import has run on a lab
  ([docs/template-updates.md](docs/template-updates.md)).
