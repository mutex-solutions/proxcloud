### Fixed

- A server resize checks host RAM before growing the disk or stopping the VM. If Proxmox refuses to start the new size, the portal tries to restart the previous size without shrinking the disk.
- A full VLAN range or a subnet with fewer than 24 free addresses now returns `409` before network creation or Kubernetes cluster registration. Retry with the same key after freeing capacity.
- Runner pools report `address` when static addresses limit new VMs. A clone waiting for a lease no longer holds a slot for the lifetime of a job.
- Rolling platform upgrades recheck boot storage before each step that needs an extra machine. If space runs out, free it and retry the same step.
