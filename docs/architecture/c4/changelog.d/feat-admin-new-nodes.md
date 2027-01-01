## 2026-12-31: Enrol physical servers as Proxmox nodes

With `hosts` in the Metal site file, the operator console and both operator API mounts expose the site's new nodes. A durable Metal job checks the server through the engine's off-only inspection interface and claims its disks in the same inventory as rentals. After approval it checks the hardware and cluster membership again. The ISO endpoint serves one machine's answer for one job generation. The job records the one-time boot before sending it, verifies ejection and clears the BMC login and root password hash after starting from disk.

The installer host's timer calls the Admin API and uses root SSH to join the node. The portal has no root access. Before permitting the join, the API commits the closed node name in `metal_hosts`. Each replica reads that gate for Proxmox and CSI placement without filtering inventory, metering or cleanup. Only the host workflow bypasses the gate to run a test VM in a temporary EVPN network under the shared SDN lock. No customer project or bill is involved.

The installer checks for guests outside the portal's view. The API checks the live node and probe result before opening placement. A failed or interrupted test leaves the node closed. The installer lifts HA maintenance only after opening. With maintenance jobs off, host routes are read-only.
