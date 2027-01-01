### Added

- Check a new Proxmox server before installation. Match its chassis and management card, refuse hardware already in use, and show the disks found without changing them. Chart `proxcloud-ironic` `0.1.2` and the Compose files have the inspect interface `proxcloud-off-only` for it: it refuses a server that is on, and sends no power-off or reset before the inspection system has answered. Servers for rent keep the engine's own inspection.
