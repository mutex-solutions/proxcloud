### Fixed

- **OS templates: the `cachyos-desktop` build stopped at the KDE install** (`images/packer/scripts/desktop-cachyos.sh`).
  `cachyos-kde-settings` needs `cachyos-settings`, which conflicts with `cachyos-server-settings` of the CachyOS
  Server Edition image, and `pacman --noconfirm` answers no when asked to remove it, so the build failed (run
  48659112422). The script now removes `cachyos-server-settings` before the install when it is there, with the
  dependency check, so a package that still needs it stops the build. Its files are server tuning only (sysctl,
  journald, udev, systemd defaults); the cloud-init drop-ins and the pacman keyring unit that the export checks
  come from the image, not that package, so the export baseline is unchanged. The desktop runs with CachyOS's
  desktop tuning from `cachyos-settings`. A test holds the order of the two steps.
