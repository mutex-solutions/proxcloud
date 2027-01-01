### Added

- The [site file](../metal-a.md#site-file-wire-and-engine) for physical servers can have a `hosts` section: how new servers are installed as Proxmox nodes, from one prepared installer image, with their network, file system and SSH keys. A site with `hosts` and without `rental` may leave `wire` out. The section does not start an installation. Without it nothing changes.
- Chart `proxcloud-ironic` `0.1.2` has the optional value [`networks.hosts`](../ironic-packaging.md#rendering-and-site-network-boundary). It lets the install agent of a new Proxmox server in the management network reach the engine. Empty by default.

**Upgrade note:** an older version of the API refuses a site file with `hosts`. Take the section out before you go back to one, or the whole file when it has no `wire`.
