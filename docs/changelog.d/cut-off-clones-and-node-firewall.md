### Fixed

- **A clone that a node's crash cut off no longer stops the firewall of its node.** Proxmox leaves the unfinished VM outside
  every pool, with the security groups of its source. When such a group was deleted later, the node applied no firewall
  change any more, for any of its servers. Before a security group is deleted, by a customer, with a project or by the
  sync, the portal now looks at every VM it can see, in any pool or none. It takes the group off its own unfinished clones, and refuses
  while any other VM has it, with the number of that VM, or while a server of the project is being copied. Images no longer
  keep the security groups of the server they were made from; the first sync after the upgrade takes them off existing
  images and heals a node that is stuck on a VM the portal can see.
- **A rebuild or an image whose clone was cut off now ends.** The server keeps its old disk, gets a fault that says so and can
  be used again; the image ends with an error and gives its quota back. This also ends rebuilds that have waited since before
  the upgrade. The API log names the unfinished VM (`alert=pve_clone_left`): Proxmox lets only root remove it
  (`docs/cloud-integration.md`, "A clone that was cut off").

### Added

- The provider's page names a node whose firewall service fails to apply its rules. This needs the optional privilege
  `Sys.Syslog` on the nodes (`docs/proxmox-permissions.md`, "The nodes' firewall log"); the operator documents have the
  commands to check a node by hand.
