### Fixed

- **A server whose VM the portal cannot see is no longer deleted as if the VM were gone.** If the portal's Proxmox token lost its view of a VM, a delete removed the server and gave its addresses, volumes and quota back while the VM ran on without a bill. Now the delete answers `409` and nothing changes until the VM is seen again or its number is free. The same holds for load balancers (also for **Replace appliances**), images and volumes, and for a network or security group that such a VM may use. The deletion of a project waits, and the operator reads the VM number on the project (`provisionFailures`).
- A server whose VM was destroyed in Proxmox can still be deleted at once, with the documented permissions.
- The reason why a project's metering waits names the VMs that the portal's token does not see.
