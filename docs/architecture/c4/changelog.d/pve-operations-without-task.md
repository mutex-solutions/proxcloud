## 2026-12-31: Volume operations without a Proxmox task settle by proof

- A journaled Proxmox operation that brought no task ID back no longer waits for an administrator in every case. It
  settles as `REFUSED` when it is at least 15 minutes old, the node runs no task for the VM, and the VMs read back with
  the identity and the disks that the journal recorded. An operation that changed a disk stays held.
- Proxmox's refusals before it starts a task settle at once, and a task that ends `WARNINGS: N` counts as done.
