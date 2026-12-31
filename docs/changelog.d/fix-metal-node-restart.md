### Fixed

- A delivered physical server survives a [restart of its Proxmox node](../metal-delivery.md#when-a-proxmox-node-restarts). Before, the stopped port VM counted as a change from outside: the rental was quarantined, its charge ended, and only a return was left, which erases the disks. Now the portal compares the port VM with its record, starts it and opens the network again after all checks. While the node is off, the server has the state `network_down`. A real difference is still a fault. The same goes for a machine that is bound to a Kubernetes cluster.

### Added

- Operators can give a rental back to its customer [after a port fault](../metal-delivery.md#after-a-port-fault) with `POST /metal/leases/{id}/restore` or **Restore** on the page **Physical servers**. The server keeps its disks and its address, and the time in quarantine is not charged.
