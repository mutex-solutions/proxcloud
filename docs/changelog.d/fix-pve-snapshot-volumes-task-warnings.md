### Fixed

- **A volume that a snapshot holds no longer blocks the project.** Attaching such a volume to another server, or
  deleting its server while keeping the volumes, now answers 409 and asks to delete the server's snapshots first.
  Before, Proxmox refused the move after the server was already stopped and the disk detached, and every later volume
  action and server delete of the project answered `Volume operation ... is unresolved`. Deleting a volume that a
  snapshot holds gives the same advice instead of a general error.
- **Other requests that Proxmox refuses at once no longer block the project either**, for example when a VM's
  protection mode is on, its configuration changed meanwhile, or the cluster has no quorum. A project that is blocked
  already gets free with its next volume action, or with the operator's poll, once Proxmox runs no task for the VM and
  its disks are unchanged.
- **A Proxmox task that ends with warnings counts as done.** A server delete that could not free one disk no longer
  blocks the project, and a server that starts with a warning is no longer reported as failed. The API log names the
  task, so that the operator can find the disk that was left. A failed move of a volume to another node no longer
  blocks the project.
- The documentation says what a snapshot rollback does to a volume that was attached later: it is detached, keeps its
  name and is still billed.
