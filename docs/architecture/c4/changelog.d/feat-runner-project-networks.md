## 2026-12-31: Runner pools on project networks

**What changed**
- `runners.Config` has an optional `networkId`. `runnerRequest` resolves it among the project's own networks and stores the pool with the live address mode under the SDN lock. Network and subnet removal take the same lock and ask `Store.NetworkHolder`.
- `runnerLeases` allocates addresses on project networks in `pvePublicIp` with the owner `runner:<slot>` and the NIC `runner`. Server, project and orphan releases skip these rows; only the slot's release after a proven clean-up frees them. With DHCP the lease names the network and no address.
- `pve.RunnerNetwork` reads the applied network. The VM's rules open the project's subnets above the private-range drops.
- Site records take one S4 case per address mode (`NetworkGates`). An expired one ends only its mode.

**Why**
- Jobs that deploy to or test against a project's servers need a way there, by the customer's choice for one pool. A runner VM is outside the project's Proxmox pool and its VMID returns within minutes, so neither the project inventory nor the VMID can own its address.

**Diagrams updated:** c4-code.md (C4.3).
