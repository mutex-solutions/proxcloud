### Fixed

- **OS templates: a `cachyos-desktop` clone booted with zram swap** (`images/packer/scripts/desktop-cachyos.sh`).
  The KDE install brings `cachyos-settings`, which depends on `zram-generator` and ships
  `/usr/lib/systemd/zram-generator.conf` (`zram0` the size of RAM). The export's cold boot refuses any active swap,
  so vm-artifact-export run 48667401787 failed `no_active_swap` on both clones of the template. The build now writes
  an empty `/etc/systemd/zram-generator.conf`, which zram-generator reads instead of the vendor file and which
  configures no device, masks the package's `xswap-generator`, reloads systemd and stops unless no swap unit is
  loaded and `/proc/swaps` is empty, so a template that would boot with swap fails in the build, not in the export.
  The no-swap rule is unchanged. A test holds the steps and their order.
