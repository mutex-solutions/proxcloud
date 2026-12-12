### Fixed

- **Omarchy template builds sync and upgrade to the `stable` channel before installing packages** (#855,
  `images/packer/scripts/base-omarchy.sh`). The ISO installer selects the channel but leaves its package database
  unsynced. The build now upgrades the whole system first so the guest agent and cloud-init are not installed against
  older libraries. The resulting template follows the channel at build time, not the package versions on the ISO.
