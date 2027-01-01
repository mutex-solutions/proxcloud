## 2026-12-31: Operator API for new Proxmox nodes

Both operator API mounts expose the host workflow only when the Metal site file configures hosts. Hosts and rentals can share one durable maintenance runner without enabling each other's routes or effects. Only the host workflow uses a Proxmox client that bypasses the placement gate, and its tenant VM probe uses the shared SDN apply lock and guard. Maintenance-disabled sites expose host reads without updating the restored database.
