### Added

- **VM image export: CachyOS and CachyOS Desktop** (`.github/workflows/vm-artifact-export.yml`, `images/vm_sanitize.py`,
  `images/vm_export/`). The export workflow offers `cachyos` and `cachyos-desktop`, each published to its own package
  `ghcr.io/mutex-solutions/proxcloud-vm-<os>`. The sanitizer accepts CachyOS's layout (the vfat ESP at `/boot`, the
  root found by its GPT type) for these two slugs only and removes the pacman keyring, whose private master key the
  build's first boot made; `cachyos-pacman-init.service` makes a new one on each server, and a template without that
  unit enabled, or whose keyring is a link or holds a link or a hardlinked file (its removal would leave a copy), is
  refused. It keeps the vendor's cloud-init drop-ins (`99-cachyos.cfg` names the default user) and
  networkd DHCP fallback, and removes the other drop-ins, cloud-init's rendered networkd files, the repository
  databases, dhclient leases, systemd's credential secret and core dumps. On every OS the sanitizer now also removes
  the login records of the build's SSH sessions, which hold the runner's address: `/var/lib/lastlog/*`
  (`pam_lastlog2`, enabled for SSH on CachyOS) and `/var/lib/wtmpdb/*` (Debian 13's `sshd` records there once
  `wtmpdb` is installed). The inventory lists the installed packages
  from the image's pacman database, and the review holds them to the reviewed floors of
  `images/vm_export/baselines/cachyos.json` (the pinned 2026.11.30 image's versions, compared in pacman's version order)
  and the kept drop-ins to their reviewed bytes; the evidence record names that baseline. The cold boot logs in as
  `cachyos` and checks `pacman -Q` and a pacman keyring made on the clone instead of apt. No CachyOS image has been
  exported yet, and the portal's template updates do not list the two packages
  ([docs/vm-artifact-publishing.md](docs/vm-artifact-publishing.md)).
