### Fixed

- A GitHub runner slot no longer stays held for ever when Proxmox refuses the clone of its VM, another guest takes the VM number, or the answer is lost. The pool gets the slot back by itself, and runner VMs now take their number under the same lock as servers.
- An operator can release a runner slot that the portal cannot prove free with `DELETE /api/v1/admin/runners/slots/{id}`. `GET /api/v1/admin/runners/fleet` lists such slots under `unproven` ([how](docs/github-runners.md#a-slot-whose-vm-was-never-seen)).
- One runner VM on a node that is off, or that is locked, no longer stops the other VMs and the jobs of its pool.
- An idle runner is removed at GitHub also when the first request was lost or never sent. Before, a drain could wait for hours until the VM's deadline.
- A Vault key rotation that failed no longer blocks the next one for an hour.
