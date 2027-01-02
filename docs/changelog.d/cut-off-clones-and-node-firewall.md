### Fixed

- **A clone that a node's crash cut off no longer stops the firewall of its node.** Proxmox leaves the unfinished VM outside
  every pool, with the security groups of its source. When such a group was deleted later, the node applied no firewall
  change any more, for any of its servers. The portal's token cannot see or remove that VM, so the portal now keeps its number.
  Until the operator has removed the VM, the security groups of its project cannot be deleted, and a deletion of the project
  waits: the customer reads why, and the provider's page names the VM, its node and the two commands for root. Before a
  security group is deleted, the portal also looks at every VM it can see, in any pool, and refuses while one
  of them has the group or while a server of the project is being copied. Images no longer
  keep the security groups of the server they were made from; the first sync after the upgrade takes them off existing
  images.
- **After the upgrade, look once for clones that were cut off before it.** The portal does not know their numbers and cannot see
  them. As root on any node, `grep -l '^lock: clone' /etc/pve/nodes/*/qemu-server/*.conf` lists them, beside clones that
  run right now; `docs/cloud-integration.md`, "A clone that was cut off", says how to remove one.
- **A rebuild or an image whose clone was cut off now ends.** The server keeps its old disk, gets a fault that says so and can
  be used again; the image ends with an error and gives its quota back. This also ends rebuilds that have waited since before
  the upgrade. The API log names the unfinished VM (`alert=pve_clone_left`): Proxmox lets only root remove it
  (`docs/cloud-integration.md`, "A clone that was cut off").

### Added

- The provider's page names a node whose firewall service fails to apply its rules. This needs the optional privilege
  `Sys.Syslog` on the nodes (`docs/proxmox-permissions.md`, "The nodes' firewall log"); the operator documents have the
  commands to check a node by hand.
