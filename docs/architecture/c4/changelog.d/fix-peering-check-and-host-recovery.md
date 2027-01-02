## 2026-12-31: Keep retryable read failures distinct from refusals

Peering still requires a firewall separation check at each location. Failed reads return `503`; confirmed conflicts, unresolved rule addresses, and missing firewall groups return `409`. Operator diagnostics stay in the API log. The new-server job uses its existing insertion and boot retry windows when Proxmox member inventory is unreadable. A confirmed conflict still stops the job before it can start the installer.
