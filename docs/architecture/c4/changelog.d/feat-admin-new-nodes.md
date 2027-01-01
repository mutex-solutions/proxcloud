## 2026-12-31: New Proxmox nodes in the operator console

**What changed:** The page Physical servers has the tab New nodes on a site with a `hosts` section. It uses the host routes under `/api/v1/admin/metal`. C2 shows the installer host's timer with its two connections, the Admin API and SSH, and the engine's way to the management network. C3 names the host service and the gate for closed nodes in the Proxmox client.

**Boundary:** The console has no action for join, test, open or stop: those belong to the installer host. Customers see nothing of a new node but the servers that run on it.
